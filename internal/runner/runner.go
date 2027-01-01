package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/MeetPerfect/estuary-console/internal/agent"
	"github.com/MeetPerfect/estuary-console/internal/domain"
	"github.com/MeetPerfect/estuary-console/internal/events"
	"github.com/MeetPerfect/estuary-console/internal/store"
)

// Runner orchestrates one task: the configured agents fan out in parallel,
// then the summarizer gathers whatever succeeded. Every state change is
// persisted as an event first, then published to SSE subscribers, so a
// page refresh can always replay progress from the database.
type Runner struct {
	store   *store.Store
	agent   agent.Agent
	broker  *events.Broker
	timeout time.Duration
	sem     chan struct{}

	mu      sync.Mutex
	cancels map[string]context.CancelFunc
}

func New(s *store.Store, a agent.Agent, b *events.Broker, timeout time.Duration, maxConcurrency int) *Runner {
	if maxConcurrency < 1 {
		maxConcurrency = 1
	}
	return &Runner{
		store:   s,
		agent:   a,
		broker:  b,
		timeout: timeout,
		sem:     make(chan struct{}, maxConcurrency),
		cancels: make(map[string]context.CancelFunc),
	}
}

// StartTask launches the task in the background and registers its cancel
// function before returning, so an immediate cancel click cannot race it.
func (r *Runner) StartTask(taskID string) {
	ctx, cancel := context.WithTimeout(context.Background(), r.timeout)
	r.register(taskID, cancel)
	go func() {
		defer r.unregister(taskID)
		defer cancel()
		if err := r.RunTask(ctx, taskID); err != nil {
			log.Printf("run task %s: %v", taskID, err)
		}
	}()
}

// StartRetry validates the run synchronously, then retries in background.
// It returns the owning task ID for redirecting the browser.
func (r *Runner) StartRetry(runID string) (string, error) {
	run, err := r.store.GetRun(runID)
	if err != nil {
		return "", err
	}
	if run.Status != domain.StatusFailed && run.Status != domain.StatusCanceled {
		return "", fmt.Errorf("agent run %s is %s, only failed/canceled runs can be retried", runID, run.Status)
	}
	ctx, cancel := context.WithTimeout(context.Background(), r.timeout)
	r.register(run.TaskID, cancel)
	go func() {
		defer r.unregister(run.TaskID)
		defer cancel()
		if err := r.RetryRun(ctx, runID); err != nil {
			log.Printf("retry run %s: %v", runID, err)
		}
	}()
	return run.TaskID, nil
}

// Cancel stops a running task. It reports whether anything was running.
func (r *Runner) Cancel(taskID string) bool {
	r.mu.Lock()
	cancel, ok := r.cancels[taskID]
	r.mu.Unlock()
	if ok {
		cancel()
	}
	return ok
}

func (r *Runner) register(taskID string, cancel context.CancelFunc) {
	r.mu.Lock()
	r.cancels[taskID] = cancel
	r.mu.Unlock()
}

func (r *Runner) unregister(taskID string) {
	r.mu.Lock()
	delete(r.cancels, taskID)
	r.mu.Unlock()
}

func (r *Runner) emit(taskID, eventType string, payload map[string]any) {
	raw, _ := json.Marshal(payload)
	event, err := r.store.AppendEvent(taskID, eventType, string(raw))
	if err != nil {
		log.Printf("append event %s for task %s: %v", eventType, taskID, err)
		return
	}
	r.broker.Publish(event)
}

// RunTask executes the full pipeline synchronously under ctx.
func (r *Runner) RunTask(ctx context.Context, taskID string) error {
	task, err := r.store.GetTask(taskID)
	if err != nil {
		return err
	}
	runs, err := r.store.ListRuns(taskID)
	if err != nil {
		return err
	}
	agents, summarizer, err := splitRuns(runs)
	if err != nil {
		return err
	}

	if err := r.store.MarkTaskRunning(taskID); err != nil {
		return err
	}
	r.emit(taskID, "task.started", map[string]any{"status": domain.StatusRunning})

	var wg sync.WaitGroup
	for _, run := range agents {
		wg.Add(1)
		go func(run domain.AgentRun) {
			defer wg.Done()
			r.executeRun(ctx, task, run, "")
		}(run)
	}
	wg.Wait()

	return r.gatherAndSummarize(ctx, task, summarizer)
}

// RetryRun re-runs one failed/canceled agent, then re-runs the summarizer
// so the final conclusion reflects the new output.
func (r *Runner) RetryRun(ctx context.Context, runID string) error {
	run, err := r.store.GetRun(runID)
	if err != nil {
		return err
	}
	task, err := r.store.GetTask(run.TaskID)
	if err != nil {
		return err
	}
	runs, err := r.store.ListRuns(task.ID)
	if err != nil {
		return err
	}
	_, summarizer, err := splitRuns(runs)
	if err != nil {
		return err
	}

	if err := r.store.MarkTaskRunning(task.ID); err != nil {
		return err
	}
	r.emit(task.ID, "task.started", map[string]any{"status": domain.StatusRunning, "retry_run_id": runID})

	if run.Role == domain.RoleSummarizer {
		if err := r.store.ResetRun(run.ID); err != nil {
			return err
		}
		run.Attempt++
		return r.gatherAndSummarize(ctx, task, run)
	}

	if err := r.store.ResetRun(run.ID); err != nil {
		return err
	}
	run.Attempt++
	if err := r.store.ResetRun(summarizer.ID); err != nil {
		return err
	}
	summarizer.Attempt++
	r.executeRun(ctx, task, run, "")
	return r.gatherAndSummarize(ctx, task, summarizer)
}

// gatherAndSummarize runs the summarizer over every configured agent and
// settles the task's final status.
func (r *Runner) gatherAndSummarize(ctx context.Context, task domain.Task, summarizer domain.AgentRun) error {
	runs, err := r.store.ListRuns(task.ID)
	if err != nil {
		return err
	}
	agents, _, err := splitRuns(runs)
	if err != nil {
		return err
	}

	if ctx.Err() != nil {
		_ = r.store.FinishRun(summarizer.ID, domain.StatusCanceled, "", "任务已取消", 0, 0)
		return r.finishTask(task.ID, domain.StatusCanceled, "", "任务已取消")
	}

	parts := make([]string, 0, len(agents))
	succeeded := 0
	for _, run := range agents {
		if run.Status == domain.StatusSucceeded {
			succeeded++
			parts = append(parts, "【"+run.Name+"】\n"+run.Output)
		} else {
			parts = append(parts, "【"+run.Name+"】未能完成（"+string(run.Status)+"）："+run.Error)
		}
	}
	if succeeded == 0 {
		_ = r.store.FinishRun(summarizer.ID, domain.StatusCanceled, "", "前置 Agent 全部失败，跳过总结", 0, 0)
		return r.finishTask(task.ID, domain.StatusFailed, "", "所有工作 Agent 均未成功")
	}

	r.executeRun(ctx, task, summarizer, strings.Join(parts, "\n\n"))

	// Re-read the summarizer to see how it ended.
	summary, err := r.store.GetRun(summarizer.ID)
	if err != nil {
		return err
	}
	switch {
	case ctx.Err() != nil || summary.Status == domain.StatusCanceled:
		return r.finishTask(task.ID, domain.StatusCanceled, "", "任务已取消")
	case summary.Status != domain.StatusSucceeded:
		return r.finishTask(task.ID, domain.StatusFailed, "", "总结者失败："+summary.Error)
	case succeeded == len(agents):
		return r.finishTask(task.ID, domain.StatusSucceeded, summary.Output, "")
	default:
		return r.finishTask(task.ID, domain.StatusPartial, summary.Output, "部分 Agent 未能完成，结论基于其余结果")
	}
}

func (r *Runner) finishTask(taskID string, status domain.Status, finalOutput, errMsg string) error {
	if err := r.store.FinishTask(taskID, status, finalOutput, errMsg); err != nil {
		return err
	}
	r.emit(taskID, "task.finished", map[string]any{"status": status})
	return nil
}

func (r *Runner) executeRun(ctx context.Context, task domain.Task, run domain.AgentRun, contextText string) {
	// Global concurrency cap across all tasks.
	select {
	case r.sem <- struct{}{}:
		defer func() { <-r.sem }()
	case <-ctx.Done():
		_ = r.store.FinishRun(run.ID, domain.StatusCanceled, "", "任务已取消", 0, 0)
		r.emit(task.ID, "agent.canceled", map[string]any{"run_id": run.ID, "role": run.Role})
		return
	}

	if err := r.store.MarkRunRunning(run.ID); err != nil {
		log.Printf("mark run %s running: %v", run.ID, err)
		return
	}
	r.emit(task.ID, "agent.started", map[string]any{"run_id": run.ID, "role": run.Role, "attempt": run.Attempt})

	out, err := r.agent.Run(ctx, agent.Input{
		Role:         run.Role,
		Name:         run.Name,
		Instructions: run.Instructions,
		Prompt:       task.Prompt,
		Context:      contextText,
		Attempt:      run.Attempt,
		OnDelta: func(delta string) {
			r.emit(task.ID, "agent.delta", map[string]any{"run_id": run.ID, "role": run.Role, "delta": delta})
		},
	})
	if err != nil {
		status := domain.StatusFailed
		eventType := "agent.failed"
		if ctx.Err() != nil {
			status = domain.StatusCanceled
			eventType = "agent.canceled"
		}
		_ = r.store.FinishRun(run.ID, status, "", err.Error(), 0, 0)
		r.emit(task.ID, eventType, map[string]any{"run_id": run.ID, "role": run.Role, "error": err.Error()})
		return
	}
	_ = r.store.FinishRun(run.ID, domain.StatusSucceeded, out.Text, "", out.PromptTokens, out.CompletionTokens)
	r.emit(task.ID, "agent.succeeded", map[string]any{"run_id": run.ID, "role": run.Role})
}

func splitRuns(runs []domain.AgentRun) ([]domain.AgentRun, domain.AgentRun, error) {
	var agents []domain.AgentRun
	var summarizer domain.AgentRun
	foundSummarizer := false
	for _, run := range runs {
		if run.Role == domain.RoleSummarizer {
			if foundSummarizer {
				return nil, domain.AgentRun{}, fmt.Errorf("task has multiple summarizer runs")
			}
			summarizer = run
			foundSummarizer = true
			continue
		}
		agents = append(agents, run)
	}
	if !foundSummarizer {
		return nil, domain.AgentRun{}, fmt.Errorf("task has no summarizer run")
	}
	return agents, summarizer, nil
}
