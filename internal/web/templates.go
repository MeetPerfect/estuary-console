package web

const pageTemplates = `
{{define "style"}}
<style>
  :root { color-scheme: dark; --bg:#0d1117; --card:#161b22; --border:#30363d; --text:#e6edf3; --muted:#8b949e; --accent:#2ea043; --warn:#d29922; --bad:#f85149; --info:#58a6ff; }
  * { box-sizing: border-box; }
  body { margin:0; background:var(--bg); color:var(--text); font-family:-apple-system,"Segoe UI","PingFang SC","Microsoft YaHei",sans-serif; }
  main { max-width: 880px; margin: 0 auto; padding: 32px 20px 64px; }
  a { color: var(--info); text-decoration: none; }
  h1 { font-size: 26px; margin: 0 0 4px; }
  h2 { font-size: 17px; margin: 28px 0 12px; }
  .sub { color: var(--muted); font-size: 13px; margin-bottom: 24px; }
  .card { background: var(--card); border: 1px solid var(--border); border-radius: 12px; padding: 18px; margin-bottom: 14px; }
  textarea { width:100%; min-height:96px; background:#0d1117; color:var(--text); border:1px solid var(--border); border-radius:8px; padding:12px; font-size:15px; resize:vertical; }
  button { background:var(--accent); color:#fff; border:0; border-radius:8px; padding:9px 18px; font-size:14px; cursor:pointer; margin-top:12px; }
  button.secondary { background:transparent; border:1px solid var(--border); color:var(--text); }
  button.danger { background:transparent; border:1px solid var(--bad); color:var(--bad); }
  .badge { display:inline-block; padding:2px 10px; border-radius:999px; font-size:12px; border:1px solid var(--border); color:var(--muted); }
  .badge.running { color:var(--info); border-color:var(--info); }
  .badge.succeeded { color:var(--accent); border-color:var(--accent); }
  .badge.partial { color:var(--warn); border-color:var(--warn); }
  .badge.failed, .badge.canceled { color:var(--bad); border-color:var(--bad); }
  .row { display:flex; align-items:center; gap:10px; flex-wrap:wrap; }
  .grow { flex:1; }
  .muted { color:var(--muted); font-size:13px; }
  .output { white-space:pre-wrap; word-break:break-word; line-height:1.65; font-size:14.5px; margin-top:10px; }
  .error { color:var(--bad); font-size:14px; margin-top:10px; white-space:pre-wrap; }
  .task-link { display:block; color:var(--text); }
  .task-link:hover .card { border-color:var(--info); }
  form.inline { display:inline; }
  form.inline button, .row a button { margin-top:0; padding:5px 12px; font-size:13px; }
</style>
{{end}}

{{define "index"}}
<!DOCTYPE html>
<html lang="zh-CN"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>Estuary Console · Agent 任务运行台</title>{{template "style"}}</head>
<body><main>
  <div class="row"><h1 class="grow">🌿 Estuary Console</h1>
    {{if .CSRF}}<form class="inline" method="post" action="/logout"><input type="hidden" name="csrf" value="{{.CSRF}}"><button class="secondary" type="submit">退出登录</button></form>{{end}}
  </div>
  <div class="sub">Agent 任务运行台 · 分析师与挑刺者并行，总结者收口 · 当前模式：{{.Mode}}</div>

  <div class="card">
    <form method="post" action="/tasks">
      {{if .CSRF}}<input type="hidden" name="csrf" value="{{.CSRF}}">{{end}}
      <textarea name="prompt" placeholder="输入一个问题或任务，例如：帮我规划一个 Go 学习路线，三个月能独立做 Web 项目" required></textarea>
      <h2>自定义 Agent（可选）</h2>
      <textarea name="agent_roles" placeholder="产品经理|分析用户需求和产品价值|2&#10;风险审查员|重点识别方案中的风险并提出缓解措施|1" style="min-height:84px"></textarea>
      <div class="muted">每行填写“名称|角色指令|数量”；最多 5 种角色、每种 1–5 个、总数不超过 10。留空时使用默认分析师、挑刺者和总结者。角色指令中不能包含竖线。</div>
      {{if .Error}}<div class="error">{{.Error}}</div>{{end}}
      <button type="submit">启动任务</button>
      <span class="muted">小技巧：在问题里加 [fail-critic] 可以演示单个 Agent 失败与重试</span>
    </form>
  </div>

  <h2>历史任务</h2>
  {{range .Tasks}}
  <a class="task-link" href="/tasks/{{.ID}}"><div class="card">
    <div class="row">
      <span class="grow">{{truncate .Prompt 80}}</span>
      <span class="badge {{.Status}}">{{statusLabel .Status}}</span>
      <span class="muted">{{timeFmt .CreatedAt}}</span>
    </div>
  </div></a>
  {{else}}
  <div class="card muted">还没有任务，哥哥在上面输入第一个问题试试。</div>
  {{end}}
</main></body></html>
{{end}}

{{define "panel"}}
<div class="card">
  <div class="row">
    <span class="grow"><strong>{{.Task.Prompt}}</strong></span>
    <span class="badge {{.Task.Status}}">{{statusLabel .Task.Status}}</span>
  </div>
  <div class="muted" style="margin-top:8px">创建于 {{timeFmt .Task.CreatedAt}} · 模式：{{.Mode}}</div>
  <div class="row" style="margin-top:12px">
    {{if eq .Task.Status "running"}}
    <form class="inline" method="post" action="/tasks/{{.Task.ID}}/cancel">
      {{if .CSRF}}<input type="hidden" name="csrf" value="{{.CSRF}}">{{end}}
      <button class="danger" type="submit">取消任务</button>
    </form>
    {{end}}
    <form class="inline" method="post" action="/tasks/{{.Task.ID}}/clone">
      {{if .CSRF}}<input type="hidden" name="csrf" value="{{.CSRF}}">{{end}}
      <button class="secondary" type="submit">克隆重跑</button>
    </form>
    <a href="/tasks/{{.Task.ID}}/export.md"><button class="secondary" type="button">导出 Markdown</button></a>
  </div>
  {{if .Task.Error}}<div class="error">{{.Task.Error}}</div>{{end}}
  {{if .Task.FinalOutput}}
  <h2>最终结论</h2>
  <div class="output">{{.Task.FinalOutput}}</div>
  {{end}}
</div>

{{range .Runs}}
<div class="card">
  <div class="row">
    <strong class="grow">{{.Name}}</strong>
    <span class="muted">第 {{.Attempt}} 次尝试 · 耗时 {{duration .Duration}}{{if .CompletionTokens}} · Token {{.PromptTokens}}+{{.CompletionTokens}}{{end}}</span>
    <span class="badge {{.Status}}">{{statusLabel .Status}}</span>
    {{if or (eq .Status "failed") (eq .Status "canceled")}}
    <form class="inline" method="post" action="/agent-runs/{{.ID}}/retry">
      {{if $.CSRF}}<input type="hidden" name="csrf" value="{{$.CSRF}}">{{end}}
      <button class="secondary" type="submit">重试</button>
    </form>
    {{end}}
  </div>
  <div class="output" id="output-{{.ID}}">{{.Output}}</div>
  {{if .Error}}<div class="error">{{.Error}}</div>{{end}}
</div>
{{end}}
{{end}}

{{define "detail"}}
<!DOCTYPE html>
<html lang="zh-CN"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>任务详情 · Estuary Console</title>{{template "style"}}</head>
<body><main>
  <div class="row"><p class="grow"><a href="/">← 返回任务列表</a></p>
    {{if .CSRF}}<form class="inline" method="post" action="/logout"><input type="hidden" name="csrf" value="{{.CSRF}}"><button class="secondary" type="submit">退出登录</button></form>{{end}}
  </div>
  <div id="panel">{{template "panel" .}}</div>
</main>
<script>
(function () {
  var taskID = "{{.Task.ID}}";
  var terminal = {{if or (eq .Task.Status "succeeded") (eq .Task.Status "partial") (eq .Task.Status "failed") (eq .Task.Status "canceled")}}true{{else}}false{{end}};
  if (terminal) return;
  var source = new EventSource("/tasks/" + taskID + "/events");
  var timer = null;
  var streamed = {}; // run_id -> text received via agent.delta
  function applyStreamed() {
    Object.keys(streamed).forEach(function (runID) {
      var el = document.getElementById("output-" + runID);
      if (el && el.textContent.length < streamed[runID].length) {
        el.textContent = streamed[runID];
      }
    });
  }
  function refresh() {
    clearTimeout(timer);
    timer = setTimeout(function () {
      fetch("/tasks/" + taskID + "/fragment")
        .then(function (r) { return r.text(); })
        .then(function (html) {
          document.getElementById("panel").innerHTML = html;
          applyStreamed();
        });
    }, 120);
  }
  source.addEventListener("agent.delta", function (e) {
    var data = JSON.parse(e.data);
    streamed[data.run_id] = (streamed[data.run_id] || "") + data.delta;
    var el = document.getElementById("output-" + data.run_id);
    if (el) el.textContent = streamed[data.run_id];
  });
  source.addEventListener("agent.started", function (e) {
    var data = JSON.parse(e.data);
    delete streamed[data.run_id]; // retry starts from a clean slate
    refresh();
  });
  ["task.started","agent.succeeded","agent.failed","agent.canceled"].forEach(function (name) {
    source.addEventListener(name, refresh);
  });
  source.addEventListener("task.finished", function () { refresh(); source.close(); });
})();
</script>
</body></html>
{{end}}

{{define "login"}}
<!DOCTYPE html>
<html lang="zh-CN"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>登录 · Estuary Console</title>{{template "style"}}</head>
<body><main>
  <h1>🌿 Estuary Console</h1>
  <div class="card">
    <h2>访问密码</h2>
    <form method="post" action="/login">
      <input type="hidden" name="csrf" value="{{.CSRF}}">
      <input type="password" name="password" autocomplete="current-password" required autofocus
        style="width:100%;background:#0d1117;color:var(--text);border:1px solid var(--border);border-radius:8px;padding:12px;font-size:15px">
      {{if .Error}}<div class="error">{{.Error}}</div>{{end}}
      <button type="submit">登录</button>
    </form>
  </div>
</main></body></html>
{{end}}
`
