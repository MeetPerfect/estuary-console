package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MeetPerfect/estuary-console/internal/domain"
)

func TestLLMAgentStreaming(t *testing.T) {
	var gotAuth, gotModel, gotSystem string
	var gotStream bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		var body struct {
			Model    string `json:"model"`
			Stream   bool   `json:"stream"`
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		gotModel, gotStream = body.Model, body.Stream
		if len(body.Messages) > 0 {
			gotSystem = body.Messages[0].Content
		}
		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		for _, delta := range []string{"结论", "如下"} {
			fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%q}}]}\n\n", delta)
			flusher.Flush()
		}
		fmt.Fprint(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":11,\"completion_tokens\":7}}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	var deltas []string
	ag := LLMAgent{BaseURL: srv.URL + "/v1", APIKey: "test-key", Model: "test-model", MaxTokens: 100}
	out, err := ag.Run(context.Background(), Input{
		Role: domain.RoleAnalyst, Instructions: "自定义角色指令", Prompt: "问题", Attempt: 1,
		OnDelta: func(d string) { deltas = append(deltas, d) },
	})
	if err != nil {
		t.Fatal(err)
	}
	if out.Text != "结论如下" || out.PromptTokens != 11 || out.CompletionTokens != 7 {
		t.Fatalf("output = %+v", out)
	}
	if strings.Join(deltas, "") != out.Text || len(deltas) != 2 {
		t.Fatalf("deltas = %q, want 2 chunks joining to output", deltas)
	}
	if gotAuth != "Bearer test-key" || gotModel != "test-model" || !gotStream || gotSystem != "自定义角色指令" {
		t.Fatalf("auth=%q model=%q stream=%v system=%q", gotAuth, gotModel, gotStream, gotSystem)
	}
}

func TestLLMAgentNonStreamingFallback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"结论如下"}}],"usage":{"prompt_tokens":11,"completion_tokens":7}}`))
	}))
	defer srv.Close()

	var deltas []string
	ag := LLMAgent{BaseURL: srv.URL + "/v1", APIKey: "test-key", Model: "test-model", MaxTokens: 100}
	out, err := ag.Run(context.Background(), Input{
		Role: domain.RoleAnalyst, Prompt: "问题", Attempt: 1,
		OnDelta: func(d string) { deltas = append(deltas, d) },
	})
	if err != nil {
		t.Fatal(err)
	}
	if out.Text != "结论如下" || strings.Join(deltas, "") != out.Text {
		t.Fatalf("output = %+v deltas=%q", out, deltas)
	}
}

func TestMockAgentStreams(t *testing.T) {
	var deltas []string
	ag := MockAgent{}
	out, err := ag.Run(context.Background(), Input{
		Role: domain.RoleAnalyst, Prompt: "如何学 Go", Attempt: 1,
		OnDelta: func(d string) { deltas = append(deltas, d) },
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(deltas) < 2 || strings.Join(deltas, "") != out.Text {
		t.Fatalf("deltas = %d chunks joining to %q, want output %q", len(deltas), strings.Join(deltas, ""), out.Text)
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

func TestMockAgentDebateUsesChallengerNameAndPriorOutput(t *testing.T) {
	out, err := (MockAgent{}).Run(context.Background(), Input{
		Role: domain.RoleCritic, Name: "挑战者", Prompt: "方案评估",
		Context: "请回应对方观点：方案A", Attempt: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.Text, "挑战者") || !strings.Contains(out.Text, "方案A") {
		t.Fatalf("mock debate output = %q, want challenger label and prior output", out.Text)
	}
}
