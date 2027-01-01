package web

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MeetPerfect/estuary-console/internal/agent"
	"github.com/MeetPerfect/estuary-console/internal/domain"
	"github.com/MeetPerfect/estuary-console/internal/events"
	"github.com/MeetPerfect/estuary-console/internal/runner"
	"github.com/MeetPerfect/estuary-console/internal/store"
)

func TestCreateTaskFlowAndSSE(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	broker := events.NewBroker()
	rn := runner.New(st, agent.MockAgent{Delay: 10 * time.Millisecond}, broker, 30*time.Second, 3)
	srv := httptest.NewServer(New(st, rn, broker, "Mock").Handler())
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/healthz")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("healthz: %v %v", resp, err)
	}
	resp.Body.Close()

	client := &http.Client{CheckRedirect: func(req *http.Request, via []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	resp, err = client.PostForm(srv.URL+"/tasks", url.Values{"prompt": {"如何学 Go"}})
	if err != nil {
		t.Fatal(err)
	}
	location := resp.Header.Get("Location")
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther || !strings.HasPrefix(location, "/tasks/") {
		t.Fatalf("create: status %d location %q", resp.StatusCode, location)
	}
	taskID := strings.TrimPrefix(location, "/tasks/")

	// SSE replay must deliver the terminal event even if we connect late.
	deadline := time.Now().Add(5 * time.Second)
	for {
		task, err := st.GetTask(taskID)
		if err == nil && task.Status == domain.StatusSucceeded {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("task did not succeed in time, status=%s err=%v", task.Status, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	resp, err = http.Get(srv.URL + location + "/events")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(body), "task.finished") {
		t.Fatalf("SSE replay missing task.finished:\n%s", body)
	}

	resp, err = http.Get(srv.URL + location)
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(body), "最终结论") {
		t.Fatalf("detail page missing final output")
	}
	if !strings.Contains(string(body), "克隆重跑") || !strings.Contains(string(body), "/export.md") {
		t.Fatalf("detail page missing clone/export actions")
	}
}

func TestCloneAndExport(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	broker := events.NewBroker()
	rn := runner.New(st, agent.MockAgent{Delay: 10 * time.Millisecond}, broker, 30*time.Second, 3)
	srv := httptest.NewServer(New(st, rn, broker, "Mock").Handler())
	defer srv.Close()
	client := &http.Client{CheckRedirect: func(req *http.Request, via []*http.Request) error {
		return http.ErrUseLastResponse
	}}

	// Seed a finished task directly so export content is deterministic.
	orig := domain.Task{ID: "task_orig", Prompt: "如何学 Go", Status: domain.StatusSucceeded, FinalOutput: "最终结论示例"}
	runs := []domain.AgentRun{
		{ID: "run_a", TaskID: orig.ID, Role: domain.RoleAnalyst, Name: "分析师", Status: domain.StatusSucceeded, Attempt: 1, Output: "分析输出", PromptTokens: 10, CompletionTokens: 20},
		{ID: "run_c", TaskID: orig.ID, Role: domain.RoleCritic, Name: "挑刺者", Status: domain.StatusFailed, Attempt: 1, Error: "挑刺失败原因"},
		{ID: "run_s", TaskID: orig.ID, Role: domain.RoleSummarizer, Name: "总结者", Status: domain.StatusSucceeded, Attempt: 1, Output: "总结输出"},
	}
	if err := st.CreateTask(orig, runs); err != nil {
		t.Fatal(err)
	}
	// CreateTask only persists identity fields; finish rows to seed results.
	if err := st.FinishTask(orig.ID, domain.StatusSucceeded, orig.FinalOutput, ""); err != nil {
		t.Fatal(err)
	}
	for _, run := range runs {
		if err := st.FinishRun(run.ID, run.Status, run.Output, run.Error, run.PromptTokens, run.CompletionTokens); err != nil {
			t.Fatal(err)
		}
	}

	// Export: attachment filename and key sections.
	resp, err := http.Get(srv.URL + "/tasks/task_orig/export.md")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("export status %d", resp.StatusCode)
	}
	if cd := resp.Header.Get("Content-Disposition"); !strings.Contains(cd, "attachment") || !strings.Contains(cd, "task_orig") || !strings.Contains(cd, ".md") {
		t.Fatalf("export Content-Disposition %q", cd)
	}
	for _, want := range []string{"如何学 Go", "已完成", "创建时间", "## 分析师", "分析输出", "## 挑刺者", "挑刺失败原因", "## 总结者", "总结输出", "Token 用量：10 + 20", "最终结论示例"} {
		if !strings.Contains(string(body), want) {
			t.Fatalf("export missing %q:\n%s", want, body)
		}
	}

	// Clone: new task with same prompt, redirect to its detail page.
	resp, err = client.Post(srv.URL+"/tasks/task_orig/clone", "application/x-www-form-urlencoded", nil)
	if err != nil {
		t.Fatal(err)
	}
	location := resp.Header.Get("Location")
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther || !strings.HasPrefix(location, "/tasks/") || location == "/tasks/task_orig" {
		t.Fatalf("clone: status %d location %q", resp.StatusCode, location)
	}
	cloned, err := st.GetTask(strings.TrimPrefix(location, "/tasks/"))
	if err != nil {
		t.Fatal(err)
	}
	if cloned.Prompt != orig.Prompt {
		t.Fatalf("cloned prompt %q, want %q", cloned.Prompt, orig.Prompt)
	}

	// Missing task: both endpoints 404.
	resp, err = client.Post(srv.URL+"/tasks/task_missing/clone", "application/x-www-form-urlencoded", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("clone missing: status %d", resp.StatusCode)
	}
	resp, err = http.Get(srv.URL + "/tasks/task_missing/export.md")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("export missing: status %d", resp.StatusCode)
	}
}
