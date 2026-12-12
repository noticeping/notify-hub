# 文档导航与维护准则

本目录遵循 [AGENTS.md](../AGENTS.md) 确立的**零堆积常青文档制度**：不设任何历史子目录，所有说明文档只反映当前最新设计或已落地事实，原地覆盖更新，严禁追加日期流水账。

## 文档清单

1. **[../README.md](../README.md)**：项目总览、架构图、核心特性、5 分钟快速开始与手机端指令速查。
2. **[architecture.md](architecture.md)**：系统模块边界、SQLite 7 表数据模型、Loopback HTTP API、飞书/Telegram 交互协议、Remote MCP（Streamable HTTP）桥接、Codex 集成与统一 ACP 预留契约。
3. **[operations.md](operations.md)**：完整部署与运维手册——构建安装、配置与环境变量全表、飞书/Telegram 后台配置、`systemd --user` 托管、Caddy/Nginx 仅反代 `/mcp` + Cloudflare 泛解析、云端 Agent（Meta Muse）双向接入与邮件唤醒、CLI 用法与排障速查表。
4. **[ACTIVE.md](ACTIVE.md)**：全仓唯一滚动施工板，跟踪当前活跃任务的切片状态、验证命令与检查点（结案重置）。
