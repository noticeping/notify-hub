# Agent Note: Notify Hub v1 架构与统一 ACP 扩展边界

Status: implemented

## Problem

`notify-hub` 需要作为通用、与业务解耦的双向消息通知与人机协同网关运行在宿主机，同时满足四项硬约束：零公网入站端口、支持单向通知与阻塞式决策回复（Ask）、支持手机端主动发起与续接本机 Codex 会话，且严禁接触任何 Agent 的 OAuth/Auth 凭据或私读内部会话目录，同时为后续统一接入 ACP（如 `agy acp`）保留零重构扩展路径。

## Decision

1. **单 Go 二进制 + Loopback HTTP + 纯 Go SQLite**：
   - `cmd/notify-hub` 单二进制提供 `serve`（守护进程）与 `send` / `ask` / `status`（CLI 客户端）。
   - `internal/config` 在加载入口一次性校验 loopback 监听地址（仅允许 `127.0.0.1`、`localhost`、`::1`）、`api_token`、项目目录白名单与沙箱策略，并支持敏感项环境变量覆盖；`internal/api` 强制校验严格 `Authorization: Bearer <token>` 前缀与常量时间比对。
   - `internal/store` 采用纯 Go `modernc.org/sqlite`（WAL 模式、`busy_timeout=5000`、`SetMaxOpenConns(1)`）维护核心持久化表（`notifications`、`asks`、`sessions`、`runs`、`chat_state`、`message_links`、`inbox_messages`），并在 `Open` 时按 `PRAGMA table_info` 自动补齐增量列（如 `chat_state` 参数覆盖列、`asks` 的 `chat_id/response_kind/choice_index/actor_id`、`inbox_messages` 的 `sender_id/external_msg_id`）及平滑升级 `message_links` 主键为 `(channel, chat_id, external_msg_id)` 实现旧库零破坏升级。`sessions` 与 `asks` 使用内部短 ID（`s_<10hex>` / `a_<10hex>`）以严格满足 Telegram `callback_data` 64 字节上限，外部 UUID 存在 `sessions.external_id`。
2. **多通道抽象（Telegram 长轮询 / 飞书 WebSocket 长连接）与防误触路由**：
   - `internal/channel` 定义极简 `Channel` 接口，通过配置 `channel: "telegram" | "feishu" | "noop"` 单选切换启用（方案 A），核心编排与存储零改动复用。
   - `internal/channel/telegram` 使用纯 `net/http` 实现长轮询 `getUpdates`、启动自动注册 `setMyCommands` 菜单、入口白名单过滤、轻量 Markdown → 安全 HTML 渲染（`parse_mode: "HTML"`，支持围栏代码块、行内代码、加粗，未闭合标记安全转义）、`<=3800` 单发 / `3800–12000` 按行分段 / `>12000` 摘要加 `output.md` 附件发送，以及错误脱敏。
   - `internal/channel/feishu` 基于官方 `oapi-sdk-go/v3` 实现 WebSocket 长连接（零公网端口），订阅 `im.message.receive_v1` 与 `card.action.trigger`；以飞书交互卡片承载 Markdown 与按钮组、以 `PATCH` 原地刷新进度并撤销按钮、2.5 秒内将 `AnswerCallback` 同步回写为原生 Toast（严格满足飞书 3 秒回调超时上限），并做白名单过滤、`bot` 过滤与 `message_id` 去重。
   - `internal/hub` 规定待决 Ask 仅接受对应 Inline/卡片按钮回调（核验 `chat_id` 与卡片 `external_msg_id`，记录 `response_kind="button"`、按钮下标 `choice_index` 与稳定 `actor_id`）或显式 Reply 原 Ask 消息（优先于 `/` 斜杠命令解析，统一记录为 `response_kind="text"`、`choice_index=-1`，并在 SQL 内原子核验截止时间）；启动时对剩余未过期 `pending` Ask 自动重挂超时定时器；Reply `run_result` 消息精准续接对应会话；非 Reply 普通文本一律路由给当前活跃会话或默认项目新开任务，杜绝误把新任务当成审批回复；支持聊天级 `/profile`、`/model`、`/effort`、`/fast` 参数覆盖与任务冲突时 `replace:` 按钮一键中止切换。
3. **Codex 官方原版 CLI 子进程接入（零内部目录扫描）**：
   - `internal/runner/codex` 仅调用本机未修改官方 `codex` 子进程（`exec --json -C <dir> -s <sandbox> ... -` 与 `exec -C <dir> -s <sandbox> ... resume --json [--last | <session_id>] -`），prompt 经 `stdin` 传入，子进程运行在独立进程组（`Setpgid: true`）以支持取消/超时时 `SIGTERM -> 3s -> SIGKILL` 彻底清理进程树。
   - 桌面会话续接采用方案 A：`/resume-last` + `/bind <session_id> [project]` + 网关自建 `sessions` 索引，绝不读取 `~/.codex/` 内部目录或任何凭据文件。
   - 远程任务默认使用 `-s workspace-write`，`Hub` 按 `session_id` 与可写 `workdir` 双维度互斥防踩踏；提供 `/ro <prompt>` 单次只读覆盖与 `/sandbox` 切换默认值，并以 2.5 秒节流刷新进度消息与停止按钮。
4. **面向未来统一 ACP 的 `Runner` 抽象预留**：
   - `internal/runner.Runner` 锁定协议无关的统一事件类型（`EventSessionBound` / `EventProgress` / `EventMessage` / `EventError` / `EventCompleted`）与 `PermissionHandler` 回调签名（当前 Codex 实现忽略该回调传 `nil`）。
   - 未来引入 ACP 支持时，统一新增单一 `internal/runner/acp` 包（stdio JSON-RPC 2.0），通过配置声明各官方原版 Agent 命令与参数（如 `agy acp --stdio`）接入，并将 `session/request_permission` 直接桥接到 `Hub.Ask()`，不改动 SQLite 表结构与 Hub 主编排。

## Alternatives considered

### 1. 扫描 `~/.codex/sessions/` 自动列出桌面全部会话
- **最强理由**：用户在手机上输入 `/sessions` 即可直接翻选桌面端之前开过的所有 Codex 会话，无需记 UUID 或依赖 `--last`。
- **弃用原因**：直接耦合 Codex 私有磁盘存储格式，跨版本升级脆弱且触碰 `~/.codex/` 敏感目录边界。方案 A（`/resume-last` + `/bind` + 网关自建会话索引）完全依赖官方公开 CLI 契约，零私有文件耦合；若未来官方提供稳定会话列表子命令或统一走 ACP `session/list`，可无痛叠加。

### 2. 首版直接为 Codex 和 `agy` 各自实现原生流式协议，或首版就实现完整 ACP 客户端
- **最强理由**：首版就能覆盖 `agy` 与 `codex` 双 Agent，且 ACP 原生支持工具执行前实时审批。
- **弃用原因**：首版收敛为先打通 Codex + Telegram 完整人机闭环，降低首版协议状态机复杂度；提前把 `Runner` 的事件流与 `PermissionHandler` 契约对齐 ACP 语义，即可在二期通过单一 `internal/runner/acp` 一次性覆盖所有 ACP 兼容 Agent，避免为不同 Agent 维护多套私有解析器。

### 3. Telegram 采用 Webhook + 第三方 Bot 框架 + MarkdownV2
- **最强理由**：Webhook 实时性略优于长轮询，第三方框架封装了现成类型定义，MarkdownV2 原生排版丰富。
- **弃用原因**：Webhook 强依赖公网可达 HTTPS 入口，违背零公网端口安全边界；Telegram Bot API 本身接口极薄，纯 `net/http` 可完全掌控长轮询超时、限流退避与本地 `httptest.NewServer` 隔离测试；MarkdownV2 对 `_`、`*`、`.`、`-` 等代码字符转义极易触发 `400 Bad Request`，HTML 模式仅需转义 `<`、`>`、`&`，工程稳定性远高于 MarkdownV2。

## Consequences

- **收益**：
  - 全链路无公网入站暴露、零凭据文件接触、纯 Go 零 CGO 单二进制部署，且所有核心路径通过真实 SQLite、真实 loopback HTTP 与真实子进程 `-race` 测试及独立临时环境二进制端到端实测。
  - `Runner` 抽象已将事件流与权限审批回调解耦，未来接入统一 ACP 仅需新增 `internal/runner/acp` 并接通配置，核心存储与 Telegram 交互零重构。
- **代价与后续注意**：
  - `codex` CLI 未来版本若变更 `--json` 事件字段或 `exec [OPTIONS] resume` 父子参数位置，需同步更新 `internal/runner/codex` 参数拼装与事件解析。
  - 首版桌面历史会话不自动枚举，需要通过 `/resume-last` 或 `/bind <session_id>` 接入；Telegram 进度更新依赖 2.5 秒节流以规避 429 限流。
