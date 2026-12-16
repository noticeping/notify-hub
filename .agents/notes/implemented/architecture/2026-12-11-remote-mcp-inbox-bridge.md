# Agent Note: Remote MCP Streamable HTTP 与外部云端 Agent 双向收件箱桥接

Status: implemented

## Problem

在无蓝牙的 VPS 环境中，运行在云端虚拟机中的外部个人 Agent（如 Meta `muse.ai`）无法直接访问宿主机 `127.0.0.1` 的本地 CLI 或 `/api/v1/*` 接口，也不提供原生公网入站 Webhook 用于从飞书/Telegram 秒级唤醒云端 Agent；同时，`notify-hub` 既要守住本机仅监听 loopback、不暴露本地项目目录与管理接口的安全边界，又要避免云端 MCP 工具调用短超时导致阻塞式 `Ask` 失败，并在向多外部 AI 客户端开放时防止共享明文令牌越权、跨客户端读写 Ask/收件箱、来源伪造与内部通道标识泄露。

## Decision

在保持 [Notify Hub v1 架构](./2026-12-04-notify-hub-v1-architecture.md) 仅监听 loopback 进程边界的前提下，提供可选的 `internal/mcp` 包与 SQLite `inbox_messages` 表，实现基于域名反代隔离暴露的 Remote MCP（Streamable HTTP）双向桥接：

1. **隔离挂载、多客户端 SHA-256 与 HTTP/JSON 边界**：
   - `config.MCPConfig` 维护 `enabled`、`default_agent`（默认 `"muse"`，供 `/muse`、`/inbox` 与 `wake_email` 判定）、`allowed_hosts`（裸主机名或 IP，回环默认放行）、`allowed_origins`（默认空，拒绝所有带 `Origin` 的跨源请求）与 `clients[]`（`id`、`token_sha256`、`source`、`allow_source_sublabel`、`agent`、`allow_reply`、`allowed_tools`、`rate_limit_per_min`、`rate_limit_burst`、`max_pending_asks`）。旧单令牌 `mcp.token` 与 `NOTIFY_HUB_MCP_TOKEN` 已移除并在 `config.Load` 启动 fail-fast；`LoadClientConfig` 仅解码 `listen` 与 `api_token`，隔离无关 MCP 配置错误；提供只读 CLI `notify-hub hash-token`（上限 4096 字节，超限报错，至多剥离单个 `\r\n` 或 `\n`）。
   - `id`、`source`、`agent` 统一限制为 `^[a-z0-9][a-z0-9_-]{0,31}$` 且禁止保留名（含 `task-gate`、`notify-hub`、`antigravity`、`bp-center` 等）与 `agy_` 前缀；`token_sha256` 跨客户端唯一且禁止复用 `api_token` 摘要。
   - `cmd/notify-hub` 在 `mcp.enabled` 为 `true` 时将 `/mcp` 独立挂载在根 `ServeMux`，统一输出 `Cache-Control: no-store` 与 `X-Content-Type-Options: nosniff`，依次校验 `Host`、`Origin`、单 `Authorization: Bearer` 头（SHA-256 后遍历全部客户端常数时间比对）、HTTP 方法（`POST`/`DELETE`，其余 `405`）、`MCP-Protocol-Version`（显式携带且不支持返回 `400`）与 `Content-Type: application/json`（`415`）。生产部署由外部 Nginx/Caddy 终结 TLS 并仅反代 `/mcp`，不暴露 `/api/v1/*`。
   - 请求体上限 `128 KiB`，校验 UTF-8、单 JSON 值（尾随 `io.EOF`）、嵌套深度 `<= 16` 与全层级无重复键（反转义后）；`rpcRequest`、`tools/call` 参数与各工具 `arguments` 采用精确大小写白名单并拒绝显式 `null`，请求 `id` 仅限字符串或整数；省略 `id` 的 notification 直接返回 `202 Accepted` 且不执行任何工具。
   - `hub_status` 仅返回 `channel`、`client_id`、`source`、`agent`（可选）及当前客户端自己的 `pending_asks` / `pending_inbox`，移除全局 `default_agent` 与 `total_pending_inbox`，严禁向公网 MCP 客户端返回本机 `projects` 绝对路径或 Codex 会话工作目录。
2. **零新增依赖实现 Streamable HTTP JSON-RPC 2.0 与工具白名单**：
   - `POST /mcp` 支持 `initialize`（`serverInfo.version: "1.4.0"`，不输出 `io.taskgate/profile`，始终签发全新 `mcp_<32hex>` 并忽略/不回显客户端传入的 `Mcp-Session-Id`）、通知类请求（返回 `202 Accepted`）、`ping`、`tools/list`（按 `allowed_tools` 过滤，每工具显式输出 `readOnlyHint`/`destructiveHint`/`idempotentHint`/`openWorldHint` 四布尔注解，其中 `ask_cancel` 设 `destructiveHint: true`）、`tools/call`（未授权与不存在统一返回 `-32602` `"unknown tool"`）；后续无状态响应不回显 `Mcp-Session-Id`；`GET /mcp` 返回 `405 Method Not Allowed` 与 `Allow: POST, DELETE`；`DELETE /mcp` 返回 `204 No Content`。
   - 写/外发类工具（`notify_send`、`ask_create`、`ask_cancel`、`inbox_ack`）受每客户端内存令牌桶限制（耗尽返回 `429` + `Retry-After`）；响应经显式白名单 DTO 剔除 `chat_id`、`sender`、`sender_id`、`actor_id`、`replied_by`、`external_msg_id`、`reply_to_msg_id`、`session_id`、`error` 及非 `answered` 状态的 `reply_text`；日志仅记录 `client`/`tool`/错误分类 `kind`。
3. **防云端工具超时的异步 Ask、归属隔离与单卡视觉溯源**：
   - `asks` 表增量新增 `owner_client_id TEXT NOT NULL DEFAULT ''` 及索引 `idx_asks_owner_status`（位于加列循环之后，旧二进制显式 17 列查询仍可兼容）；`ask_create` 固定以 `Wait: false` 异步创建并按 `INSERT ... SELECT ... WHERE (SELECT COUNT(*) ...) < ?` 单语句原子执行 `max_pending_asks`。
   - 历史记录与 `/api/v1/*` 创建的 Ask 归属为空串，任何非空 `id` 的 MCP 客户端调 `ask_get` / `ask_cancel` 越权均统一返回 `"ask not found"`；`ask_cancel` 仅返回 `id`/`status`/`answered_at`，防止仅持取消权限的客户端读取已答复内容。
   - MCP Ask 首次发卡与终态编辑统一前置 `❓ [mcp:<source>]\n`（`/api/v1/*` 保持字节级不变）；为避免双通道 `3800` rune 分段后按钮落在无来源头的末段卡片，MCP `ask_create` 含头限 `3200` runes（终态编辑展示回复超 `3800` runes 时仅截断展示并保留 DB 原文），`notify_send` 标题限 `200` / 正文限 `3500` / 含头限 `3800` runes；同时修复飞书 `splitText` 围栏超长单行非终止循环，确保每段 `<= maxRunes` 且保留连续空行。
   - `Hub.WaitAsk(ctx, askID, wait)` 通过多等待者列表 `askWaiters` 配合注册后二次查库消除丢唤醒竞态；`ask_get` 先校验归属与 `pending` 状态再非阻塞占用每客户端 `waitSem`（容量 4），`wait_sec` 上限裁剪为 25 秒。
4. **飞书/Telegram → 外部 Agent 的收件箱队列、来源锁定与可选 HTTPS 实时邮件唤醒**：
   - `internal/store` 第 7 张表 `inbox_messages`（短 ID `m_<10hex>`，按 `agent` 隔离，`pending` 队列 FIFO 排序，非空 `(channel, chat_id, external_msg_id)` 自动幂等去重防通道重推与重复发信），MCP `inbox_pull` / `inbox_ack` 将 `agent` 锁定为客户端绑定值（`inbox_ack` 单次 `1..50` 条），本机回环 `GET /api/v1/inbox` / `POST /api/v1/inbox/ack` 保持可信管理边界供 `task-gate` 或本地桥接使用。
   - `notify_send` 的 `source` 锁定为客户端绑定值（仅开启 `allow_source_sublabel` 时允许非保留子标签并归一为 `<source>/<label>`，兼容 `muse` 既有定时任务标签）；`allow_reply` 默认遵循客户端策略且 `reply_agent` 锁定为客户端绑定 `agent`；`PutMessageLink` 失败时 `Hub.Notify` 返回 `ErrReplyLinkFailed`（MCP 返回 `"notify sent without reply routing"`，本地 `/api/v1/notifications` 保持 `201` 避免调用方重复投递）。
   - `config.WakeEmailConfig` + `internal/mailer` 提供可选的 HTTPS 实时唤醒（支持 `provider: "resend"` `POST /emails` 与 `provider: "cloudflare_temp_email"` `POST /api/send_mail`，均走 443 端口，支持环境变量覆盖与错误脱敏）：当默认 Agent 收到 `/muse` 或引用回复入箱时发送唤醒邮件，**仅**当入箱来自匹配的 `kind=inbox` 消息链接时前置 `回复「<原卡片标题>」：`，`/muse` 与 `/inbox` 显式命令保持用户纯文本原话以防跨来源附带他人卡片标题；严禁在邮件正文中嵌入工具调用模板或系统提示词以免触发 Muse Sentinel 间接提示词注入护栏；若发信失败则保留 SQLite 收件箱记录作为兜底。

## Alternatives considered

### 1. 本机部署官方 `musegadget` Linux SDK 实现秒级实时双向
- **最强理由**：`facebookincubator/muse-gadget-sdk` 通过 Noise XX WebSocket 与 Muse 云端 VM 建立长连接，可通过 `musegadget send-user-msg` 秒级实时向 Muse 推消息，且无需公网域名。
- **弃用原因**：`musegadget` Linux 首次配对强依赖宿主机具备蓝牙（BLE）靠近手机 Muse App 完成握手，无法在无蓝牙 VPS 上直接部署；同时其 `system.run` 工具暴露宿主机命令执行权限面较大。当前采用纯域名 Remote MCP + 收件箱覆盖无蓝牙 VPS 场景，未来若在带蓝牙设备上需要秒级唤醒，仍可独立叠加而不冲突。

### 2. 直接通过 OpenAPI JSON 将现有 `/api/v1/*` 暴露到公网
- **最强理由**：复用现有 HTTP 路由，无需实现 JSON-RPC 2.0 与 MCP 工具清单。
- **弃用原因**：`/api/v1/status` 会暴露本机 `projects` 与历史会话信息，且本地 CLI 与公网云端共用同一 `api_token` 违背最小权限隔离；同时 Remote MCP（Streamable HTTP）是 `muse.ai` 等主流云端 Agent 的一等连接器协议，一套 `/mcp` 端点可被任意支持 Remote MCP 的外部 Agent 复用。

### 3. 在 `notify-hub` 内置完整 OAuth 2.1 动态客户端注册（DCR）
- **最强理由**：支持部分仅接受 OAuth 授权码流程的第三方 MCP 客户端开箱直连。
- **弃用原因**：`muse.ai` Custom Connector 原生支持通过安全凭据框输入静态 `Bearer Token`；个人自托管场景内置 OAuth 授权页、令牌签发与刷新状态机复杂度过高且引入额外持久化面，违背本仓反过度设计原则。需要 OAuth 2.1 时可直接作为标准上游 MCP 接入 `task-gate`。

### 4. 使用标准库 `net/smtp`（465/587）或 Outlook Basic Auth 发送唤醒邮件
- **最强理由**：标准 SMTP 协议不绑定单一邮件服务商。
- **弃用原因**：实测目标 VPS 屏蔽了出站 SMTP 465 与 587 端口（连接超时），且微软已全面停用个人 Outlook 的 SMTP Basic Auth（含应用密码）。改走 Resend 官方 HTTPS API（443 端口，纯标准库 `net/http`）完全绕开出站端口封禁与 OAuth 刷新复杂度，配合自有域名 SPF/DKIM 与收信路由实现零冲突高送达。

### 5. 为 MCP 长消息增加跨通道分段续接来源头协议而非收紧单卡预算
- **最强理由**：允许 MCP 客户端单次发送 `> 3800` runes 的长文本，并由飞书/Telegram 通道在每个分段卡片自动重复来源头。
- **弃用原因**：需要修改通用 `channel.OutboundMessage` 与双通道分段/编辑路径，且线上历史 MCP 通知最大正文仅 184 字符；采用单卡预算（Ask 含头 `<= 3200`、通知含头 `<= 3800`）可在零通道接口扩张下确保按钮、引用回复链接与可信来源头始终同卡，并避免触发 `output.md` 附件分支。

### 6. 回滚旧二进制时保留旧 `mcp.token` 直接开启 `/mcp`
- **最强理由**：一键恢复旧二进制后连同云端 MCP 连接器一起在线。
- **弃用原因**：新版本运行期间一旦接入多个客户端并产生各自 Ask/收件箱数据，回退到无归属隔离的旧 `/mcp` 会把这些数据重新暴露给单一共享令牌持有者。默认回滚策略改为恢复旧配置时强制 `mcp.enabled: false` 并保留当前数据库，优先恢复 `/api/v1/*` 与 CLI。

## Consequences

- **收益**：
   - 无蓝牙 VPS 仅靠域名 HTTPS 反代 `/mcp` 即可安全打通 `muse.ai`、其他直连外部 AI 或 `task-gate` 上游 MCP 与飞书/Telegram 的通知、交互审批与指令收件箱闭环。
   - 全链路零新增 Go 第三方依赖、零改动本机 loopback 安全校验，支持按客户端独立撤销、工具白名单、Ask/Inbox 强归属隔离与白名单 DTO 脱敏；同步消除了飞书围栏分段死循环与 `scripts/ci-check.sh` 隐私扫描缺少 `-e` 的假绿。
- **代价与后续注意**：
   - 从旧版升级需迁移 `mcp.token` 为 `mcp.clients[].token_sha256` 并配置 `mcp.allowed_hosts`；`hub_status` 移除 `default_agent`/`total_pending_inbox`、`ask_cancel` 收窄返回、DTO 剔除内部 ID 与不再回显 `Mcp-Session-Id` 属于显式协议收紧。
   - 切勿将历史客户端 `id` 或 `agent` 直接复用给其他主体，否则会继承历史 `asks` 与 `inbox_messages` 访问权。
   - 未启用 `mcp.wake_email` 时，受限于 `muse.ai` 无原生公网入站 Webhook，空闲状态下从飞书发送 `/muse` 或引用回复依赖 Muse 侧定时任务轮询 `inbox_pull`；启用 `mcp.wake_email` 后可由已验证发件邮箱经 Resend HTTPS API 实时唤醒 `<handle>@muse.ai`。
   - `/mcp` 依赖前置反代负责 TLS 终结与路径白名单（仅转发 `/mcp`），部署时需确保不将 `/` 或 `/api/v1/*` 暴露至公网。
