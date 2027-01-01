package store

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/MeetPerfect/estuary-console/internal/domain"
	_ "modernc.org/sqlite"
)

func TestOpenMigratesLegacyTaskAndRunTables(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`
CREATE TABLE tasks (
	id TEXT PRIMARY KEY, prompt TEXT NOT NULL, status TEXT NOT NULL,
	final_output TEXT NOT NULL DEFAULT '', error TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL, updated_at TEXT NOT NULL, started_at TEXT, finished_at TEXT
);
CREATE TABLE agent_runs (
	id TEXT PRIMARY KEY, task_id TEXT NOT NULL REFERENCES tasks(id), role TEXT NOT NULL,
	name TEXT NOT NULL, status TEXT NOT NULL, attempt INTEGER NOT NULL DEFAULT 1,
	output TEXT NOT NULL DEFAULT '', error TEXT NOT NULL DEFAULT '',
	prompt_tokens INTEGER NOT NULL DEFAULT 0, completion_tokens INTEGER NOT NULL DEFAULT 0,
	created_at TEXT NOT NULL, updated_at TEXT NOT NULL, started_at TEXT, finished_at TEXT
);
INSERT INTO tasks(id,prompt,status,created_at,updated_at)
VALUES('task_legacy','旧任务','succeeded','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z');
INSERT INTO agent_runs(id,task_id,role,name,status,attempt,created_at,updated_at)
VALUES('run_legacy','task_legacy','analyst','分析师','succeeded',1,'2026-01-01T00:00:00Z','2026-01-01T00:00:00Z');`)
	if err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	task, err := st.GetTask("task_legacy")
	if err != nil {
		t.Fatal(err)
	}
	if task.Prompt != "旧任务" || len(task.AgentRoles) != 0 ||
		task.Mode != domain.TaskModeParallel || task.DebateRounds != 0 {
		t.Fatalf("migrated legacy task = %+v, want preserved prompt and no custom roles", task)
	}
	run, err := st.GetRun("run_legacy")
	if err != nil {
		t.Fatal(err)
	}
	if run.Role != domain.RoleAnalyst || run.Instructions != "" || run.Round != 0 {
		t.Fatalf("migrated legacy run = %+v, want existing role and empty instructions", run)
	}
}

func TestCreateTaskRejectsInvalidPersistedConfiguration(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "invalid.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	err = st.CreateTask(domain.Task{
		ID: "task_invalid", Prompt: "问题", Mode: domain.TaskModeDebate,
		DebateRounds: 4, Status: domain.StatusPending,
	}, nil)
	if err == nil {
		t.Fatal("CreateTask accepted an out-of-range debate configuration")
	}
}
