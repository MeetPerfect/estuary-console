package runner

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MeetPerfect/estuary-console/internal/agent"
	"github.com/MeetPerfect/estuary-console/internal/domain"
	"github.com/MeetPerfect/estuary-console/internal/events"
	"github.com/MeetPerfect/estuary-console/internal/store"
)

func setup(t *testing.T, prompt string, delay time.Duration) (*store.Store, *Runner, string) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	taskID := "task_test"
	runs := []domain.AgentRun{
		{ID: "run_analyst", TaskID: taskID, Role: domain.RoleAnalyst, Name: "分析师", Status: domain.StatusPending, Attempt: 1},
		{ID: "run_critic", TaskID: taskID, Role: domain.RoleCritic, Name: "挑刺者", Status: domain.StatusPending, Attempt: 1},
		{ID: "run_summarizer", TaskID: taskID, Role: domain.RoleSummarizer, Name: "总结者", Status: domain.StatusPending, Attempt: 1},
	}
	if err := st.CreateTask(domain.Task{ID: taskID, Prompt: prompt, Status: domain.StatusPending}, runs); err != nil {
		t.Fatal(err)
	}
	rn := New(st, agent.MockAgent{Delay: delay}, events.NewBroker(), 30*time.Second, 3)
	return st, rn, taskID
}

func TestRunTaskSucceeds(t *testing.T) {
	st, rn, taskID := setup(t, "如何学 Go", 10*time.Millisecond)
	if err := rn.RunTask(context.Background(), taskID); err != nil {
		t.Fatal(err)
	}
	task, err := st.GetTask(taskID)
	if err != nil {
		t.Fatal(err)
	}
	if task.Status != domain.StatusSucceeded || task.FinalOutput == "" {
		t.Fatalf("task = %+v, want succeeded with final output", task)
	}
	runs, _ := st.ListRuns(taskID)
	for _, run := range runs {
		if run.Status != domain.StatusSucceeded {
			t.Fatalf("run %s status = %s, want succeeded", run.Role, run.Status)
		}
	}
	evs, _ := st.ListEvents(taskID, 0)
	if len(evs) == 0 || evs[len(evs)-1].Type != "task.finished" {
		t.Fatalf("last event = %+v, want task.finished", evs)
	}
	// Streaming: agent.delta payloads per run join to that run's output.
	streamed := map[string]string{}
	for _, ev := range evs {
		if ev.Type != "agent.delta" {
			continue
		}
		var payload struct {
			RunID string `json:"run_id"`
			Delta string `json:"delta"`
		}
		if err := json.Unmarshal([]byte(ev.Payload), &payload); err != nil {
			t.Fatal(err)
		}
		streamed[payload.RunID] += payload.Delta
	}
	for _, run := range runs {
		if streamed[run.ID] != run.Output {
			t.Fatalf("run %s streamed %q, want output %q", run.Role, streamed[run.ID], run.Output)
		}
	}
}

func TestPartialFailureThenRetry(t *testing.T) {
	st, rn, taskID := setup(t, "规划项目 [fail-critic]", 10*time.Millisecond)
	if err := rn.RunTask(context.Background(), taskID); err != nil {
		t.Fatal(err)
	}
	task, _ := st.GetTask(taskID)
	if task.Status != domain.StatusPartial {
		t.Fatalf("task status = %s, want partial", task.Status)
	}
	if err := rn.RetryRun(context.Background(), "run_critic"); err != nil {
		t.Fatal(err)
	}
	task, _ = st.GetTask(taskID)
	if task.Status != domain.StatusSucceeded {
		t.Fatalf("after retry task status = %s, want succeeded", task.Status)
	}
	critic, _ := st.GetRun("run_critic")
	if critic.Attempt != 2 || critic.Status != domain.StatusSucceeded {
		t.Fatalf("critic = attempt %d status %s, want attempt 2 succeeded", critic.Attempt, critic.Status)
	}
}

func TestCustomAgentsRunAndRetry(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "custom.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	taskID := "task_custom"
	roles := []domain.AgentRole{
		{Name: "风险审查员", Instructions: "识别风险", Count: 1},
		{Name: "执行规划师", Instructions: "列出执行步骤", Count: 1},
	}
	runs := []domain.AgentRun{
		{ID: "run_custom_0", TaskID: taskID, Role: "custom_0", Name: "风险审查员", Instructions: roles[0].Instructions, Status: domain.StatusPending, Attempt: 1},
		{ID: "run_custom_1", TaskID: taskID, Role: "custom_1", Name: "执行规划师", Instructions: roles[1].Instructions, Status: domain.StatusPending, Attempt: 1},
		{ID: "run_summary", TaskID: taskID, Role: domain.RoleSummarizer, Name: "总结者", Status: domain.StatusPending, Attempt: 1},
	}
	if err := st.CreateTask(domain.Task{
		ID: taskID, Prompt: "设计服务 [fail-custom_0]", AgentRoles: roles, Status: domain.StatusPending,
	}, runs); err != nil {
		t.Fatal(err)
	}
	rn := New(st, agent.MockAgent{Delay: time.Millisecond}, events.NewBroker(), 30*time.Second, 3)
	if err := rn.RunTask(context.Background(), taskID); err != nil {
		t.Fatal(err)
	}
	task, err := st.GetTask(taskID)
	if err != nil {
		t.Fatal(err)
	}
	if task.Status != domain.StatusPartial {
		t.Fatalf("initial custom task status = %s, want partial", task.Status)
	}
	if err := rn.RetryRun(context.Background(), "run_custom_0"); err != nil {
		t.Fatal(err)
	}
	task, err = st.GetTask(taskID)
	if err != nil {
		t.Fatal(err)
	}
	if task.Status != domain.StatusSucceeded {
		t.Fatalf("task status after retry = %s, want succeeded", task.Status)
	}
	retried, err := st.GetRun("run_custom_0")
	if err != nil {
		t.Fatal(err)
	}
	if retried.Attempt != 2 || retried.Status != domain.StatusSucceeded || retried.Instructions != "识别风险" {
		t.Fatalf("retried run = %+v, want attempt 2, succeeded, and retained instructions", retried)
	}
	if !strings.Contains(retried.Output, "识别风险") {
		t.Fatalf("custom mock output did not use role instructions: %q", retried.Output)
	}
}

func TestCancel(t *testing.T) {
	st, rn, taskID := setup(t, "慢慢想", 5*time.Second)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- rn.RunTask(ctx, taskID) }()
	time.Sleep(80 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("RunTask did not return after cancel")
	}
	task, _ := st.GetTask(taskID)
	if task.Status != domain.StatusCanceled {
		t.Fatalf("task status = %s, want canceled", task.Status)
	}
}
