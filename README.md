# Estuary Console · Agent 任务运行台

一个用 Go 写的单机版多 Agent 任务运行台：输入一个问题，**分析师**与**挑刺者**并行执行，**总结者**汇总成最终结论。页面通过 SSE 实时显示每个 Agent 的状态和逐字流式输出，刷新或断线重连都能从数据库补齐进度。

默认使用 Mock Agent，**不需要任何 API Key 就能完整跑通**（Mock 同样分块流式输出，可直接演示）；配置环境变量后可切换到任意 OpenAI 兼容接口，真实模型走 `stream=true` 逐字推送。

## 快速开始

```bash
go run ./cmd/server
# 打开 http://localhost:8080
```

演示单个 Agent 失败与重试：在问题里加上 `[fail-critic]`（或 `[fail-analyst]` / `[fail-summarizer]`），该 Agent 首次会失败、任务标记为「部分完成」，点「重试」后恢复。

## 接入真实模型

```bash
LLM_API_KEY=sk-... \
LLM_MODEL=gpt-4o-mini \
LLM_BASE_URL=https://api.openai.com/v1 \
go run ./cmd/server
```

API Key 只从环境变量读取，不落库、不进仓库。请求启用流式模式并解析 SSE delta 逐字转发到页面，同时保留 token 用量统计；若兼容接口忽略 `stream` 直接返回普通 JSON，会自动降级为整段输出。

## 配置

| 环境变量 | 默认值 | 说明 |
| --- | --- | --- |
| `ADDR` | `:8080` | 监听地址 |
| `DB_PATH` | `data/estuary.db` | SQLite 文件路径 |
| `ACCESS_PASSWORD` | 空 | 设置至少 12 个字符的访问密码以启用登录保护；留空时关闭 |
| `AUTH_TRUST_PROXY_HTTPS` | `false` | 仅在受信任的 TLS 终止代理后设置为 `true`，让应用接受代理的 HTTPS 标记 |
| `LLM_API_KEY` | 空 | 设置后启用真实模型（需同时设置 `LLM_MODEL`） |
| `LLM_MODEL` | 空 | 模型名 |
| `LLM_BASE_URL` | `https://api.openai.com/v1` | OpenAI 兼容接口地址 |
| `LLM_MAX_TOKENS` | `1200` | 单个 Agent 最大输出 Token |
| `TASK_TIMEOUT` | `120s` | 单任务整体超时 |
| `MAX_CONCURRENCY` | `3` | 全局 Agent 并发上限 |
| `MOCK_DELAY` | `900ms` | Mock Agent 基础延迟 |

## 架构

```text
浏览器 (html/template + 原生 EventSource)
        ↓ HTTP / SSE
Chi 路由 → Handler → Runner 调度器
              goroutine 并行 + context 取消/超时
                    ↙            ↘
            Mock Agent      OpenAI 兼容 Agent
                         ↓
              SQLite：tasks / agent_runs / events
```

关键设计：

- **事件先落库、再推送**。每个状态变化先写 `events` 表再经 SSE 发出，浏览器用 `Last-Event-ID` 断线补齐，刷新页面不丢进度。
- **逐字流式输出**。每个 token delta 作为 `agent.delta` 事件落库并经 SSE 推到对应 Agent 卡片，刷新后能恢复已输出文本；重试时清空旧输出重新流式生成。
- **部分完成是一等状态**。分析师或挑刺者单个失败时，总结者基于其余结果继续，任务标记为 `partial`，失败的 Agent 可单独重试并触发重新总结。
- **取消是真的取消**。任务级 `context` 贯穿到每个 Agent，点取消后 goroutine 和在途 HTTP 请求一起停。
- **护栏**：并发上限、任务超时、单 Agent Token 上限、问题长度上限。

目录：

```text
cmd/server/          入口与优雅停机
internal/config/     环境变量配置
internal/domain/     核心类型与状态机
internal/store/      SQLite 持久化（手写 SQL）
internal/agent/      Agent 接口、Mock、OpenAI 兼容实现
internal/runner/     并行调度、取消、重试、汇总
internal/events/     SSE 事件广播
internal/web/        Chi 路由、页面模板、SSE 接口
```

## 接口

```text
POST /tasks                    创建并启动任务（表单 prompt；可选 agent_roles）
GET  /tasks/{id}               任务详情页
GET  /tasks/{id}/events        SSE 实时进度（支持 Last-Event-ID 补齐）
POST /tasks/{id}/cancel        取消任务
POST /tasks/{id}/clone         克隆重跑（用原问题创建新任务）
GET  /tasks/{id}/export.md     导出任务结果为 Markdown 文件
POST /agent-runs/{id}/retry    重试单个失败/取消的 Agent
GET  /healthz                  健康检查
```

创建任务时可选配置自定义 Agent。表单字段 `agent_roles` 每行使用
`名称|角色指令|数量` 格式，例如：

```text
产品经理|分析用户需求和产品价值|2
风险审查员|识别方案中的主要风险并提出缓解措施|1
```

最多配置 5 种角色，每种数量为 1–5，Agent 总数最多 10；名称最多 40 字，
角色指令最多 500 字，竖线不能出现在字段值中。自定义 Agent 并行执行，
总结者汇总它们的输出。配置保存在任务记录中，克隆时沿用原配置，单个失败
Agent 仍可重试。留空时行为与旧版本一致：分析师、挑刺者并行执行后由总结者汇总。
已有数据库会在启动时自动补充配置列；旧任务继续使用既有 Agent 运行记录。

## 测试与部署

```bash
go test ./...
docker build -t estuary-console .
docker run -p 8080:8080 -v estuary-data:/data estuary-console
```

### 公网访问保护

设置 `ACCESS_PASSWORD`（至少 12 个字符，建议使用密码管理器生成的长随机密码）后，
访问 `/login` 登录。未设置时不启用鉴权，保留原有本地使用方式。启用后所有应用路由
都需要登录，包括任务页面、片段、创建/取消/克隆/重试操作、SSE、Markdown 导出和
`/healthz`。登录失败后同一来源地址 15 分钟内最多尝试 5 次；登录会话保存在进程内，
12 小时到期，登出或重启服务会使会话失效。

密码仅从环境变量读取，不写入数据库或日志。会话 Cookie 使用 `Secure`、
`HttpOnly` 和 `SameSite=Lax`；登录使用独立 CSRF token，任务操作表单也验证 CSRF token。
设置密码后登录请求必须通过 HTTPS。当前 `cmd/server` 使用明文 HTTP listener，公网部署
应由 TLS 反向代理终止 HTTPS。此时需显式设 `AUTH_TRUST_PROXY_HTTPS=true`，并配置代理**覆盖**
`X-Forwarded-Proto` 为实际协议值，而不是透传客户端提供的值。此开关仅信任该头，不验证
代理来源；务必用防火墙将应用监听端口限制为仅受信任代理可达，否则客户端可伪造协议头。
反向代理还应强制 HTTP 跳转 HTTPS，并在代理侧启用登录限速。应用不会信任
`X-Forwarded-For`，因此经代理访问时应用限速按代理的来源地址统计。会话不在多个进程间
共享，部署时使用单个应用实例；重启后用户需要重新登录。不要将带密码保护的实例直接
通过明文 HTTP 暴露到公网。

## 路线图

- [x] LLM 流式输出（逐字推送到页面）
- [x] 自定义 Agent 角色与数量
- [x] 任务克隆重跑、结果导出 Markdown
- [x] 部署到公网时的访问密码
- [ ] 多轮辩论模式（分析师 ↔ 挑刺者互驳后再总结）
