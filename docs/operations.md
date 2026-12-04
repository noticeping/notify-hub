# Notify Hub 运维与使用指南

## 构建与安装

需要 Go 1.27+（纯 Go SQLite 驱动，无 CGO 依赖）：

```bash
go build -o ~/.local/bin/notify-hub ./cmd/notify-hub
```

将二进制放到 `~/.local/bin/notify-hub`（确保 `~/.local/bin` 在 `PATH` 中）后，宿主机上任意项目、脚本或 Agent 均可直接调用 `notify-hub send` / `notify-hub ask`。

## 配置说明

从 [config.example.json](../config.example.json) 复制为本地配置文件（如 `config.local.json`，已被 `.gitignore` 忽略，建议权限 `chmod 600`），填入实际参数：

- `listen`：本地 HTTP 监听地址，仅允许 loopback（`127.0.0.1`、`localhost`、`::1`）。
- `api_token`：本地 HTTP API 的 Bearer Token。
- `db_path`：SQLite 数据库文件路径（自动创建父目录，启用 WAL 模式，兼容旧库平滑迁移）。
- `channel`：订阅通道选择，支持 `"telegram"`、`"feishu"`、`"noop"`（留空时自动按 `telegram` → `feishu` → `noop` 推导）。
- `default_project` / `projects`：允许远程触发 Codex 的项目名称与绝对目录白名单。
- `telegram`：`channel` 为 `telegram` 时必填 `bot_token` 与 `allowed_chat_ids`，建议同时配置 `allowed_user_ids`。
- `feishu`：`channel` 为 `feishu` 时必填 `app_id`、`app_secret` 与 `allowed_chat_ids`，建议同时配置 `allowed_open_ids`（用户 `open_id`）；`api_base_url` 默认 `https://open.feishu.cn`。
- `codex`：`binary`（默认 `codex`）、`default_sandbox`（`workspace-write` 或 `read-only`，默认 `workspace-write`）、可选 `profile` / `model` / `reasoning_effort` / `fast_mode` / `service_tier`、`timeout_sec`（默认 `1800`）。

敏感字段支持环境变量覆盖（优先级高于配置文件，空环境变量不覆盖）：

- `NOTIFY_HUB_API_TOKEN`
- `NOTIFY_HUB_CHANNEL`
- `NOTIFY_HUB_TELEGRAM_BOT_TOKEN`
- `NOTIFY_HUB_FEISHU_APP_ID`
- `NOTIFY_HUB_FEISHU_APP_SECRET`
- `NOTIFY_HUB_LISTEN`
- `NOTIFY_HUB_DB_PATH`

## 常驻托管（systemd --user）

参考 [deploy/notify-hub.service.example](../deploy/notify-hub.service.example)，将路径替换为本机用户名并写入 `~/.config/systemd/user/notify-hub.service`：

```bash
mkdir -p ~/.config/systemd/user
cp deploy/notify-hub.service.example ~/.config/systemd/user/notify-hub.service
# 按实际路径编辑 ~/.config/systemd/user/notify-hub.service 后启动：
systemctl --user daemon-reload
systemctl --user enable --now notify-hub
systemctl --user status notify-hub
```

## 运行与常用命令

### 手动前台启动守护进程

```bash
notify-hub serve --config /path/to/config.local.json
```

收到 `SIGINT` / `SIGTERM` 时优雅关闭 HTTP 服务、停止通道轮询，并终止正在执行的子进程组。

### CLI 客户端命令

客户端命令通过 `--config` 自动读取本地 loopback 地址与 Token，也支持通过环境变量 `NOTIFY_HUB_ENDPOINT` 与 `NOTIFY_HUB_API_TOKEN` 全局配置：

```bash
# 查看网关状态
notify-hub status --config config.local.json

# 发送单向通知（支持级别图标 info|warn|error|success 与 [source] 来源标签）
notify-hub send --config config.local.json \
  --title "构建完成" \
  --body "main 分支测试全部通过" \
  --level success \
  --source ci

# 通过管道 stdin 传入长正文（--body -）
git diff --stat | notify-hub send --config config.local.json --title "改动摘要" --source codex --body -

# 发送阻塞式决策并等待手机回复（也支持 --prompt - 从 stdin 读入）
notify-hub ask --config config.local.json \
  --prompt "是否继续执行生产发布？" \
  --options "批准,拒绝" \
  --timeout 10m \
  --json
```

`notify-hub ask` 退出码约定（便于脚本与自动化流程判断）：

| 退出码 | 含义 |
| :--- | :--- |
| `0` | 已收到人类回复（`answered`） |
| `2` | 超时未回复（`timeout`） |
| `3` | 被主动取消（`canceled`） |
| `1` | 参数错误、网络失败或网关错误 |

## 接入其他自动化 Agent 与 tmux 长期 Codex 会话

1. **反向通知与人工审批（推荐，零会话冲突）**：在任意其他 Agent 或 tmux 长期会话的 Prompt / 项目说明中加入如下指令即可：
   ```text
   阶段任务完成或遇到异常时，执行：
   notify-hub send --config /path/to/config.local.json --source "<agent名>" --level success --title "<标题>" --body "<摘要>"
   需要我人工拍板才能继续时，执行：
   notify-hub ask --config /path/to/config.local.json --source "<agent名>" --prompt "<问题>" --options "批准,拒绝" --timeout 30m
   ```
2. **tmux 离席接力续跑**：
   - 将对应项目目录加入 `projects` 白名单；离席前确保 tmux 中当前轮次已结束（建议退出旧 TUI），抄下 `/status` 中的 Session UUID；
   - 在手机发送 `/bind <UUID> <project>`（或若为最近会话直接发 `/resume_last <指令>`）即可续跑；
   - 回到电脑后在 tmux 执行 `codex resume <UUID>` 接回全部上下文。

## 飞书后台一次性配置要点（零公网端口）

1. 在飞书开放平台创建免费个人团队及「企业自建应用」，开启「机器人」能力；
2. 开通权限：`im:message`、`im:message:send_as_bot`、`im:message.p2p_msg:readonly`、`im:resource`；
3. 「事件与回调」中事件订阅与卡片回调均选择**使用长连接接收**，订阅事件 `im.message.receive_v1`、`application.bot.menu_v6`（可选，用于机器人底部自定义菜单）与回调 `card.action.trigger`（若保存长连接时提示未检测到活跃连接，先发布版本并启动一次 `notify-hub serve` 连上后再点保存）；
4. （可选）在「应用能力 → 机器人 → 机器人自定义菜单」添加底部快捷菜单项，动作选「推送事件」，`Event Key` 填 `status`、`projects`、`sessions`、`stop`、`help`、`sandbox_ro`、`sandbox_rw`、`effort_low`、`effort_high`、`effort_xhigh`、`profile_none`、`profile_default` 等即可一键触发对应指令；
5. 将 `channel` 设为 `"feishu"`，在本地忽略配置 `config.local.json` 中填入 `app_id`、`app_secret`、`allowed_chat_ids` 与 `allowed_open_ids`。

## 本地验证命令

```bash
go test -race ./...
go vet ./...
npm run verify-notes
```
