# Notify Hub

**Notify Hub** 是一个单二进制 Go 编写的通用双向消息通知与人机协同网关（纯 Go、无 CGO 依赖），用于将本机脚本、后台服务、运维告警、本地编码 Agent（如 Codex）以及远程云端 AI Agent（如 Meta Muse）统一接入你的 **飞书** 或 **Telegram**。

> 核心设计原则：**默认零公网端口**（飞书 WebSocket 长连接 / Telegram 长轮询）、**本地 API 强制回环监听**、**按需隔离暴露 `/mcp`**、**绝不触碰任何 Agent 的 OAuth/Auth 凭据文件**。

---

## 系统架构

```text
                       本机脚本 / CI / 其他 Agent
                                  │ CLI (send / ask / status)
                                  │ 或 Loopback HTTP (/api/v1/*, Bearer api_token)
                                  ▼
[飞书 / Telegram] ◄── 长连接/长轮询 ──► [notify-hub @ 127.0.0.1:8787] ──► [SQLite WAL]
       ▲                                  │                    ▲
       │ 卡片通知 / 按钮审批 / 引用回复        │ 官方 CLI 子进程      │ 仅反代 /mcp
       │ /muse /inbox /new /status        ▼                    │ (多客户端 SHA-256)
       │                            [Codex CLI]         [HTTPS 反代 Caddy/Nginx]
       │                                                       ▲
       │                                                       │ Remote MCP (Streamable HTTP)
       └────────────── 可选 HTTPS 实时邮件唤醒 (443) ──────────► [云端 Agent (如 Meta Muse)]
```

---

## 核心特性

- **单二进制、零外部运行时依赖**：内置纯 Go SQLite（`modernc.org/sqlite`，WAL 模式），一条 `go build` 即可直接部署。
- **双主流移动端通道（零公网端口）**：
  - **飞书（Feishu）**：基于官方 `oapi-sdk-go/v3` WebSocket 长连接，支持交互卡片、3 秒内原生 Toast 回调、原地刷新进度、长文本自动转 `output.md` 附件与底部自定义菜单。
  - **Telegram**：纯 `net/http` 长轮询，支持轻量 Markdown→HTML 渲染、自动注册 `/` 菜单、分段发送与附件上传。
- **通知 + 阻塞式人工审批（Ask）**：
  - `notify-hub send` 发送带级别徽章（`info` / `warn` / `error` / `success`）和 `[source]` 标签的通知，支持 `--body -` 管道输入。
  - `notify-hub ask` 发出带可点按钮的决策卡片并同步等待人工拍板，按结果返回明确退出码（`0` 已答复 / `2` 超时 / `3` 取消 / `1` 错误），方便脚本与自动化流水线判断。
  - **防误触路由**：只有点击 Ask 按钮或显式引用回复（Reply）该 Ask 消息才会触发决策，绝不误把普通对话当成审批回复。
- **手机端远程驱动与续接本机 Codex**：
  - 只走本机未修改官方原版 `codex` CLI 子进程，独立进程组管理（取消/超时 `SIGTERM → 3s → SIGKILL`）。
  - 支持项目目录白名单、读写/只读沙箱切换、运行时动态覆盖 `/profile` / `/model` / `/effort` / `/fast`、2.5 秒流式进度节流与 15 秒心跳、同项目/同会话冲突一键中止切换，以及 `/resume_last` / `/bind` 接力桌面会话。
- **Remote MCP（Streamable HTTP）+ 实时邮件唤醒（外部云端 Agent 双向协同）**：
  - 零新增第三方依赖实现 `/mcp`（JSON-RPC 2.0），基于 `mcp.clients` 多客户端 SHA-256 令牌与本地 `api_token` 完全隔离，按客户端强制工具白名单、`source` / `agent` / `ask` 归属隔离、单卡长度预算、HTTP `Host`/`Origin`/严格 JSON 校验、限流与白名单脱敏响应，不泄露本机项目路径或内部通道标识；并提供 `notify-hub hash-token` 生成令牌摘要。
  - 暴露 `notify_send`、`ask_create`、`ask_get`（支持 0–25 秒短长轮询防云端超时）、`ask_cancel`、`inbox_pull`、`inbox_ack`、`hub_status` 7 个工具。
  - 在飞书/Telegram 直接**引用回复**云端 Agent 卡片或发送 `/muse <内容>` 即可写入收件箱；开启 `mcp.wake_email`（支持 Resend HTTPS API 与自建 `cloudflare_temp_email` Worker，走 443 端口绕开 VPS 出站 SMTP 封禁）后可实现秒级事件唤醒，并自动附带原卡片标题与可配自然语言附言 `reply_hint`。

---

## 5 分钟快速开始

### 1. 构建二进制

需要 Go 1.27+（无 CGO 依赖）：

```bash
git clone https://github.com/noticeping/notify-hub.git
cd notify-hub
go build -o ~/.local/bin/notify-hub ./cmd/notify-hub
```

### 2. 准备本地配置

```bash
cp config.example.json config.local.json
chmod 600 config.local.json
```

编辑 `config.local.json`（已被 `.gitignore` 忽略），填入：
- `api_token`：随机生成的本地接口密钥；
- `channel`：`"feishu"` 或 `"telegram"`（或留空自动识别，未配置通道时回退 `"noop"`）；
- 对应通道凭据与白名单（`feishu` 填 `app_id` / `app_secret` / `allowed_chat_ids` / `allowed_open_ids`；`telegram` 填 `bot_token` / `allowed_chat_ids` / `allowed_user_ids`）；
- `projects` 与 `default_project`：允许远程触发 Codex 的绝对路径白名单。

### 3. 启动守护进程并验证

```bash
# 前台试跑（生产环境推荐使用 systemd --user，见部署文档）
notify-hub serve --config ./config.local.json

# 另开终端测试状态、单向通知与阻塞审批
notify-hub status --config ./config.local.json
notify-hub send --config ./config.local.json --level success --source demo --title "部署完成" --body "所有检查已通过"
notify-hub ask --config ./config.local.json --prompt "是否继续执行发布？" --options "批准,拒绝" --timeout 5m --json
```

---

## 手机端常用指令速查

| 分类 | 指令 | 说明 |
| :--- | :--- | :--- |
| **通用** | `/help`、`/status`、`/stop` | 查看命令清单、当前状态与参数、中止运行中的任务 |
| **项目管理** | `/projects`、`/sandbox [workspace-write\|read-only]` | 切换默认项目、查看或切换默认沙箱模式 |
| **会话控制** | `/sessions`、`/use <id>`、`/bind <uuid> [project]` | 浏览并切换会话、绑定桌面端 Codex 会话 UUID |
| **发起执行** | `/new [project] <prompt>`、`/ro <prompt>`、`/resume_last <prompt>` | 新开任务、单次只读执行、续接最近会话（兼容 `/resume-last`） |
| **参数覆盖** | `/profile [name\|none\|default]`、`/model`、`/effort`、`/fast` | 按聊天维度覆盖 Codex `-p`、模型、思考等级（`low\|medium\|high\|xhigh`）与 Fast 模式 |
| **云端 Agent** | `/muse <内容>`、`/inbox [clear\|@agent <内容>\|<内容>]` | 向外部 Agent 收件箱投递指令（启用 `wake_email` 时同步触发实时邮件唤醒）、查看或清空待拉取队列 |
| **快捷回复** | **引用回复（Reply）** Ask / 任务结果 / 云端通知卡片 | 精准回复对应决策、续接对应 Codex 会话，或直接回复并唤醒云端 Agent |

---

## 文档导航

- **[docs/operations.md](docs/operations.md)**：完整部署与运维手册（配置全表、`systemd --user` 托管、飞书/Telegram 后台配置、Caddy/Nginx 仅反代 `/mcp` + Cloudflare 泛解析、Meta Muse 双向联调与邮件实时唤醒、CLI 集成与排障清单）。
- **[docs/architecture.md](docs/architecture.md)**：模块边界、SQLite 7 表模型、Loopback HTTP API、Remote MCP 协议与未来统一 ACP Runner 扩展契约。
- **[docs/README.md](docs/README.md)**：文档维护规范与全仓索引。

---

## 开发与验证

```bash
go test -race -count=1 ./...
go vet ./...
npm run verify-notes
```
