# Estuary Console · Agent 任务运行台

一个用 Go 写的单机版多 Agent 任务运行台：输入一个问题，默认由**分析师**与**挑刺者**并行执行，再由**总结者**汇总；也可选择多轮辩论，让分析师与**挑战者**基于对方上一轮输出继续回应。页面通过 SSE 实时显示每个 Agent 的状态和逐字流式输出，刷新或断线重连都能从数据库补齐进度。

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
              并行/逐轮调度 + context 取消/超时
                    ↙            ↘
            Mock Agent      OpenAI 兼容 Agent
                         ↓
              SQLite：tasks / agent_runs / events
```

关键设计：

- **事件先落库、再推送**。每个状态变化先写 `events` 表再经 SSE 发出，浏览器用 `Last-Event-ID` 断线补齐，刷新页面不丢进度。
- **逐字流式输出**。每个 token delta 作为 `agent.delta` 事件落库并经 SSE 推到对应 Agent 卡片，刷新后能恢复已输出文本；重试时清空旧输出重新流式生成。
- **部分完成是一等状态**。分析师或挑刺者单个失败时，总结者基于其余结果继续，任务标记为 `partial`，失败的 Agent 可单独重试并触发重新总结。
- **多轮辩论是可选模式**。默认并行模式保持不变；辩论限 2–3 轮，首轮双方并行作答，后续每轮双方并行回应对方上一轮的成功输出，全部完成后总结者汇总轮次记录。辩论模式使用默认分析师/挑战者，不与自定义角色混用。
- **失败后可继续辩论**。某轮有 Agent 失败时，后续轮次标为未执行，已完成输出仍交给总结者，任务标记为 `partial`。重试失败 Agent 后会恢复并继续未执行轮次；取消或整体超时会终止当前轮，并保留未执行轮次状态。
- **取消是真的取消**。任务级 `context` 贯穿到每个 Agent，点取消后 goroutine 和在途 HTTP 请求一起停。
- **护栏**：并发上限、任务超时、单 Agent Token 上限、问题长度上限。

目录：

```text
cmd/server/          入口与优雅停机
internal/config/     环境变量配置
internal/domain/     核心类型与状态机
internal/store/      SQLite 持久化（手写 SQL）
internal/agent/      Agent 接口、Mock、OpenAI 兼容实现
internal/runner/     并行与多轮调度、取消、重试、汇总
internal/events/     SSE 事件广播
internal/web/        Chi 路由、页面模板、SSE 接口
```

## 接口

```text
POST /tasks                    创建并启动任务（表单 prompt；可选 agent_roles、mode、debate_rounds）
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
模式默认为并行，也可选择多轮辩论并设置 2 或 3 轮。辩论模式使用分析师和挑战者，双方首轮并行，此后每轮基于对方上一轮输出回应；多轮输出按轮持久化并展示。该模式与自定义 Agent 配置互斥。克隆任务会保留模式、轮数和自定义角色配置。

已有数据库启动时会自动补充任务模式、辩论轮数及 Agent 轮次列；旧任务迁移为默认并行模式，继续使用已有 Agent 运行记录。失败或取消的辩论 Agent 可重试；重试成功后会继续后续未执行轮次，再由总结者重新汇总。

## 测试与部署

```bash
go test ./...
docker build -t estuary-console .
docker run -p 8080:8080 -v estuary-data:/data estuary-console
```

## 路线图

- [x] LLM 流式输出（逐字推送到页面）
- [x] 自定义 Agent 角色与数量
- [x] 任务克隆重跑、结果导出 Markdown
- [x] 多轮辩论模式（分析师 ↔ 挑战者互驳后再总结）
- [ ] 部署到公网时的访问密码
