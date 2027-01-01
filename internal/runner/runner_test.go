package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MeetPerfect/estuary-console/internal/agent"
	"github.com/MeetPerfect/estuary-console/internal/domain"
	"github.com/MeetPerfect/estuary-console/internal/events"
	"github.com/MeetPerfect/estuary-console/internal/store"
)

type debateRecorder struct {
	mu                sync.Mutex
	inputs            []agent.Input
	firstRoundStarted int
	firstRoundReady   chan struct{}
	failFirstCritic   bool
	criticFailed      bool
}

func newDebateRecorder(failFirstCritic bool) *debateRecorder {
	return &debateRecorder{
		firstRoundReady: make(chan struct{}),
		failFirstCritic: failFirstCritic,
	}
}

func (a *debateRecorder) Run(ctx context.Context, in agent.Input) (agent.Output, error) {
	round := 1
	if in.Context != "" {
		marker := strings.LastIndex(in.Context, "round")
		if marker < 0 {
			return agent.Output{}, fmt.Errorf("could not infer debate round from context %q", in.Context)
		}
		if _, err := fmt.Sscanf(in.Context[marker:], "round%d", &round); err != nil {
			return agent.Output{}, fmt.Errorf("could not infer debate round from context %q", in.Context)
		}
		round++
	}

	a.mu.Lock()
	a.inputs = append(a.inputs, in)
	if round == 1 {
		a.firstRoundStarted++
		if a.firstRoundStarted == 2 {
			close(a.firstRoundReady)
		}
	}
	fail := a.failFirstCritic && in.Role == domain.RoleCritic && !a.criticFailed
	if fail {
		a.criticFailed = true
	}
	firstRoundReady := a.firstRoundReady
	a.mu.Unlock()

	if round == 1 {
		select {
		case <-ctx.Done():
			return agent.Output{}, ctx.Err()
		case <-firstRoundReady:
		}
	}
	if fail {
		return agent.Output{}, fmt.Errorf("test critic failure")
	}
	text := fmt.Sprintf("%s-round%d", in.Role, round)
	if in.OnDelta != nil {
		in.OnDelta(text)
	}
	return agent.Output{Text: text}, nil
}

func (a *debateRecorder) recordedInputs() []agent.Input {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]agent.Input(nil), a.inputs...)
}

type blockingDebateAgent struct{}

func (blockingDebateAgent) Run(ctx context.Context, in agent.Input) (agent.Output, error) {
	<-ctx.Done()
	return agent.Output{}, ctx.Err()
}

func setupDebate(t *testing.T, rounds int, ag agent.Agent) (*store.Store, *Runner, string) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "debate.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	taskID := "task_debate"
	runs := make([]domain.AgentRun, 0, rounds*2+1)
	for round := 1; round <= rounds; round++ {
		runs = append(runs,
			domain.AgentRun{ID: fmt.Sprintf("run_analyst_%d", round), TaskID: taskID, Role: domain.RoleAnalyst, Round: round, Name: "分析师", Status: domain.StatusPending, Attempt: 1},
			domain.AgentRun{ID: fmt.Sprintf("run_critic_%d", round), TaskID: taskID, Role: domain.RoleCritic, Round: round, Name: "挑战者", Status: domain.StatusPending, Attempt: 1},
		)
	}
	runs = append(runs, domain.AgentRun{
		ID: "run_summarizer", TaskID: taskID, Role: domain.RoleSummarizer,
		Name: "总结者", Status: domain.StatusPending, Attempt: 1,
	})
	if err := st.CreateTask(domain.Task{
		ID: taskID, Prompt: "评估方案", Mode: domain.TaskModeDebate,
		DebateRounds: rounds, Status: domain.StatusPending,
	}, runs); err != nil {
		t.Fatal(err)
	}
	rn := New(st, ag, events.NewBroker(), 30*time.Second, 3)
	return st, rn, taskID
}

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

func TestDebateRoundsUseOpposingPreviousOutputInOrder(t *testing.T) {
	recorder := newDebateRecorder(false)
	st, rn, taskID := setupDebate(t, 3, recorder)
	if err := rn.RunTask(context.Background(), taskID); err != nil {
		t.Fatal(err)
	}
	task, err := st.GetTask(taskID)
	if err != nil {
		t.Fatal(err)
	}
	if task.Status != domain.StatusSucceeded {
		t.Fatalf("task status = %s, want succeeded", task.Status)
	}

	contexts := make(map[string]string)
	for _, in := range recorder.recordedInputs() {
		if in.Role == domain.RoleSummarizer {
			continue
		}
		round := 1
		if in.Context != "" {
			marker := strings.LastIndex(in.Context, "round")
			if marker < 0 {
				t.Fatalf("could not infer round from input context %q", in.Context)
			}
			if _, err := fmt.Sscanf(in.Context[marker:], "round%d", &round); err != nil {
				t.Fatalf("could not infer round from input context %q", in.Context)
			}
			round++
		}
		contexts[fmt.Sprintf("%s:%d", in.Role, round)] = in.Context
	}
	for round := 1; round <= 3; round++ {
		for _, role := range []string{domain.RoleAnalyst, domain.RoleCritic} {
			got := contexts[fmt.Sprintf("%s:%d", role, round)]
			if round == 1 {
				if got != "" {
					t.Fatalf("round 1 %s context = %q, want empty", role, got)
				}
				continue
			}
			opponent := domain.RoleAnalyst
			if role == domain.RoleAnalyst {
				opponent = domain.RoleCritic
			}
			want := fmt.Sprintf("%s-round%d", opponent, round-1)
			if !strings.HasSuffix(got, want) {
				t.Fatalf("round %d %s context = %q, want opposing output %q", round, role, got, want)
			}
		}
	}

	events, err := st.ListEvents(taskID, 0)
	if err != nil {
		t.Fatal(err)
	}
	roundOneStarts := 0
	for _, event := range events {
		if event.Type != "agent.started" {
			continue
		}
		var payload struct {
			Role  string `json:"role"`
			Round int    `json:"round"`
		}
		if err := json.Unmarshal([]byte(event.Payload), &payload); err != nil {
			t.Fatal(err)
		}
		if payload.Role == domain.RoleSummarizer {
			continue
		}
		if payload.Round == 2 && roundOneStarts != 2 {
			t.Fatalf("round 2 started after %d round 1 agents, want both", roundOneStarts)
		}
		if payload.Round == 1 {
			roundOneStarts++
		}
	}
}

func TestDebateFailureRetryResumesSkippedRounds(t *testing.T) {
	recorder := newDebateRecorder(true)
	st, rn, taskID := setupDebate(t, 3, recorder)
	if err := rn.RunTask(context.Background(), taskID); err != nil {
		t.Fatal(err)
	}
	task, _ := st.GetTask(taskID)
	if task.Status != domain.StatusPartial {
		t.Fatalf("task status after failure = %s, want partial", task.Status)
	}
	critic, err := st.GetRun("run_critic_1")
	if err != nil {
		t.Fatal(err)
	}
	runs, err := st.ListRuns(taskID)
	if err != nil {
		t.Fatal(err)
	}
	for _, run := range runs {
		if run.Round > 1 && run.Status != domain.StatusSkipped {
			t.Fatalf("round %d %s status = %s, want skipped after earlier failure", run.Round, run.Role, run.Status)
		}
	}
	if err := rn.RetryRun(context.Background(), critic.ID); err != nil {
		t.Fatal(err)
	}
	task, _ = st.GetTask(taskID)
	if task.Status != domain.StatusSucceeded {
		t.Fatalf("task status after retry = %s, want succeeded", task.Status)
	}
	runs, _ = st.ListRuns(taskID)
	for _, run := range runs {
		if run.Status != domain.StatusSucceeded {
			t.Fatalf("run round %d %s status = %s, want succeeded", run.Round, run.Role, run.Status)
		}
		if run.Role == domain.RoleCritic && run.Round == 1 && run.Attempt != 2 {
			t.Fatalf("first critic attempt = %d, want 2", run.Attempt)
		}
	}
}

func TestDebateTimeoutCancelsCurrentRoundAndSkipsLaterRounds(t *testing.T) {
	st, rn, taskID := setupDebate(t, 3, blockingDebateAgent{})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if err := rn.RunTask(ctx, taskID); err != nil {
		t.Fatal(err)
	}
	task, _ := st.GetTask(taskID)
	if task.Status != domain.StatusCanceled || task.Error != "任务超时" {
		t.Fatalf("task after timeout = status %s error %q, want canceled with timeout reason", task.Status, task.Error)
	}
	runs, _ := st.ListRuns(taskID)
	for _, run := range runs {
		switch {
		case run.Role == domain.RoleSummarizer:
			if run.Status != domain.StatusCanceled {
				t.Fatalf("summarizer status = %s, want canceled", run.Status)
			}
		case run.Round == 1:
			if run.Status != domain.StatusCanceled || run.Error != "任务超时" {
				t.Fatalf("round 1 %s = status %s error %q, want canceled by timeout", run.Role, run.Status, run.Error)
			}
		case run.Status != domain.StatusSkipped:
			t.Fatalf("round %d %s status = %s, want skipped", run.Round, run.Role, run.Status)
		}
	}
}
