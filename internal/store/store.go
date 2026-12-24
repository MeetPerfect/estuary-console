package store

import (
	"database/sql"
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
	name TEXT NOT NULL,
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
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := ts(time.Now())
	if _, err := tx.Exec(`INSERT INTO tasks(id,prompt,status,created_at,updated_at) VALUES(?,?,?,?,?)`,
		task.ID, task.Prompt, task.Status, now, now); err != nil {
		return err
	}
	for _, r := range runs {
		if _, err := tx.Exec(`INSERT INTO agent_runs(id,task_id,role,name,status,attempt,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?)`,
			r.ID, r.TaskID, r.Role, r.Name, r.Status, r.Attempt, now, now); err != nil {
			return err
		}
	}
	return tx.Commit()
}

const taskCols = `id,prompt,status,final_output,error,created_at,updated_at,started_at,finished_at`

func scanTask(row interface{ Scan(...any) error }) (domain.Task, error) {
	var t domain.Task
	var status, created, updated string
	var started, finished sql.NullString
	err := row.Scan(&t.ID, &t.Prompt, &status, &t.FinalOutput, &t.Error, &created, &updated, &started, &finished)
	if err != nil {
		return t, err
	}
	t.Status = domain.Status(status)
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

const runCols = `id,task_id,role,name,status,attempt,output,error,prompt_tokens,completion_tokens,created_at,updated_at,started_at,finished_at`

func scanRun(row interface{ Scan(...any) error }) (domain.AgentRun, error) {
	var r domain.AgentRun
	var status, created, updated string
	var started, finished sql.NullString
	err := row.Scan(&r.ID, &r.TaskID, &r.Role, &r.Name, &status, &r.Attempt, &r.Output, &r.Error,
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
	rows, err := s.db.Query(`SELECT `+runCols+` FROM agent_runs WHERE task_id=? ORDER BY created_at, role`, taskID)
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
