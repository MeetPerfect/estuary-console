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
	runs, err := st.ListRuns(taskID)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 3 || runs[0].Role != domain.RoleAnalyst || runs[1].Role != domain.RoleCritic {
		t.Fatalf("default runs = %+v, want analyst, critic and summarizer", runs)
	}
}

func TestCustomAgentRolesAndClone(t *testing.T) {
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

	form := url.Values{
		"prompt":      {"设计一个新产品"},
		"agent_roles": {"产品经理|分析用户需求|2\n风险审查员|识别主要风险|1"},
	}
	resp, err := client.PostForm(srv.URL+"/tasks", form)
	if err != nil {
		t.Fatal(err)
	}
	location := resp.Header.Get("Location")
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("create custom task: status %d", resp.StatusCode)
	}
	taskID := strings.TrimPrefix(location, "/tasks/")
	task, err := st.GetTask(taskID)
	if err != nil {
		t.Fatal(err)
	}
	if len(task.AgentRoles) != 2 || task.AgentRoles[0].Count != 2 || task.AgentRoles[1].Instructions != "识别主要风险" {
		t.Fatalf("persisted task roles = %+v", task.AgentRoles)
	}
	runs, err := st.ListRuns(taskID)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 4 {
		t.Fatalf("custom task has %d runs, want three custom runs and one summarizer", len(runs))
	}
	customCount := 0
	for _, run := range runs {
		if run.Role != domain.RoleSummarizer {
			customCount++
			if run.Instructions == "" {
				t.Fatalf("custom run %s lost its instructions", run.ID)
			}
		}
	}
	if customCount != 3 {
		t.Fatalf("custom run count = %d, want 3", customCount)
	}

	resp, err = client.Post(srv.URL+location+"/clone", "application/x-www-form-urlencoded", nil)
	if err != nil {
		t.Fatal(err)
	}
	cloneLocation := resp.Header.Get("Location")
	resp.Body.Close()
	cloned, err := st.GetTask(strings.TrimPrefix(cloneLocation, "/tasks/"))
	if err != nil {
		t.Fatal(err)
	}
	if len(cloned.AgentRoles) != len(task.AgentRoles) ||
		cloned.AgentRoles[0] != task.AgentRoles[0] || cloned.AgentRoles[1] != task.AgentRoles[1] {
		t.Fatalf("cloned roles = %+v, want %+v", cloned.AgentRoles, task.AgentRoles)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		original, originalErr := st.GetTask(taskID)
		cloned, cloneErr := st.GetTask(cloned.ID)
		if originalErr == nil && cloneErr == nil && original.Status.Terminal() && cloned.Status.Terminal() {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("custom tasks did not finish in time (original=%s, clone=%s)", original.Status, cloned.Status)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestDebateTaskConfigurationCloneSSEAndPage(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	broker := events.NewBroker()
	rn := runner.New(st, agent.MockAgent{Delay: time.Millisecond}, broker, 30*time.Second, 3)
	srv := httptest.NewServer(New(st, rn, broker, "Mock").Handler())
	defer srv.Close()
	client := &http.Client{CheckRedirect: func(req *http.Request, via []*http.Request) error {
		return http.ErrUseLastResponse
	}}

	resp, err := client.PostForm(srv.URL+"/tasks", url.Values{
		"prompt":        {"检查新方案"},
		"mode":          {domain.TaskModeDebate},
		"debate_rounds": {"3"},
	})
	if err != nil {
		t.Fatal(err)
	}
	location := resp.Header.Get("Location")
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("create debate task: status = %d", resp.StatusCode)
	}
	taskID := strings.TrimPrefix(location, "/tasks/")
	task, err := st.GetTask(taskID)
	if err != nil {
		t.Fatal(err)
	}
	if task.Mode != domain.TaskModeDebate || task.DebateRounds != 3 {
		t.Fatalf("persisted debate config = mode %q rounds %d", task.Mode, task.DebateRounds)
	}
	runs, err := st.ListRuns(taskID)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 7 {
		t.Fatalf("debate runs = %d, want 6 role runs and a summarizer", len(runs))
	}
	for _, run := range runs {
		if run.Role != domain.RoleSummarizer && (run.Round < 1 || run.Round > 3) {
			t.Fatalf("debate run has invalid round: %+v", run)
		}
		if run.Role == domain.RoleCritic && run.Name != "挑战者" {
			t.Fatalf("debate critic name = %q, want 挑战者", run.Name)
		}
	}

	deadline := time.Now().Add(5 * time.Second)
	for {
		task, err = st.GetTask(taskID)
		if err == nil && task.Status.Terminal() {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("debate task did not finish, status=%s err=%v", task.Status, err)
		}
		time.Sleep(10 * time.Millisecond)
	}

	resp, err = http.Get(srv.URL + location + "/events")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(body), `"round":3`) || !strings.Contains(string(body), "task.finished") {
		t.Fatalf("SSE replay missing debate round metadata or terminal event:\n%s", body)
	}
	resp, err = http.Get(srv.URL + location)
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(body), "多轮辩论（3 轮）") || !strings.Contains(string(body), "第 3 轮 · 挑战者") {
		t.Fatalf("debate detail page missing mode or round labels")
	}

	resp, err = client.Post(srv.URL+location+"/clone", "application/x-www-form-urlencoded", nil)
	if err != nil {
		t.Fatal(err)
	}
	cloneLocation := resp.Header.Get("Location")
	resp.Body.Close()
	clone, err := st.GetTask(strings.TrimPrefix(cloneLocation, "/tasks/"))
	if err != nil {
		t.Fatal(err)
	}
	if clone.Mode != task.Mode || clone.DebateRounds != task.DebateRounds || clone.Prompt != task.Prompt {
		t.Fatalf("cloned debate config = %+v, want mode %q rounds %d prompt %q", clone, task.Mode, task.DebateRounds, task.Prompt)
	}
}

func TestCreateTaskRejectsInvalidAgentRoles(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	broker := events.NewBroker()
	rn := runner.New(st, agent.MockAgent{Delay: time.Millisecond}, broker, 30*time.Second, 3)
	srv := httptest.NewServer(New(st, rn, broker, "Mock").Handler())
	defer srv.Close()

	resp, err := http.PostForm(srv.URL+"/tasks", url.Values{
		"prompt":      {"有效问题"},
		"agent_roles": {"角色|角色指令|0"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid role config status = %d, want 400", resp.StatusCode)
	}
}

func TestCreateTaskRejectsInvalidDebateConfiguration(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	broker := events.NewBroker()
	rn := runner.New(st, agent.MockAgent{Delay: time.Millisecond}, broker, 30*time.Second, 3)
	srv := httptest.NewServer(New(st, rn, broker, "Mock").Handler())
	defer srv.Close()

	for _, form := range []url.Values{
		{"prompt": {"问题"}, "mode": {domain.TaskModeDebate}, "debate_rounds": {"1"}},
		{"prompt": {"问题"}, "mode": {domain.TaskModeDebate}, "debate_rounds": {"4"}},
		{"prompt": {"问题"}, "mode": {domain.TaskModeDebate}, "debate_rounds": {"2"}, "agent_roles": {"审查员|识别风险|1"}},
	} {
		resp, err := http.PostForm(srv.URL+"/tasks", form)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("invalid debate config status = %d, want 400 for %v", resp.StatusCode, form)
		}
	}
}

func TestParseAgentRolesValidation(t *testing.T) {
	tests := []struct {
		name    string
		raw     string
		want    int
		wantErr bool
	}{
		{name: "default", raw: "", want: 0},
		{name: "valid", raw: "顾问|给出行动建议|2\n审查员|检查主要风险|1", want: 2},
		{name: "invalid count", raw: "顾问|给出建议|0", wantErr: true},
		{name: "duplicate names", raw: "顾问|给出建议|1\n顾问|再给建议|1", wantErr: true},
		{name: "too many roles", raw: "a|x|1\nb|x|1\nc|x|1\nd|x|1\ne|x|1\nf|x|1", wantErr: true},
		{name: "too many agents", raw: "a|x|5\nb|x|5\nc|x|1", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			roles, err := parseAgentRoles(tt.raw)
			if (err != nil) != tt.wantErr {
				t.Fatalf("parseAgentRoles(%q) error = %v, wantErr %v", tt.raw, err, tt.wantErr)
			}
			if err == nil && len(roles) != tt.want {
				t.Fatalf("parsed %d roles, want %d", len(roles), tt.want)
			}
		})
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
