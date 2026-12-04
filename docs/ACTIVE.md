# 当前活跃任务：Notify Hub v1（Codex + Telegram 双向网关与统一 ACP 预留）

- **目标与分支**：在 `main` 上构建单 Go 二进制双向消息通知与人机协同网关 `notify-hub`，支持单向事件通知、阻塞式决策回复（Ask）及手机端通过 Telegram Bot 主动操盘本机原版 `codex`（新开任务、续接已记录会话、`/resume-last`、`/bind`），并在 `Runner` 接口层锁定未来统一 ACP 接入契约。
- **环境安全边界**：所有开发与隔离实测使用独立临时目录与随机回环端口；Telegram 仅长轮询零公网端口；仅走本机未修改官方原版 CLI 子进程，零 OAuth/Auth 凭据接触；公开记录零真实凭据。
- **协作参数（已确认）**：本地 `codex exec` 使用 `-p casa`、`-m gpt-6.2-astra`、`-c model_reasoning_effort=xhigh` 及 fast 模式。

## 切片进度表

| 切片 | 范围 | 负责人 | 状态 | 验证命令 |
| :--- | :--- | :--- | :--- | :--- |
| S0 | 固化合规红线到 `AGENTS.md`、更新施工板、落地架构提案笔记 | Leader | `DONE` | `npm run verify-notes` |
| S1 | Go 模块、配置、SQLite 存储、Notify/Ask 核心、Loopback API 与 CLI | Codex + Leader 严审 | `DONE` | `go test -race ./internal/config ./internal/store ./internal/hub ./internal/api ./cmd/notify-hub` |
| S2 | Telegram 长轮询通道、HTML 转义/分段/附件与指令路由 | Codex + Leader 严审 | `DONE` | `go test -race ./internal/channel/telegram ./internal/hub` |
| S3 | 统一 `Runner` 抽象（ACP 预留）、Codex Runner 与进度流式串联 | Codex + Leader 严审 | `IN_PROGRESS` | `go test -race ./internal/runner/... ./internal/hub` |
| S4 | 全量 `-race`、独立临时环境 CLI 端到端实测、常青文档、笔记流转与清理 | Leader | `PENDING` | `go test -race ./... && go vet ./... && npm run verify-notes` |

## 当前检查点与资源处置

- S0、S1、S2 已完成并在宿主机通过 `go test -count=1 -race ./...` 与 `go vet ./...`（0 SKIP，零 `else`/零 `any`）；正在推进 S3（统一 Runner 抽象、Codex CLI Runner 与流式进度串联）。
