# Notify Hub 架构说明

`notify-hub` 是单 Go 二进制的通用双向消息通知与人机协同网关，包含守护进程（`serve`）与轻量化 CLI 客户端（`send` / `ask` / `status`）。

## 模块边界

| 目录 | 职责 |
| :--- | :--- |
| `cmd/notify-hub` | CLI 入口（`serve` / `send` / `ask` / `status`）、信号优雅退出、守护进程组装 |
| `internal/config` | JSON 配置加载、环境变量覆盖与系统入口一次性边界校验 |
| `internal/store` | 纯 Go SQLite（`modernc.org/sqlite`，WAL 模式，单写连接）及 7 张表持久化 |
| `internal/channel` | 通道抽象接口 `Channel` 与本地回退 `NoopChannel` |
| `internal/channel/telegram` | 纯 `net/http` Telegram Bot 长轮询、白名单过滤、轻量 Markdown → HTML、分段与附件上传 |
| `internal/channel/feishu` | 基于官方 `oapi-sdk-go/v3` 的飞书 WebSocket 长连接、交互卡片、3 秒内原生 Toast 回调、原地更新与文件上传 |
| `internal/runner` | 统一、协议无关的 Agent Runner 抽象与事件/权限审批契约（预留统一 ACP 扩展点） |
| `internal/runner/codex` | 本机官方原版 `codex` CLI 子进程封装（`exec --json` / `exec ... resume --json`、进程组控制） |
| `internal/hub` | 核心编排：通知下发、Ask 挂起与原子唤醒/短等、指令路由、外部 Agent 收件箱、会话与写并发互斥、流式进度节流 |
| `internal/api` | Loopback HTTP JSON API（`net/http` `ServeMux` + 严格 `Bearer` Token 鉴权） |
| `internal/mcp` | 可选 Remote MCP（Streamable HTTP JSON-RPC 2.0）服务端，独立 `Bearer` Token 鉴权，向云端 Agent 暴露通知/Ask/收件箱 7 个工具 |
| `internal/mailer` | 可选 HTTPS 邮件唤醒客户端（支持 `resend` `POST /emails` 与 `cloudflare_temp_email` `POST /api/send_mail`），绕过 VPS 出站 SMTP 封禁并实时触发云端 Agent |

## SQLite 数据模型（7 张表）

1. **`notifications`**：单向通知记录与投递状态（`pending` / `sent` / `failed`）。
2. **`asks`**：阻塞式决策记录（短 ID `a_<10hex>`），通过 `WHERE id=? AND status='pending'` 原子流转到唯一终态（`answered` / `timeout` / `canceled` / `failed`）。用户应答与截止时间在同一条 SQL 中判定，正超时时间要求 `answered_at < created_at + timeout_sec`。启动时清理已过期决策，并按剩余时间恢复其余有期限的计时器。
3. **`sessions`**：Agent 会话索引（短 ID `s_<10hex>`，`agent`、`external_id`、`project`、`workdir`、`title`、`last_active_at`）。
4. **`runs`**：单次任务执行记录（`running` / `succeeded` / `failed` / `canceled`）；启动时通过 `RecoverInterrupted` 清理上次异常中断遗留。
5. **`chat_state`**：按 `chat_id` 持久化当前默认项目、活跃会话、默认沙箱模式及聊天级参数覆盖（`profile`、`model`、`effort`、`fast_mode`），启动自动兼容旧库加列，重启不丢上下文。
6. **`message_links`**：`(channel, chat_id, external_msg_id) -> (kind, target_id)` 映射，用于飞书/Telegram Reply 精准路由到 `ask`、`run_result` 对应会话，或 `inbox` 对应外部 Agent 收件箱。先匹配当前聊天，未命中时回退到空 `chat_id` 的历史链接。
7. **`inbox_messages`**：外部 Agent 收件箱消息队列（短 ID `m_<10hex>`，`agent`、`channel`、`chat_id`、`sender`、`sender_id`、`external_msg_id`、`text`、`reply_to_msg_id`、`status`：`pending|acked`、`created_at`、`acked_at`），承载「手机端 → 云端 Agent」的指令与引用回复。非空入站消息 ID 按通道和聊天去重，重推保留原消息及确认状态，不重复唤醒。

## Loopback HTTP API

仅允许绑定 `127.0.0.1` / `localhost` / `::1`；除 `GET /api/v1/health` 外，全部接口强制校验 `Authorization: Bearer <api_token>`。

| 方法与路径 | 说明 |
| :--- | :--- |
| `GET /api/v1/health` | 健康检查，返回 `{"ok":true}` |
| `POST /api/v1/notifications` | 发送通知（`title`/`body`、`level`：`info` / `warn` / `error` / `success`、`source`、`session_id`）。设置 `reply_to_inbox=true` 时，引用回复投递到 `inbox_agent`，省略时依次使用 `source`、默认 Agent |
| `GET /api/v1/notifications?limit=20` | 查询最近通知（上限 100） |
| `POST /api/v1/asks` | 创建阻塞式决策（`wait` 默认 `true` 同步等待，`false` 立即返回 `pending`） |
| `GET /api/v1/asks/{id}` | 可选 `wait_sec` 为 0–25 的整数，默认立即查询。等待期满返回当前状态，不结束决策 |
| `POST /api/v1/asks/{id}/cancel` | 主动取消待决决策 |
| `GET /api/v1/inbox` | 返回消息数组。省略 `agent` 时使用默认 Agent。`include_acked` 接受 `true`、`false`、`1`、`0`，默认仅返回待处理消息。`limit` 为 1–100，默认 20 |
| `POST /api/v1/inbox/ack` | 请求体包含非空 `ids` 数组和可选 `agent`，省略时使用默认 Agent。返回本次新确认的数量，如 `{"acked":1}` |
| `GET /api/v1/status` | 返回默认项目、项目白名单、通道名、待决 Ask 数、运行中任务数与最近会话 |

## Telegram 交互协议

- **安全与格式**：长轮询 `getUpdates`（零公网端口），启动时自动调用 `setMyCommands` 注册 `/` 菜单；入口按 `allowed_chat_ids` 与 `allowed_user_ids` 白名单过滤；消息走轻量 Markdown → 安全 HTML 渲染（`parse_mode: "HTML"`，支持围栏代码块、行内代码、加粗，未闭合标记安全转义），`<= 3800` 字符单条发送，`3800–12000` 字符按换行分段发送，`> 12000` 字符发送头部摘要并上传 `output.md` 附件；通知自动带级别图标（✅/⚠️/❌/ℹ️）与 `[source]` 来源标签；错误文本与日志脱敏，绝不回显 `bot_token`。
- **回调前缀**（均严格控制在 64 字节上限内）：`ask:<ask_id>:<idx>`、`proj:<project>`、`sess:<session_short_id>`、`stop:<run_id>`、`replace:<pending_id>`（同项目/同会话任务冲突时一键中止当前并切换执行新指令）。
- **指令集**：`/help`、`/projects`、`/sandbox [workspace-write|read-only]`、`/sessions`、`/use <id>`、`/bind <session_id> [project]`、`/new [project] <prompt>`、`/ro <prompt>`、`/resume_last <prompt>`（兼容 `/resume-last`）、`/profile [name|none|default]`、`/model [name|default]`、`/effort [low|medium|high|xhigh|default]`、`/fast [on|off|default]`、`/muse <内容>`、`/inbox [clear|@agent <内容>|<内容>]`、`/status`、`/stop`。
- **Ask 回复来源** 记录聊天 `chat_id` 和通道用户标识 `actor_id`。按钮回调核对可用的聊天和卡片消息 ID，写入 `response_kind="button"` 和从 0 开始的 `choice_index`。引用 Ask 优先于斜杠命令，路径和手打「批准」都记为 `text`。系统终态记为 `system`，未应答或来源未知时为空字符串。只有按钮有选项下标，其余均为 `-1`。
- **防误触文本路由**：仅当用户点击 Ask 按钮或显式 **Reply** 该 Ask 消息时触发决策回复；Reply `run_result` 消息自动续接对应会话；Reply 开启了 `allow_reply` 的外部 Agent 通知卡片（`kind=inbox`）自动投入对应 Agent 收件箱；其余普通文本一律发给当前活跃会话（若无则在默认项目新开），绝不误触发待决 Ask。

## 飞书长连接通道（方案 A）

- 通过 `channel: "feishu"` 切换启用（默认留空时自动探测 `telegram` → `feishu` → `noop`），实现同一个 `channel.Channel` 接口，完全复用 Hub 指令、Ask 阻塞决策、会话与 SQLite 存储。
- **零公网端口**：使用飞书官方 Go SDK（`oapi-sdk-go/v3`）WebSocket 长连接订阅 `im.message.receive_v1`（私聊消息与 `parent_id` 引用回复）、`card.action.trigger`（新版卡片交互回调）和 `application.bot.menu_v6`（机器人底部自定义菜单事件，自动映射 `event_key` 为 `/` 指令）。
- **交互卡片与回调约束**：基于飞书卡片 JSON 2.0（`schema: "2.0"`、`width_mode: "fill"`、`update_multi: true`）单条或按代码块/表格感知边界分段发送宽屏卡片（原生渲染 GFM 表格、多级标题、引用块、语法高亮代码块与 `column_set` 流式 `callback` 按钮），超长（`> 12000` 字符）发送摘要卡片并上传 `output.md` 文件；通过 `PATCH /im/v1/messages/:message_id` 原地刷新进度与撤销按钮；按钮回调 2.5 秒内同步回收 `AnswerCallback` 文本作为原生 Toast 返回，严格满足飞书 3 秒回调超时上限。
- **白名单与防重**：入口校验 `allowed_chat_ids` 与 `allowed_open_ids`、过滤 `sender_type == "bot"`，并按最近 256 条 `message_id` 去重防重推；错误信息对 `app_secret` 脱敏。

## Remote MCP（Streamable HTTP）外部 Agent 双向桥接

- **隔离挂载与安全边界**：`notify-hub` 进程继续强制仅监听本机回环地址（`127.0.0.1` / `localhost` / `::1`）；当 `mcp.enabled: true` 时在根多路复用器额外挂载 `POST/DELETE /mcp`（由 `internal/mcp` 提供），使用独立 `mcp.token` 鉴权（与本地 `api_token` 严格隔离，互不可用）。公网接入由外部 HTTPS 反代**仅暴露 `/mcp`**，绝不反代 `/api/v1/*`。
- **Streamable HTTP 协议**：零新增第三方依赖实现 JSON-RPC 2.0：`POST /mcp` 支持 `initialize`（协商版本并返回 `Mcp-Session-Id`）、`notifications/initialized`（返回 `202 Accepted`）、`ping`、`tools/list`、`tools/call`；`GET /mcp` 显式返回 `405 Method Not Allowed` 与 `Allow: POST, DELETE`；`DELETE /mcp` 返回 `204 No Content`。
- **7 个工具与防超时设计**：
  - `notify_send`：发送通知卡片到当前通道，默认 `allow_reply: true`（在 `message_links` 建立 `inbox` 引用回复路由，回复目标 `reply_agent` 默认固定为 `default_agent` 而与卡片显示标签 `source` 解耦）。
  - `ask_create` / `ask_get` / `ask_cancel`：`ask_create` 强制异步（`wait=false`）立刻返回 `ask_id` 规避云端工具调用超时；`ask_get` 支持 `wait_sec`（0–25 秒上限）短长轮询，通过 `Hub.WaitAsk` 在用户点击飞书/Telegram 按钮时即时唤醒。
  - `inbox_pull` / `inbox_ack`：按先进先出顺序拉取并确认用户在飞书/Telegram 通过 `/muse`、`/inbox` 或引用回复投入的指令。
  - `hub_status`：仅返回通道名、默认 Agent、待决 Ask 数与收件箱待拉取数，不暴露本机项目绝对路径或 Codex 会话目录。
- **可选邮件实时唤醒（`mcp.wake_email`）**：当启用 `mcp.wake_email` 时，用户在飞书/Telegram 通过 `/muse` 或引用回复默认 Agent 通知卡片入箱后，网关在持久化 `inbox_messages` 的同时通过 `internal/mailer`（支持 `provider: "resend"` 与 `provider: "cloudflare_temp_email"` 两种 HTTPS 通道，均走 443 端口规避 VPS 出站 SMTP 465/587 封禁）向 Agent 的已验证接收邮箱（如 `<handle>@muse.ai`）发送唤醒邮件（引用回复卡片时自动附带原卡片标题），实现事件驱动秒级唤醒；若发信临时失败，消息仍安全保留在 SQLite 收件箱中供定时拉取兜底。

## Codex 集成与未来统一 ACP 扩展契约

- **当前 Codex Runner（`internal/runner/codex`）**：
  - 仅调用本机未修改官方 `codex` 子进程：`exec --json -C <dir> -s <sandbox> ... -`（新会话）与 `exec -C <dir> -s <sandbox> ... resume --json [--last | <session_id>] -`（续接）。
  - prompt 一律经 `stdin` 传入，子进程使用独立进程组（`Setpgid: true`），取消或超时先向进程组发 `SIGTERM`，3 秒宽限后发 `SIGKILL`；解析 JSONL 事件流（`thread.started` / `item.*` / `turn.completed` / `turn.failed`）并以 2.5 秒节流刷新进度卡片，静默等待模型期间每 15 秒心跳刷新已耗时（任务结束前先退出心跳避免覆盖终态）。
  - 绝不读取 `~/.codex/` 内部目录或任何 OAuth/Auth 凭据文件；桌面会话通过 `/resume-last` 与 `/bind <session_id> [project]` 续接。
- **未来统一 ACP 接入层（预留）**：
  - `internal/runner.Runner` 已固定协议无关的统一事件类型（`EventSessionBound` / `EventProgress` / `EventMessage` / `EventError` / `EventCompleted`）与 `PermissionHandler` 回调签名。
  - 后续引入 ACP 支持（如 `agy acp --stdio` 或其他 ACP 兼容 Agent）时，统一新增单一 `internal/runner/acp` 包实现 `runner.Runner`，通过配置声明官方原版 CLI 命令与参数接入，并将 ACP 的 `session/request_permission` 直接桥接到 Hub 的 `Ask()` 阻塞决策卡片，无需修改存储表结构与 Hub 主编排。
