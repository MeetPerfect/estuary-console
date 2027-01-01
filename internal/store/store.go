package store

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/MeetPerfect/estuary-console/internal/domain"
	_ "modernc.org/sqlite"
)

type Store struct{ db *sql.DB }

func Open(path string) (*Store, error) {
	if dir := filepath.Dir(path); dir != "." && dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
	}
	dsn := path + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	// SQLite allows one writer at a time; a single connection keeps
	// concurrent agent goroutines from hitting "database is locked".
	db.SetMaxOpenConns(1)
	s := &Store{db: db}
	if err := s.migrate(); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) migrate() error {
	_, err := s.db.Exec(`
CREATE TABLE IF NOT EXISTS tasks (
	id TEXT PRIMARY KEY,
	prompt TEXT NOT NULL,
	agent_roles TEXT NOT NULL DEFAULT '',
	mode TEXT NOT NULL DEFAULT 'parallel',
	debate_rounds INTEGER NOT NULL DEFAULT 0,
	status TEXT NOT NULL,
	final_output TEXT NOT NULL DEFAULT '',
	error TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL,
	started_at TEXT,
	finished_at TEXT
);
CREATE TABLE IF NOT EXISTS agent_runs (
	id TEXT PRIMARY KEY,
	task_id TEXT NOT NULL REFERENCES tasks(id),
	role TEXT NOT NULL,
	round INTEGER NOT NULL DEFAULT 0,
	name TEXT NOT NULL,
	instructions TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL,
	attempt INTEGER NOT NULL DEFAULT 1,
	output TEXT NOT NULL DEFAULT '',
	error TEXT NOT NULL DEFAULT '',
	prompt_tokens INTEGER NOT NULL DEFAULT 0,
	completion_tokens INTEGER NOT NULL DEFAULT 0,
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL,
	started_at TEXT,
	finished_at TEXT
);
CREATE INDEX IF NOT EXISTS idx_agent_runs_task ON agent_runs(task_id);
CREATE TABLE IF NOT EXISTS events (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	task_id TEXT NOT NULL REFERENCES tasks(id),
	type TEXT NOT NULL,
	payload TEXT NOT NULL DEFAULT '{}',
	created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_events_task ON events(task_id, id);`)
	if err != nil {
		return err
	}
	if err := s.ensureColumn("tasks", "agent_roles", `ALTER TABLE tasks ADD COLUMN agent_roles TEXT NOT NULL DEFAULT ''`); err != nil {
		return err
	}
	if err := s.ensureColumn("tasks", "mode", `ALTER TABLE tasks ADD COLUMN mode TEXT NOT NULL DEFAULT 'parallel'`); err != nil {
		return err
	}
	if err := s.ensureColumn("tasks", "debate_rounds", `ALTER TABLE tasks ADD COLUMN debate_rounds INTEGER NOT NULL DEFAULT 0`); err != nil {
		return err
	}
	if err := s.ensureColumn("agent_runs", "instructions", `ALTER TABLE agent_runs ADD COLUMN instructions TEXT NOT NULL DEFAULT ''`); err != nil {
		return err
	}
	return s.ensureColumn("agent_runs", "round", `ALTER TABLE agent_runs ADD COLUMN round INTEGER NOT NULL DEFAULT 0`)
}

func (s *Store) ensureColumn(table, column, alter string) error {
	rows, err := s.db.Query(`PRAGMA table_info(` + table + `)`)
	if err != nil {
		return err
	}
	found := false
	for rows.Next() {
		var cid, notNull, primaryKey int
		var name, dataType string
		var defaultValue sql.NullString
		if err := rows.Scan(&cid, &name, &dataType, &notNull, &defaultValue, &primaryKey); err != nil {
			rows.Close()
			return err
		}
		if name == column {
			found = true
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if found {
		return nil
	}
	_, err = s.db.Exec(alter)
	return err
}

func ts(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

func parseTS(v sql.NullString) *time.Time {
	if !v.Valid || v.String == "" {
		return nil
	}
	t, err := time.Parse(time.RFC3339Nano, v.String)
	if err != nil {
		return nil
	}
	return &t
}

func (s *Store) CreateTask(task domain.Task, runs []domain.AgentRun) error {
	if task.Mode == "" {
		task.Mode = domain.TaskModeParallel
	}
	if err := domain.ValidateTaskConfig(task.Mode, task.DebateRounds, task.AgentRoles); err != nil {
		return fmt.Errorf("invalid task config: %w", err)
	}
	if err := validateDebateRuns(task, runs); err != nil {
		return err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := ts(time.Now())
	roles, err := json.Marshal(task.AgentRoles)
	if err != nil {
		return fmt.Errorf("encode task agent roles: %w", err)
	}
	if _, err := tx.Exec(`INSERT INTO tasks(id,prompt,agent_roles,mode,debate_rounds,status,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?)`,
		task.ID, task.Prompt, string(roles), task.Mode, task.DebateRounds, task.Status, now, now); err != nil {
		return err
	}
	for _, r := range runs {
		if _, err := tx.Exec(`INSERT INTO agent_runs(id,task_id,role,round,name,instructions,status,attempt,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?,?)`,
			r.ID, r.TaskID, r.Role, r.Round, r.Name, r.Instructions, r.Status, r.Attempt, now, now); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func validateDebateRuns(task domain.Task, runs []domain.AgentRun) error {
	if task.Mode != domain.TaskModeDebate {
		return nil
	}
	found := make(map[string]bool, task.DebateRounds*2+1)
	for _, run := range runs {
		if run.TaskID != task.ID {
			return fmt.Errorf("debate run %s belongs to a different task", run.ID)
		}
		key := fmt.Sprintf("%s:%d", run.Role, run.Round)
		switch run.Role {
		case domain.RoleAnalyst, domain.RoleCritic:
			if run.Round < 1 || run.Round > task.DebateRounds {
				return fmt.Errorf("debate run %s has invalid round %d", run.ID, run.Round)
			}
		case domain.RoleSummarizer:
			if run.Round != 0 {
				return fmt.Errorf("summarizer run must not belong to a debate round")
			}
		default:
			return fmt.Errorf("unsupported role %q in debate task", run.Role)
		}
		if found[key] {
			return fmt.Errorf("duplicate debate run for %s round %d", run.Role, run.Round)
		}
		found[key] = true
	}
	if len(found) != task.DebateRounds*2+1 || !found[fmt.Sprintf("%s:0", domain.RoleSummarizer)] {
		return fmt.Errorf("debate task must have one analyst, challenger, and summarizer run for each configured round")
	}
	for round := 1; round <= task.DebateRounds; round++ {
		if !found[fmt.Sprintf("%s:%d", domain.RoleAnalyst, round)] || !found[fmt.Sprintf("%s:%d", domain.RoleCritic, round)] {
			return fmt.Errorf("debate task is missing a run for round %d", round)
		}
	}
	return nil
}

const taskCols = `id,prompt,agent_roles,mode,debate_rounds,status,final_output,error,created_at,updated_at,started_at,finished_at`

func scanTask(row interface{ Scan(...any) error }) (domain.Task, error) {
	var t domain.Task
	var status, created, updated, roles, mode string
	var started, finished sql.NullString
	err := row.Scan(&t.ID, &t.Prompt, &roles, &mode, &t.DebateRounds, &status, &t.FinalOutput, &t.Error, &created, &updated, &started, &finished)
	if err != nil {
		return t, err
	}
	if roles != "" {
		if err := json.Unmarshal([]byte(roles), &t.AgentRoles); err != nil {
			return t, fmt.Errorf("decode task agent roles: %w", err)
		}
	}
	t.Status = domain.Status(status)
	t.Mode = mode
	t.CreatedAt = *parseTS(sql.NullString{String: created, Valid: true})
	t.UpdatedAt = *parseTS(sql.NullString{String: updated, Valid: true})
	t.StartedAt = parseTS(started)
	t.FinishedAt = parseTS(finished)
	return t, nil
}

func (s *Store) GetTask(id string) (domain.Task, error) {
	return scanTask(s.db.QueryRow(`SELECT `+taskCols+` FROM tasks WHERE id=?`, id))
}

func (s *Store) ListTasks(limit int) ([]domain.Task, error) {
	rows, err := s.db.Query(`SELECT `+taskCols+` FROM tasks ORDER BY created_at DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var tasks []domain.Task
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		tasks = append(tasks, t)
	}
	return tasks, rows.Err()
}

func (s *Store) MarkTaskRunning(id string) error {
	now := ts(time.Now())
	_, err := s.db.Exec(`UPDATE tasks SET status=?,started_at=COALESCE(started_at,?),finished_at=NULL,error='',updated_at=? WHERE id=?`,
		domain.StatusRunning, now, now, id)
	return err
}

func (s *Store) FinishTask(id string, status domain.Status, finalOutput, errMsg string) error {
	now := ts(time.Now())
	_, err := s.db.Exec(`UPDATE tasks SET status=?,final_output=?,error=?,finished_at=?,updated_at=? WHERE id=?`,
		status, finalOutput, errMsg, now, now, id)
	return err
}

const runCols = `id,task_id,role,round,name,instructions,status,attempt,output,error,prompt_tokens,completion_tokens,created_at,updated_at,started_at,finished_at`

func scanRun(row interface{ Scan(...any) error }) (domain.AgentRun, error) {
	var r domain.AgentRun
	var status, created, updated string
	var started, finished sql.NullString
	err := row.Scan(&r.ID, &r.TaskID, &r.Role, &r.Round, &r.Name, &r.Instructions, &status, &r.Attempt, &r.Output, &r.Error,
		&r.PromptTokens, &r.CompletionTokens, &created, &updated, &started, &finished)
	if err != nil {
		return r, err
	}
	r.Status = domain.Status(status)
	r.CreatedAt = *parseTS(sql.NullString{String: created, Valid: true})
	r.UpdatedAt = *parseTS(sql.NullString{String: updated, Valid: true})
	r.StartedAt = parseTS(started)
	r.FinishedAt = parseTS(finished)
	return r, nil
}

func (s *Store) GetRun(id string) (domain.AgentRun, error) {
	return scanRun(s.db.QueryRow(`SELECT `+runCols+` FROM agent_runs WHERE id=?`, id))
}

func (s *Store) ListRuns(taskID string) ([]domain.AgentRun, error) {
	rows, err := s.db.Query(`SELECT `+runCols+` FROM agent_runs WHERE task_id=? ORDER BY created_at, round, role`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var runs []domain.AgentRun
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		runs = append(runs, r)
	}
	return runs, rows.Err()
}

func (s *Store) MarkRunRunning(id string) error {
	now := ts(time.Now())
	_, err := s.db.Exec(`UPDATE agent_runs SET status=?,started_at=?,finished_at=NULL,error='',updated_at=? WHERE id=?`,
		domain.StatusRunning, now, now, id)
	return err
}

func (s *Store) FinishRun(id string, status domain.Status, output, errMsg string, promptTokens, completionTokens int) error {
	now := ts(time.Now())
	_, err := s.db.Exec(`UPDATE agent_runs SET status=?,output=?,error=?,prompt_tokens=?,completion_tokens=?,finished_at=?,updated_at=? WHERE id=?`,
		status, output, errMsg, promptTokens, completionTokens, now, now, id)
	return err
}

// ResetRun prepares a failed/canceled run for another attempt.
func (s *Store) ResetRun(id string) error {
	now := ts(time.Now())
	_, err := s.db.Exec(`UPDATE agent_runs SET status=?,attempt=attempt+1,output='',error='',started_at=NULL,finished_at=NULL,updated_at=? WHERE id=?`,
		domain.StatusPending, now, id)
	return err
}

func (s *Store) SkipPendingDebateRuns(taskID string, afterRound int, reason string) error {
	now := ts(time.Now())
	_, err := s.db.Exec(`UPDATE agent_runs SET status=?,error=?,finished_at=?,updated_at=?
		WHERE task_id=? AND role IN (?,?) AND round>? AND status=?`,
		domain.StatusSkipped, reason, now, now, taskID, domain.RoleAnalyst, domain.RoleCritic, afterRound, domain.StatusPending)
	return err
}

func (s *Store) ResetSkippedDebateRuns(taskID string) error {
	now := ts(time.Now())
	_, err := s.db.Exec(`UPDATE agent_runs SET status=?,error='',finished_at=NULL,updated_at=?
		WHERE task_id=? AND role IN (?,?) AND status=?`,
		domain.StatusPending, now, taskID, domain.RoleAnalyst, domain.RoleCritic, domain.StatusSkipped)
	return err
}

func (s *Store) AppendEvent(taskID, eventType, payload string) (domain.Event, error) {
	now := time.Now()
	res, err := s.db.Exec(`INSERT INTO events(task_id,type,payload,created_at) VALUES(?,?,?,?)`,
		taskID, eventType, payload, ts(now))
	if err != nil {
		return domain.Event{}, fmt.Errorf("append event: %w", err)
	}
	id, _ := res.LastInsertId()
	return domain.Event{ID: id, TaskID: taskID, Type: eventType, Payload: payload, CreatedAt: now}, nil
}

func (s *Store) ListEvents(taskID string, afterID int64) ([]domain.Event, error) {
	rows, err := s.db.Query(`SELECT id,task_id,type,payload,created_at FROM events WHERE task_id=? AND id>? ORDER BY id`, taskID, afterID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var evs []domain.Event
	for rows.Next() {
		var e domain.Event
		var created string
		if err := rows.Scan(&e.ID, &e.TaskID, &e.Type, &e.Payload, &created); err != nil {
			return nil, err
		}
		e.CreatedAt = *parseTS(sql.NullString{String: created, Valid: true})
		evs = append(evs, e)
	}
	return evs, rows.Err()
}
