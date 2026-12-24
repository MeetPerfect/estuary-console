package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/MeetPerfect/estuary-console/internal/domain"
)

func TestLLMAgent(t *testing.T) {
	var gotAuth, gotModel string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		var body struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		gotModel = body.Model
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"结论如下"}}],"usage":{"prompt_tokens":11,"completion_tokens":7}}`))
	}))
	defer srv.Close()

	ag := LLMAgent{BaseURL: srv.URL + "/v1", APIKey: "test-key", Model: "test-model", MaxTokens: 100}
	out, err := ag.Run(context.Background(), Input{Role: domain.RoleAnalyst, Prompt: "问题", Attempt: 1})
	if err != nil {
		t.Fatal(err)
	}
	if out.Text != "结论如下" || out.PromptTokens != 11 || out.CompletionTokens != 7 {
		t.Fatalf("output = %+v", out)
	}
	if gotAuth != "Bearer test-key" || gotModel != "test-model" {
		t.Fatalf("auth=%q model=%q", gotAuth, gotModel)
	}
}

func TestMockAgentFailOnce(t *testing.T) {
	ag := MockAgent{}
	if _, err := ag.Run(context.Background(), Input{Role: domain.RoleCritic, Prompt: "x [fail-critic]", Attempt: 1}); err == nil {
		t.Fatal("first attempt should fail")
	}
	if _, err := ag.Run(context.Background(), Input{Role: domain.RoleCritic, Prompt: "x [fail-critic]", Attempt: 2}); err != nil {
		t.Fatalf("retry should succeed: %v", err)
	}
}
