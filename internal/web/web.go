package web

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html/template"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/MeetPerfect/estuary-console/internal/domain"
	"github.com/MeetPerfect/estuary-console/internal/events"
	"github.com/MeetPerfect/estuary-console/internal/runner"
	"github.com/MeetPerfect/estuary-console/internal/store"
	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
)

type Server struct {
	store  *store.Store
	runner *runner.Runner
	broker *events.Broker
	mode   string
	tmpl   *template.Template
}

func New(s *store.Store, r *runner.Runner, b *events.Broker, mode string) *Server {
	tmpl := template.Must(template.New("").Funcs(template.FuncMap{
		"statusLabel": statusLabel,
		"timeFmt":     func(t time.Time) string { return t.Local().Format("01-02 15:04:05") },
		"duration": func(d time.Duration) string {
			if d <= 0 {
				return "—"
			}
			return d.Round(10 * time.Millisecond).String()
		},
		"truncate": func(s string, n int) string {
			if utf8.RuneCountInString(s) <= n {
				return s
			}
			return string([]rune(s)[:n]) + "…"
		},
	}).Parse(pageTemplates))
	return &Server{store: s, runner: r, broker: b, mode: mode, tmpl: tmpl}
}

func (s *Server) Handler() http.Handler {
	r := chi.NewRouter()
	r.Use(middleware.Recoverer)
	r.Get("/", s.index)
	r.Post("/tasks", s.createTask)
	r.Get("/tasks/{id}", s.taskDetail)
	r.Get("/tasks/{id}/fragment", s.taskFragment)
	r.Get("/tasks/{id}/events", s.taskEvents)
	r.Post("/tasks/{id}/cancel", s.cancelTask)
	r.Post("/tasks/{id}/clone", s.cloneTask)
	r.Get("/tasks/{id}/export.md", s.exportTask)
	r.Post("/agent-runs/{id}/retry", s.retryRun)
	r.Get("/healthz", s.healthz)
	return r
}

type pageData struct {
	Mode  string
	Tasks []domain.Task
	Task  domain.Task
	Runs  []domain.AgentRun
	Error string
}

func (s *Server) index(w http.ResponseWriter, req *http.Request) {
	tasks, err := s.store.ListTasks(50)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.render(w, "index", pageData{Mode: s.mode, Tasks: tasks})
}

func (s *Server) createTask(w http.ResponseWriter, req *http.Request) {
	req.Body = http.MaxBytesReader(w, req.Body, 64*1024)
	if err := req.ParseForm(); err != nil {
		s.renderCreateError(w, "表单过大或格式无效。")
		return
	}
	prompt := strings.TrimSpace(req.Form.Get("prompt"))
	if prompt == "" || utf8.RuneCountInString(prompt) > 8000 {
		s.renderCreateError(w, "问题不能为空，且不超过 8000 字。")
		return
	}
	agentRoles, err := parseAgentRoles(req.Form.Get("agent_roles"))
	if err != nil {
		s.renderCreateError(w, err.Error())
		return
	}
	mode := strings.TrimSpace(req.Form.Get("mode"))
	if mode == "" {
		mode = domain.TaskModeParallel
	}
	debateRounds := 0
	if mode == domain.TaskModeDebate {
		roundsText := strings.TrimSpace(req.Form.Get("debate_rounds"))
		if roundsText == "" {
			roundsText = "2"
		}
		debateRounds, err = strconv.Atoi(roundsText)
		if err != nil {
			s.renderCreateError(w, "辩论轮数必须是 2 到 3 的整数。")
			return
		}
	}
	if err := domain.ValidateTaskConfig(mode, debateRounds, agentRoles); err != nil {
		s.renderCreateError(w, err.Error())
		return
	}
	taskID, err := s.startNewTask(prompt, agentRoles, mode, debateRounds)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	http.Redirect(w, req, "/tasks/"+taskID, http.StatusSeeOther)
}

func (s *Server) renderCreateError(w http.ResponseWriter, message string) {
	tasks, err := s.store.ListTasks(50)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusBadRequest)
	s.render(w, "index", pageData{Mode: s.mode, Tasks: tasks, Error: message})
}

func parseAgentRoles(raw string) ([]domain.AgentRole, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	lines := strings.Split(raw, "\n")
	var roles []domain.AgentRole
	totalAgents := 0
	names := make(map[string]struct{})
	for lineNo, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.Split(line, "|")
		if len(parts) != 3 {
			return nil, fmt.Errorf("第 %d 行格式无效，请使用“名称|角色指令|数量”。", lineNo+1)
		}
		name := strings.TrimSpace(parts[0])
		instructions := strings.TrimSpace(parts[1])
		countText := strings.TrimSpace(parts[2])
		if name == "" || utf8.RuneCountInString(name) > 40 {
			return nil, fmt.Errorf("第 %d 行的角色名称不能为空，且不超过 40 字。", lineNo+1)
		}
		if instructions == "" || utf8.RuneCountInString(instructions) > 500 {
			return nil, fmt.Errorf("第 %d 行的角色指令不能为空，且不超过 500 字。", lineNo+1)
		}
		if _, exists := names[strings.ToLower(name)]; exists {
			return nil, fmt.Errorf("角色名称“%s”重复。", name)
		}
		count, err := strconv.Atoi(countText)
		if err != nil || count < 1 || count > 5 {
			return nil, fmt.Errorf("第 %d 行的数量必须是 1 到 5 的整数。", lineNo+1)
		}
		if len(roles) == 5 {
			return nil, fmt.Errorf("最多配置 5 种自定义角色。")
		}
		totalAgents += count
		if totalAgents > 10 {
			return nil, fmt.Errorf("自定义 Agent 总数不能超过 10。")
		}
		names[strings.ToLower(name)] = struct{}{}
		roles = append(roles, domain.AgentRole{Name: name, Instructions: instructions, Count: count})
	}
	if len(roles) == 0 {
		return nil, nil
	}
	return roles, nil
}

// startNewTask creates either the three legacy runs or the configured roles,
// always followed by one summarizer. Clone-and-rerun uses the same path.
func (s *Server) startNewTask(prompt string, agentRoles []domain.AgentRole, mode string, debateRounds int) (string, error) {
	taskID := newID("task")
	task := domain.Task{
		ID: taskID, Prompt: prompt, AgentRoles: agentRoles, Mode: mode,
		DebateRounds: debateRounds, Status: domain.StatusPending,
	}
	runs := make([]domain.AgentRun, 0)
	if len(agentRoles) == 0 {
		rounds := 1
		analystInstructions, challengerInstructions := "", ""
		if mode == domain.TaskModeDebate {
			rounds = debateRounds
			analystInstructions = "你是一名分析师。针对用户问题给出结构化方案；若有挑战者上一轮的观点，请逐条回应，明确采纳、补充或反驳，再给出修订后的结论。用中文回答。"
			challengerInstructions = "你是一名挑战者。若有分析师上一轮的方案，请指出其漏洞、风险和错误假设，也要承认合理部分并补充更稳健的方案。用中文回答。"
		}
		for round := 1; round <= rounds; round++ {
			criticName := "挑刺者"
			runRound := 0
			if mode == domain.TaskModeDebate {
				criticName = "挑战者"
				runRound = round
			}
			runs = append(runs,
				domain.AgentRun{
					ID: newID("run"), TaskID: taskID, Role: domain.RoleAnalyst, Round: runRound,
					Name: "分析师", Instructions: analystInstructions, Status: domain.StatusPending, Attempt: 1,
				},
				domain.AgentRun{
					ID: newID("run"), TaskID: taskID, Role: domain.RoleCritic, Round: runRound,
					Name: criticName, Instructions: challengerInstructions, Status: domain.StatusPending, Attempt: 1,
				},
			)
		}
	} else {
		for i, role := range agentRoles {
			for n := 1; n <= role.Count; n++ {
				name := role.Name
				if role.Count > 1 {
					name = fmt.Sprintf("%s %d", name, n)
				}
				runs = append(runs, domain.AgentRun{
					ID: newID("run"), TaskID: taskID, Role: fmt.Sprintf("custom_%d", i),
					Name: name, Instructions: role.Instructions, Status: domain.StatusPending, Attempt: 1,
				})
			}
		}
	}
	summaryInstructions := ""
	if mode == domain.TaskModeDebate {
		summaryInstructions = "你是一名总结者。综合分析师与挑战者每一轮的意见和回应，提炼有依据的结论、关键步骤与主要风险；避免简单复述。用中文回答。"
	}
	runs = append(runs, domain.AgentRun{
		ID: newID("run"), TaskID: taskID, Role: domain.RoleSummarizer,
		Name: "总结者", Instructions: summaryInstructions, Status: domain.StatusPending, Attempt: 1,
	})
	if err := s.store.CreateTask(task, runs); err != nil {
		return "", err
	}
	s.runner.StartTask(taskID)
	return taskID, nil
}

// cloneTask reruns an existing task's prompt as a brand-new task.
func (s *Server) cloneTask(w http.ResponseWriter, req *http.Request) {
	orig, err := s.store.GetTask(chi.URLParam(req, "id"))
	if err != nil {
		http.NotFound(w, req)
		return
	}
	taskID, err := s.startNewTask(orig.Prompt, orig.AgentRoles, orig.Mode, orig.DebateRounds)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	http.Redirect(w, req, "/tasks/"+taskID, http.StatusSeeOther)
}

// exportTask downloads the task result as a Markdown file.
func (s *Server) exportTask(w http.ResponseWriter, req *http.Request) {
	data, err := s.loadTask(chi.URLParam(req, "id"))
	if err != nil {
		http.NotFound(w, req)
		return
	}
	w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=\"estuary-%s.md\"", data.Task.ID))
	fmt.Fprint(w, renderMarkdown(data))
}

func renderMarkdown(data pageData) string {
	var b strings.Builder
	t := data.Task
	fmt.Fprintf(&b, "# Estuary Console 任务结果\n\n")
	fmt.Fprintf(&b, "- 任务 ID：%s\n", t.ID)
	fmt.Fprintf(&b, "- 状态：%s（%s）\n", statusLabel(t.Status), t.Status)
	fmt.Fprintf(&b, "- 创建时间：%s\n", t.CreatedAt.Local().Format("2006-01-02 15:04:05"))
	if t.FinishedAt != nil {
		fmt.Fprintf(&b, "- 完成时间：%s\n", t.FinishedAt.Local().Format("2006-01-02 15:04:05"))
	}
	fmt.Fprintf(&b, "\n## 问题\n\n%s\n", t.Prompt)
	if t.Error != "" {
		fmt.Fprintf(&b, "\n## 任务错误\n\n%s\n", t.Error)
	}
	if t.FinalOutput != "" {
		fmt.Fprintf(&b, "\n## 最终结论\n\n%s\n", t.FinalOutput)
	}
	for _, run := range data.Runs {
		fmt.Fprintf(&b, "\n## %s\n\n", run.Name)
		fmt.Fprintf(&b, "- 状态：%s（%s）\n", statusLabel(run.Status), run.Status)
		fmt.Fprintf(&b, "- 尝试次数：第 %d 次\n", run.Attempt)
		if run.PromptTokens > 0 || run.CompletionTokens > 0 {
			fmt.Fprintf(&b, "- Token 用量：%d + %d\n", run.PromptTokens, run.CompletionTokens)
		}
		if run.Error != "" {
			fmt.Fprintf(&b, "\n### 错误\n\n%s\n", run.Error)
		}
		if run.Output != "" {
			fmt.Fprintf(&b, "\n### 输出\n\n%s\n", run.Output)
		}
	}
	return b.String()
}

func (s *Server) loadTask(id string) (pageData, error) {
	task, err := s.store.GetTask(id)
	if err != nil {
		return pageData{}, err
	}
	runs, err := s.store.ListRuns(id)
	if err != nil {
		return pageData{}, err
	}
	// Keep the familiar default order and make custom role ordering stable.
	rank := func(role string) int {
		switch role {
		case domain.RoleAnalyst:
			return 0
		case domain.RoleCritic:
			return 1
		case domain.RoleSummarizer:
			return 3
		default:
			return 2
		}
	}
	sort.SliceStable(runs, func(i, j int) bool {
		if runs[i].Role == domain.RoleSummarizer || runs[j].Role == domain.RoleSummarizer {
			return runs[j].Role == domain.RoleSummarizer && runs[i].Role != domain.RoleSummarizer
		}
		if task.Mode == domain.TaskModeDebate && runs[i].Round != runs[j].Round {
			return runs[i].Round < runs[j].Round
		}
		if rank(runs[i].Role) != rank(runs[j].Role) {
			return rank(runs[i].Role) < rank(runs[j].Role)
		}
		if runs[i].Role != runs[j].Role {
			return runs[i].Role < runs[j].Role
		}
		return runs[i].Name < runs[j].Name
	})
	return pageData{Mode: s.mode, Task: task, Runs: runs}, nil
}

func (s *Server) taskDetail(w http.ResponseWriter, req *http.Request) {
	data, err := s.loadTask(chi.URLParam(req, "id"))
	if err != nil {
		http.NotFound(w, req)
		return
	}
	s.render(w, "detail", data)
}

func (s *Server) taskFragment(w http.ResponseWriter, req *http.Request) {
	data, err := s.loadTask(chi.URLParam(req, "id"))
	if err != nil {
		http.NotFound(w, req)
		return
	}
	s.render(w, "panel", data)
}

// taskEvents streams persisted events over SSE. It subscribes before
// replaying history, then de-duplicates by event ID, so a refresh or
// reconnect (Last-Event-ID) never loses a state change.
func (s *Server) taskEvents(w http.ResponseWriter, req *http.Request) {
	taskID := chi.URLParam(req, "id")
	if _, err := s.store.GetTask(taskID); err != nil {
		http.NotFound(w, req)
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	var afterID int64
	if v := req.Header.Get("Last-Event-ID"); v != "" {
		afterID, _ = strconv.ParseInt(v, 10, 64)
	}
	if v := req.URL.Query().Get("after"); v != "" {
		afterID, _ = strconv.ParseInt(v, 10, 64)
	}

	live, unsubscribe := s.broker.Subscribe(taskID)
	defer unsubscribe()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")

	send := func(e domain.Event) bool {
		if e.ID <= afterID {
			return false
		}
		afterID = e.ID
		fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", e.ID, e.Type, e.Payload)
		flusher.Flush()
		return e.Type == "task.finished"
	}

	history, err := s.store.ListEvents(taskID, afterID)
	if err != nil {
		return
	}
	for _, e := range history {
		if send(e) {
			return
		}
	}
	// Already finished before we subscribed and nothing left to replay.
	if task, err := s.store.GetTask(taskID); err == nil && task.Status.Terminal() {
		// One more drain in case the finish event landed during replay.
		if rest, err := s.store.ListEvents(taskID, afterID); err == nil {
			for _, e := range rest {
				if send(e) {
					return
				}
			}
		}
		return
	}

	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()
	for {
		select {
		case <-req.Context().Done():
			return
		case e := <-live:
			if send(e) {
				return
			}
		case <-heartbeat.C:
			fmt.Fprint(w, ": heartbeat\n\n")
			flusher.Flush()
		}
	}
}

func (s *Server) cancelTask(w http.ResponseWriter, req *http.Request) {
	id := chi.URLParam(req, "id")
	s.runner.Cancel(id)
	http.Redirect(w, req, "/tasks/"+id, http.StatusSeeOther)
}

func (s *Server) retryRun(w http.ResponseWriter, req *http.Request) {
	taskID, err := s.runner.StartRetry(chi.URLParam(req, "id"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	http.Redirect(w, req, "/tasks/"+taskID, http.StatusSeeOther)
}

func (s *Server) healthz(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok", "mode": s.mode})
}

func (s *Server) render(w http.ResponseWriter, name string, data pageData) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := s.tmpl.ExecuteTemplate(w, name, data); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

func newID(prefix string) string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return prefix + "_" + hex.EncodeToString(b[:])
}

func statusLabel(s domain.Status) string {
	switch s {
	case domain.StatusPending:
		return "排队中"
	case domain.StatusRunning:
		return "运行中"
	case domain.StatusSucceeded:
		return "已完成"
	case domain.StatusPartial:
		return "部分完成"
	case domain.StatusFailed:
		return "失败"
	case domain.StatusCanceled:
		return "已取消"
	case domain.StatusSkipped:
		return "未执行"
	default:
		return string(s)
	}
}
