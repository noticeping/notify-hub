# Notify Hub 运维与使用指南

## 构建

需要 Go 1.27+（纯 Go SQLite 驱动，无 CGO 依赖）：

```bash
go build -o notify-hub ./cmd/notify-hub
```

## 配置说明

从 [config.example.json](../config.example.json) 复制为本地配置文件（如 `config.local.json`，已被 `.gitignore` 忽略），填入实际参数：

- `listen`：本地 HTTP 监听地址，仅允许 loopback（`127.0.0.1`、`localhost`、`::1`）。
- `api_token`：本地 HTTP API 的 Bearer Token。
- `db_path`：SQLite 数据库文件路径（自动创建父目录，启用 WAL 模式）。
- `default_project` / `projects`：允许远程触发 Codex 的项目名称与绝对目录白名单。
- `telegram`：`bot_token` 为空时自动回退到纯本地 `noop` 通道；非空时必须配置 `allowed_chat_ids`，并建议同时配置 `allowed_user_ids`。
- `codex`：`binary`（默认 `codex`）、`default_sandbox`（`workspace-write` 或 `read-only`，默认 `workspace-write`）、可选 `profile` / `model` / `reasoning_effort`、`timeout_sec`（默认 `1800`）。

敏感字段支持环境变量覆盖（优先级高于配置文件）：

- `NOTIFY_HUB_API_TOKEN`
- `NOTIFY_HUB_TELEGRAM_BOT_TOKEN`
- `NOTIFY_HUB_LISTEN`
- `NOTIFY_HUB_DB_PATH`

## 运行与常用命令

### 启动守护进程

```bash
./notify-hub serve --config config.local.json
```

收到 `SIGINT` / `SIGTERM` 时优雅关闭 HTTP 服务、停止 Telegram 长轮询，并终止正在执行的子进程组。

### CLI 客户端命令

客户端命令通过 `--config` 自动读取本地 loopback 地址与 Token，也支持通过 `--endpoint` / `NOTIFY_HUB_ENDPOINT` 与 `--token` / `NOTIFY_HUB_API_TOKEN` 指定：

```bash
# 查看网关状态
./notify-hub status --config config.local.json

# 发送单向通知
./notify-hub send --config config.local.json \
  --title "构建完成" \
  --body "main 分支测试全部通过" \
  --level success \
  --source ci

# 发送阻塞式决策并等待手机回复
./notify-hub ask --config config.local.json \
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

## 本地验证命令

```bash
go test -race ./...
go vet ./...
npm run verify-notes
```
