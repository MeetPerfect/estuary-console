package domain

import "testing"

func TestValidateTaskConfig(t *testing.T) {
	tests := []struct {
		name    string
		mode    string
		rounds  int
		roles   []AgentRole
		wantErr bool
	}{
		{name: "legacy parallel default", mode: "", rounds: 0},
		{name: "parallel custom roles", mode: TaskModeParallel, roles: []AgentRole{{Name: "审查员", Instructions: "识别风险", Count: 2}}},
		{name: "debate at minimum", mode: TaskModeDebate, rounds: MinDebateRounds},
		{name: "debate at maximum", mode: TaskModeDebate, rounds: MaxDebateRounds},
		{name: "debate below minimum", mode: TaskModeDebate, rounds: MinDebateRounds - 1, wantErr: true},
		{name: "debate above maximum", mode: TaskModeDebate, rounds: MaxDebateRounds + 1, wantErr: true},
		{name: "debate with custom roles", mode: TaskModeDebate, rounds: MinDebateRounds, roles: []AgentRole{{Name: "审查员", Instructions: "识别风险", Count: 1}}, wantErr: true},
		{name: "parallel with rounds", mode: TaskModeParallel, rounds: MinDebateRounds, wantErr: true},
		{name: "unknown mode", mode: "unknown", wantErr: true},
		{name: "duplicate role names", mode: TaskModeParallel, roles: []AgentRole{
			{Name: "顾问", Instructions: "给出建议", Count: 1},
			{Name: "顾问", Instructions: "给出意见", Count: 1},
		}, wantErr: true},
		{name: "too many agents", mode: TaskModeParallel, roles: []AgentRole{
			{Name: "顾问", Instructions: "给出建议", Count: 5},
			{Name: "审查员", Instructions: "检查风险", Count: 5},
			{Name: "规划师", Instructions: "列出步骤", Count: 1},
		}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateTaskConfig(tt.mode, tt.rounds, tt.roles)
			if (err != nil) != tt.wantErr {
				t.Fatalf("ValidateTaskConfig() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}
