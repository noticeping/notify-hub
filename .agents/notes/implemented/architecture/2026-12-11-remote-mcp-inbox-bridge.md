# Agent Note: Remote MCP Streamable HTTP 与外部云端 Agent 双向收件箱桥接

Status: implemented

## Problem

在无蓝牙的 VPS 环境中，运行在云端虚拟机中的外部个人 Agent（如 Meta `muse.ai`）无法直接访问宿主机 `127.0.0.1` 的本地 CLI 或 `/api/v1/*` 接口，也不提供原生公网入站 Webhook 用于从飞书/Telegram 秒级唤醒云端 Agent；同时，`notify-hub` 既要守住本机仅监听 loopback、不暴露本地项目目录与管理接口的安全边界，又要避免云端 MCP 工具调用短超时导致阻塞式 `Ask` 失败。

## Decision

在保持 [Notify Hub v1 架构](./2026-12-04-notify-hub-v1-architecture.md) 仅监听 loopback 进程边界的前提下，新增可选的 `internal/mcp` 包与 SQLite `inbox_messages` 表，实现基于域名反代隔离暴露的 Remote MCP（Streamable HTTP）双向桥接：

1. **隔离挂载与独立 Token**：
   - `config.MCPConfig` 新增 `enabled`、`token`（支持 `NOTIFY_HUB_MCP_TOKEN` 环境变量覆盖）与 `default_agent`（默认 `"muse"`）。
   - `cmd/notify-hub` 在 `mcp.enabled` 为 `true` 时将 `/mcp` 独立挂载在根 `ServeMux`，强制校验 `Authorization: Bearer <mcp.token>`（缺失或错误返回 `401` + `WWW-Authenticate: Bearer`），与本机 `/api/v1/*` 的 `api_token` 完全隔离。生产部署由外部 Nginx/Caddy 终结 TLS 并仅反代 `/mcp`，不暴露 `/api/v1/*`。
   - `hub_status` 仅返回 `channel`、`default_agent`、`pending_asks` 与收件箱待拉取计数，严禁向公网 MCP 客户端返回本机 `projects` 绝对路径或 Codex 会话工作目录。
2. **零新增依赖实现 Streamable HTTP JSON-RPC 2.0**：
   - `POST /mcp` 支持 `initialize`（返回协商版本与 `Mcp-Session-Id`）、通知类请求（如 `notifications/initialized` 返回 `202 Accepted`）、`ping`、`tools/list`、`tools/call`；`GET /mcp` 显式返回 `405 Method Not Allowed` + `Allow: POST, DELETE` 以兼容严格客户端探测；`DELETE /mcp` 返回 `204 No Content`。
3. **防云端工具超时的异步 Ask + 短等唤醒**：
   - `ask_create` 固定以 `Wait: false` 异步创建飞书/Telegram 决策卡片并立即返回 `ask_id`。
   - `Hub.WaitAsk(ctx, askID, wait)` 通过多等待者列表 `askWaiters` 配合注册后二次查库消除丢唤醒竞态；`ask_get` 与本机回环 `GET /api/v1/asks/{id}?wait_sec=...` 均将 `wait_sec` 上限裁剪为 25 秒，兼顾快速交互唤醒与代理超时安全。
4. **飞书/Telegram → 外部 Agent 的收件箱队列（含回环消费与入站去重）与可选 Resend HTTPS 实时邮件唤醒**：
   - `internal/store` 第 7 张表 `inbox_messages`（短 ID `m_<10hex>`，按 `agent` 隔离，`pending` 队列 FIFO 排序，非空 `(channel, chat_id, external_msg_id)` 自动幂等去重防通道重推与重复发信），同时通过 Remote MCP `inbox_pull` / `inbox_ack` 与本机回环 `GET /api/v1/inbox` / `POST /api/v1/inbox/ack` 提供给云端 Agent 或同机协调器（如 `task-gate`）拉取与幂等确认。
   - `notify_send` 默认启用 `allow_reply: true`，通过 `message_links`（`kind="inbox"`, `target_id=reply_agent`，默认固定为 `default_agent` 而与展示标签 `source` 解耦）让用户在飞书/Telegram 直接引用回复任意 MCP 通知卡片即自动入箱；同时提供 `/muse <内容>`、`/inbox [clear|@agent <内容>|<内容>]` 显式指令，不影响既有普通文本路由到 Codex 的规则。
   - `config.WakeEmailConfig` + `internal/mailer` 提供可选的 HTTPS 实时唤醒（支持 `provider: "resend"` `POST /emails` 与 `provider: "cloudflare_temp_email"` `POST /api/send_mail`，均走 443 端口，支持环境变量覆盖与错误脱敏）：当默认 Agent 收到 `/muse` 或引用回复入箱时，同步将**用户纯文本原话（引用回复卡片时前置原卡片标题）+ 可配自然语言附言 `reply_hint`**（默认 `"回复请通过飞书 NotifyHub 发给我。"`，设 `"none"` 关闭）作为唤醒邮件发送到其已验证收件箱（如 `<handle>@muse.ai`），严禁在邮件正文中嵌入工具调用模板或系统提示词以免触发 Muse Sentinel 间接提示词注入护栏；回传飞书与 `inbox_ack` 规则由用户在 Muse 原生对话中一次性授权固化。若发信失败则保留 SQLite 收件箱记录作为兜底。

## Alternatives considered

### 1. 本机部署官方 `musegadget` Linux SDK 实现秒级实时双向
- **最强理由**：`facebookincubator/muse-gadget-sdk` 通过 Noise XX WebSocket 与 Muse 云端 VM 建立长连接，可通过 `musegadget send-user-msg` 秒级实时向 Muse 推消息，且无需公网域名。
- **弃用原因**：`musegadget` Linux 首次配对强依赖宿主机具备蓝牙（BLE）靠近手机 Muse App 完成握手，无法在无蓝牙 VPS 上直接部署；同时其 `system.run` 工具暴露宿主机命令执行权限面较大。当前采用纯域名 Remote MCP + 收件箱覆盖无蓝牙 VPS 场景，未来若在带蓝牙设备上需要秒级唤醒，仍可独立叠加而不冲突。

### 2. 直接通过 OpenAPI JSON 将现有 `/api/v1/*` 暴露到公网
- **最强理由**：复用现有 HTTP 路由，无需实现 JSON-RPC 2.0 与 MCP 工具清单。
- **弃用原因**：`/api/v1/status` 会暴露本机 `projects` 与历史会话信息，且本地 CLI 与公网云端共用同一 `api_token` 违背最小权限隔离；同时 Remote MCP（Streamable HTTP）是 `muse.ai` 等主流云端 Agent 的一等连接器协议，一套 `/mcp` 端点可被任意支持 Remote MCP 的外部 Agent 复用。

### 3. 在 `notify-hub` 内置完整 OAuth 2.1 动态客户端注册（DCR）
- **最强理由**：支持部分仅接受 OAuth 授权码流程的第三方 MCP 客户端开箱直连。
- **弃用原因**：`muse.ai` Custom Connector 原生支持通过安全凭据框输入静态 `Bearer Token`；个人自托管场景内置 OAuth 授权页、令牌签发与刷新状态机复杂度过高且引入额外持久化面，违背本仓反过度设计原则。若后续遇到强制 OAuth 的客户端，可在反代或独立鉴权前置层扩展。

### 4. 使用标准库 `net/smtp`（465/587）或 Outlook Basic Auth 发送唤醒邮件
- **最强理由**：标准 SMTP 协议不绑定单一邮件服务商。
- **弃用原因**：实测目标 VPS 屏蔽了出站 SMTP 465 与 587 端口（连接超时），且微软已全面停用个人 Outlook 的 SMTP Basic Auth（含应用密码）。改走 Resend 官方 HTTPS API（443 端口，纯标准库 `net/http`）完全绕开出站端口封禁与 OAuth 刷新复杂度，配合自有域名 SPF/DKIM 与收信路由实现零冲突高送达。

## Consequences

- **收益**：
  - 无蓝牙 VPS 仅靠域名 HTTPS 反代 `/mcp` 即可打通 `muse.ai`（及任意 Remote MCP Agent）与飞书/Telegram 的通知、交互审批与指令收件箱闭环。
  - 全链路零新增 Go 第三方依赖、零改动本机 loopback 安全校验、`api_token` 与 `mcp.token` 严格隔离，已通过全仓 `go test -race ./...`、`go vet ./...` 与独立临时环境真实二进制 `curl` 端到端实测。
- **代价与后续注意**：
  - 未启用 `mcp.wake_email` 时，受限于 `muse.ai` 无原生公网入站 Webhook，空闲状态下从飞书发送 `/muse` 或引用回复依赖 Muse 侧定时任务轮询 `inbox_pull`；启用 `mcp.wake_email` 后可由已验证发件邮箱经 Resend HTTPS API 实时唤醒 `<handle>@muse.ai`。
  - `/mcp` 依赖前置反代负责 TLS 终结与路径白名单（仅转发 `/mcp`），部署时需确保不将 `/` 或 `/api/v1/*` 暴露至公网。
