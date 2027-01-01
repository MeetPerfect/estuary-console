package runner

import (
	"context"
	"encoding/json"
	"errors"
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

// Runner orchestrates parallel tasks or round-based debates, then has the
// summarizer gather whatever succeeded. Every state change is persisted as
// an event first, then published to SSE subscribers for replay.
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
	r.emit(taskID, "task.started", map[string]any{
		"status": domain.StatusRunning, "mode": task.Mode, "debate_rounds": task.DebateRounds,
	})

	if task.Mode == domain.TaskModeDebate {
		if err := r.executeDebateRounds(ctx, task); err != nil {
			return err
		}
	} else {
		var wg sync.WaitGroup
		for _, run := range agents {
			wg.Add(1)
			go func(run domain.AgentRun) {
				defer wg.Done()
				r.executeRun(ctx, task, run, "")
			}(run)
		}
		wg.Wait()
	}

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
	r.emit(task.ID, "task.started", map[string]any{
		"status": domain.StatusRunning, "retry_run_id": runID,
		"mode": task.Mode, "debate_rounds": task.DebateRounds,
	})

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
	if task.Mode == domain.TaskModeDebate {
		if err := r.store.ResetSkippedDebateRuns(task.ID); err != nil {
			return err
		}
		runs, err = r.store.ListRuns(task.ID)
		if err != nil {
			return err
		}
		contextText, err := debateRunContext(run, runs)
		if err != nil {
			return err
		}
		r.executeRun(ctx, task, run, contextText)
		if err := r.executeDebateRounds(ctx, task); err != nil {
			return err
		}
		return r.gatherAndSummarize(ctx, task, summarizer)
	}
	r.executeRun(ctx, task, run, "")
	return r.gatherAndSummarize(ctx, task, summarizer)
}

func (r *Runner) executeDebateRounds(ctx context.Context, task domain.Task) error {
	for round := 1; round <= task.DebateRounds; round++ {
		if ctx.Err() != nil {
			return r.store.SkipPendingDebateRuns(task.ID, round-1, "任务取消或超时，未执行后续辩论轮次")
		}
		runs, err := r.store.ListRuns(task.ID)
		if err != nil {
			return err
		}
		analyst, critic, err := debatePair(runs, round)
		if err != nil {
			return err
		}
		pair := []domain.AgentRun{analyst, critic}
		contexts := make([]string, len(pair))
		for i, run := range pair {
			if run.Round > 1 {
				contexts[i], err = debateRunContext(run, runs)
				if err != nil {
					return err
				}
			}
		}

		var wg sync.WaitGroup
		for i, run := range pair {
			if run.Status != domain.StatusPending {
				continue
			}
			wg.Add(1)
			go func(run domain.AgentRun, contextText string) {
				defer wg.Done()
				r.executeRun(ctx, task, run, contextText)
			}(run, contexts[i])
		}
		wg.Wait()

		runs, err = r.store.ListRuns(task.ID)
		if err != nil {
			return err
		}
		analyst, critic, err = debatePair(runs, round)
		if err != nil {
			return err
		}
		if analyst.Status != domain.StatusSucceeded || critic.Status != domain.StatusSucceeded {
			if err := r.store.SkipPendingDebateRuns(task.ID, round, "前序辩论轮次未完整成功，未执行后续轮次"); err != nil {
				return err
			}
			return nil
		}
	}
	return nil
}

func debatePair(runs []domain.AgentRun, round int) (domain.AgentRun, domain.AgentRun, error) {
	var analyst, critic domain.AgentRun
	foundAnalyst, foundCritic := false, false
	for _, run := range runs {
		if run.Round != round {
			continue
		}
		switch run.Role {
		case domain.RoleAnalyst:
			analyst, foundAnalyst = run, true
		case domain.RoleCritic:
			critic, foundCritic = run, true
		}
	}
	if !foundAnalyst || !foundCritic {
		return domain.AgentRun{}, domain.AgentRun{}, fmt.Errorf("task is missing a debate run for round %d", round)
	}
	return analyst, critic, nil
}

func debateRunContext(run domain.AgentRun, runs []domain.AgentRun) (string, error) {
	if run.Round <= 1 {
		return "", nil
	}
	opponentRole := domain.RoleAnalyst
	if run.Role == domain.RoleAnalyst {
		opponentRole = domain.RoleCritic
	}
	for _, opponent := range runs {
		if opponent.Role == opponentRole && opponent.Round == run.Round-1 {
			if opponent.Status != domain.StatusSucceeded {
				return "", fmt.Errorf("round %d cannot use unsuccessful opposing output from round %d", run.Round, opponent.Round)
			}
			return "请基于对方上一轮的观点进行回应，明确说明采纳、补充或反驳之处：\n" + opponent.Output, nil
		}
	}
	return "", fmt.Errorf("task is missing the opposing output for round %d", run.Round-1)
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
		_ = r.store.FinishRun(summarizer.ID, domain.StatusCanceled, "", stopReason(ctx), 0, 0)
		r.emit(task.ID, "agent.canceled", map[string]any{
			"run_id": summarizer.ID, "role": summarizer.Role, "round": summarizer.Round,
		})
		return r.finishTask(task.ID, domain.StatusCanceled, "", stopReason(ctx))
	}

	parts := make([]string, 0, len(agents))
	succeeded := 0
	for _, run := range agents {
		if run.Status == domain.StatusSucceeded {
			succeeded++
			if task.Mode == domain.TaskModeDebate {
				parts = append(parts, fmt.Sprintf("【第 %d 轮 · %s】\n%s", run.Round, run.Name, run.Output))
			} else {
				parts = append(parts, "【"+run.Name+"】\n"+run.Output)
			}
		} else {
			if task.Mode == domain.TaskModeDebate {
				parts = append(parts, fmt.Sprintf("【第 %d 轮 · %s】未能完成（%s）：%s", run.Round, run.Name, run.Status, run.Error))
			} else {
				parts = append(parts, "【"+run.Name+"】未能完成（"+string(run.Status)+"）："+run.Error)
			}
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
		return r.finishTask(task.ID, domain.StatusCanceled, "", stopReason(ctx))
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
		_ = r.store.FinishRun(run.ID, domain.StatusCanceled, "", stopReason(ctx), 0, 0)
		r.emit(task.ID, "agent.canceled", map[string]any{
			"run_id": run.ID, "role": run.Role, "round": run.Round,
		})
		return
	}

	if err := r.store.MarkRunRunning(run.ID); err != nil {
		log.Printf("mark run %s running: %v", run.ID, err)
		return
	}
	r.emit(task.ID, "agent.started", map[string]any{
		"run_id": run.ID, "role": run.Role, "round": run.Round, "attempt": run.Attempt,
	})

	out, err := r.agent.Run(ctx, agent.Input{
		Role:         run.Role,
		Name:         run.Name,
		Instructions: run.Instructions,
		Prompt:       task.Prompt,
		Context:      contextText,
		Attempt:      run.Attempt,
		OnDelta: func(delta string) {
			r.emit(task.ID, "agent.delta", map[string]any{
				"run_id": run.ID, "role": run.Role, "round": run.Round, "delta": delta,
			})
		},
	})
	if err != nil {
		status := domain.StatusFailed
		eventType := "agent.failed"
		if ctx.Err() != nil {
			status = domain.StatusCanceled
			eventType = "agent.canceled"
		}
		errorText := err.Error()
		if ctx.Err() != nil {
			errorText = stopReason(ctx)
		}
		_ = r.store.FinishRun(run.ID, status, "", errorText, 0, 0)
		r.emit(task.ID, eventType, map[string]any{
			"run_id": run.ID, "role": run.Role, "round": run.Round, "error": errorText,
		})
		return
	}
	_ = r.store.FinishRun(run.ID, domain.StatusSucceeded, out.Text, "", out.PromptTokens, out.CompletionTokens)
	r.emit(task.ID, "agent.succeeded", map[string]any{"run_id": run.ID, "role": run.Role, "round": run.Round})
}

func stopReason(ctx context.Context) string {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return "任务超时"
	}
	return "任务已取消"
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
