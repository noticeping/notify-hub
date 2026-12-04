# Agent Note: Notify Hub v1 架构与统一 ACP 扩展边界

Status: proposed

## Problem

`notify-hub` 需要作为通用、与业务解耦的双向消息通知与人机协同网关运行在宿主机，同时满足四项硬约束：零公网入站端口、支持单向通知与阻塞式决策回复（Ask）、支持手机端主动发起与续接本机 Codex 会话，且严禁接触任何 Agent 的 OAuth/Auth 凭据或私读内部会话目录，同时为后续统一接入 ACP（如 `agy acp`）保留零重构扩展路径。

## Proposal

1. **单 Go 二进制 + Loopback HTTP + 纯 Go SQLite**：
   - `notify-hub` 同时提供 `serve`（守护进程）与 `send` / `ask` / `status`（CLI 客户端）。
   - 本地 API 仅绑定 `127.0.0.1`（或 `localhost`/`::1`）并校验 `Authorization: Bearer <token>`；状态落盘采用纯 Go `modernc.org/sqlite`（WAL 模式），包含 6 张正交表：`notifications`、`asks`、`sessions`、`runs`、`chat_state`、`message_links`。
   - `sessions` 与 `asks` 使用内部短 ID（`s_<10hex>` / `a_<10hex>`），避免 Telegram `callback_data` 64 字节上限溢出，外部 UUID 存在 `sessions.external_id`。
2. **Telegram 通道接口与防误触路由**：
   - `internal/channel` 定义极简 `Channel` 接口，首版由纯 `net/http` 的 `internal/channel/telegram` 实现长轮询（`getUpdates`）、入口白名单校验、HTML 转义（避免 MarkdownV2 字符转义炸裂）及超长消息自动分段/转 `.md` 附件。
   - 待决 Ask 仅接受对应按钮点击或对该 Ask 消息的显式 Reply；非 Reply 的普通文本一律路由给当前活跃 Codex 会话，杜绝误把新任务当成审批回复。
3. **Codex 官方原版 CLI 子进程接入（零内部目录扫描）**：
   - `internal/runner/codex` 仅调用本机未修改 `codex exec --json` 与 `codex exec ... resume --json`（支持 `--last`），prompt 经 `stdin`（`-`）传入，子进程使用独立进程组（`Setpgid: true`）便于超时或 `/stop` 时彻底终止。
   - 桌面会话续接采用方案 A：`/resume-last` + `/bind <session_id> [project]` + 网关自建会话表，绝不读取 `~/.codex/` 内部目录或任何凭据文件。
   - 远程任务默认使用 `-s workspace-write`，并按 `session_id` 与可写 `workdir` 双维度加锁防止并发踩踏；同时提供 `/ro <prompt>` 单次只读覆盖与 `/sandbox` 切换默认值。
4. **面向未来统一 ACP 的 `Runner` 抽象预留**：
   - `internal/runner.Runner` 从首版即统一定义 `Event`（`session_bound` / `progress` / `message` / `error` / `completed`）与 `PermissionHandler` 回调签名（首版 Codex 传 `nil`）。
   - 未来引入 ACP 支持时，统一新增单一 `internal/runner/acp` 包（stdio JSON-RPC 2.0），通过配置声明各官方 Agent 命令与参数（如 `agy acp --stdio`）接入，其 `session/request_permission` 直接复用 Hub 现有的 Ask 阻塞决策卡片，不改动数据库表结构与 Hub 主编排。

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

## Acceptance criteria

1. `go test -race ./...` 与 `go vet ./...` 全部通过，覆盖配置边界、真实 SQLite 存储、本地 Mock Telegram API 长轮询/转义/分段、Codex 仿真子进程 JSONL 解析与进程组中止、以及全链路通知/Ask/续接流程。
2. 独立临时目录实测编译出的 `notify-hub` 二进制（`serve` / `status` / `send` / `ask`），确认退出码与交互行为符合契约并清理所有临时进程与目录。
3. 补齐精简常青文档（`docs/architecture.md`、`docs/operations.md`、`docs/README.md`），本笔记流转为 `implemented/` 并跑通 `npm run verify-notes`。

## Risks

- `codex` CLI 后续版本若调整 `--json` 事件字段名或 `exec [OPTIONS] resume` 参数位，需要同步调整 `internal/runner/codex`；为此单测直接覆盖真实参数组装与事件解析，且将父子参数位在集成时以真实本机 `codex` 帮助校验。
- Telegram 单条消息高频 `editMessageText` 可能触发 429 限流；通过 2.5 秒节流刷新与状态去重控制请求频率，避免限流。
