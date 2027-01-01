package domain

import (
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

type Status string

const (
	StatusPending   Status = "pending"
	StatusRunning   Status = "running"
	StatusSucceeded Status = "succeeded"
	StatusPartial   Status = "partial"
	StatusFailed    Status = "failed"
	StatusCanceled  Status = "canceled"
	StatusSkipped   Status = "skipped"
)

func (s Status) Terminal() bool {
	switch s {
	case StatusSucceeded, StatusPartial, StatusFailed, StatusCanceled, StatusSkipped:
		return true
	default:
		return false
	}
}

const (
	RoleAnalyst    = "analyst"
	RoleCritic     = "critic"
	RoleSummarizer = "summarizer"
)

const (
	TaskModeParallel = "parallel"
	TaskModeDebate   = "debate"
	MinDebateRounds  = 2
	MaxDebateRounds  = 3
)

type AgentRole struct {
	Name         string
	Instructions string
	Count        int
}

func ValidateTaskConfig(mode string, debateRounds int, roles []AgentRole) error {
	if mode == "" {
		mode = TaskModeParallel
	}
	switch mode {
	case TaskModeParallel:
		if debateRounds != 0 {
			return fmt.Errorf("parallel tasks cannot set debate rounds")
		}
	case TaskModeDebate:
		if debateRounds < MinDebateRounds || debateRounds > MaxDebateRounds {
			return fmt.Errorf("debate rounds must be between %d and %d", MinDebateRounds, MaxDebateRounds)
		}
		if len(roles) != 0 {
			return fmt.Errorf("debate mode only supports the default analyst and challenger roles")
		}
	default:
		return fmt.Errorf("unknown task mode %q", mode)
	}

	if len(roles) > 5 {
		return fmt.Errorf("at most 5 custom roles are allowed")
	}
	names := make(map[string]struct{}, len(roles))
	total := 0
	for _, role := range roles {
		name := strings.TrimSpace(role.Name)
		instructions := strings.TrimSpace(role.Instructions)
		if name == "" || utf8.RuneCountInString(name) > 40 || strings.ContainsAny(name, "|\r\n") {
			return fmt.Errorf("custom role names must contain 1 to 40 characters and cannot contain pipes or line breaks")
		}
		if instructions == "" || utf8.RuneCountInString(instructions) > 500 || strings.ContainsAny(instructions, "|\r\n") {
			return fmt.Errorf("custom role instructions must contain 1 to 500 characters and cannot contain pipes or line breaks")
		}
		key := strings.ToLower(name)
		if _, exists := names[key]; exists {
			return fmt.Errorf("custom role names must be unique")
		}
		names[key] = struct{}{}
		if role.Count < 1 || role.Count > 5 {
			return fmt.Errorf("custom role counts must be between 1 and 5")
		}
		total += role.Count
		if total > 10 {
			return fmt.Errorf("custom agent total cannot exceed 10")
		}
	}
	return nil
}

type Task struct {
	ID           string
	Prompt       string
	AgentRoles   []AgentRole
	Mode         string
	DebateRounds int
	Status       Status
	FinalOutput  string
	Error        string
	CreatedAt    time.Time
	UpdatedAt    time.Time
	StartedAt    *time.Time
	FinishedAt   *time.Time
}

type AgentRun struct {
	ID               string
	TaskID           string
	Role             string
	Round            int
	Name             string
	Instructions     string
	Status           Status
	Attempt          int
	Output           string
	Error            string
	PromptTokens     int
	CompletionTokens int
	CreatedAt        time.Time
	UpdatedAt        time.Time
	StartedAt        *time.Time
	FinishedAt       *time.Time
}

func (r AgentRun) Duration() time.Duration {
	if r.StartedAt == nil {
		return 0
	}
	end := time.Now()
	if r.FinishedAt != nil {
		end = *r.FinishedAt
	}
	return end.Sub(*r.StartedAt)
}

type Event struct {
	ID        int64
	TaskID    string
	Type      string
	Payload   string
	CreatedAt time.Time
}
