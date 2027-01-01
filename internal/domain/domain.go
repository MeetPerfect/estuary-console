package domain

import "time"

type Status string

const (
	StatusPending   Status = "pending"
	StatusRunning   Status = "running"
	StatusSucceeded Status = "succeeded"
	StatusPartial   Status = "partial"
	StatusFailed    Status = "failed"
	StatusCanceled  Status = "canceled"
)

func (s Status) Terminal() bool {
	switch s {
	case StatusSucceeded, StatusPartial, StatusFailed, StatusCanceled:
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

type AgentRole struct {
	Name         string
	Instructions string
	Count        int
}

type Task struct {
	ID          string
	Prompt      string
	AgentRoles  []AgentRole
	Status      Status
	FinalOutput string
	Error       string
	CreatedAt   time.Time
	UpdatedAt   time.Time
	StartedAt   *time.Time
	FinishedAt  *time.Time
}

type AgentRun struct {
	ID               string
	TaskID           string
	Role             string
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
