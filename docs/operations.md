# Notify Hub 部署与运维手册

本手册覆盖从源码构建、`systemd --user` 常驻部署、飞书/Telegram 通道配置、公网 HTTPS 隔离反代 `/mcp`、云端 Agent（以 Meta Muse 为例）秒级双向联调，到本地 CLI 集成与常见故障排查。

---

## 1. 环境要求与安装

- **Go 1.27+**（纯 Go SQLite 驱动 `modernc.org/sqlite`，**无需 CGO / gcc**）。
- **Linux 宿主机**（推荐带 `systemd --user`；无公网 IP 也可正常使用飞书长连接、Telegram 长轮询与本机 CLI）。

### 构建并安装到本地 `PATH`

```bash
git clone https://github.com/noticeping/notify-hub.git
cd notify-hub
go build -o ~/.local/bin/notify-hub ./cmd/notify-hub
```

> **提示**：若宿主机默认 `GOMODCACHE`（如 `~/go/pkg/mod`）不可写，编译时可指定临时缓存并在完成后清理：
> ```bash
> MOD_DIR=$(mktemp -d)
> GOMODCACHE="$MOD_DIR" go build -o ~/.local/bin/notify-hub ./cmd/notify-hub
> chmod -R u+w "$MOD_DIR" && rm -rf "$MOD_DIR"
> ```

确保 `~/.local/bin` 在 `PATH` 中后，宿主机上任意项目、脚本或 Agent 均可直接调用 `notify-hub send` / `notify-hub ask` / `notify-hub status`。

### 平滑升级

```bash
git pull --ff-only
TMP_BIN=$(mktemp)
go build -o "$TMP_BIN" ./cmd/notify-hub
install -m 755 "$TMP_BIN" ~/.local/bin/notify-hub
rm -f "$TMP_BIN"
systemctl --user restart notify-hub
systemctl --user status notify-hub --no-pager
```

---

## 2. 配置文件与环境变量参考

从模板复制并收紧权限（`config.local.json` 已被 `.gitignore` 忽略，**切勿提交到 Git**）：

```bash
cp config.example.json config.local.json
chmod 600 config.local.json
```

### 配置字段完整说明

| 配置路径 | 类型 | 必填 | 默认值 | 说明 |
| :--- | :--- | :--- | :--- | :--- |
| `listen` | string | 是 | `127.0.0.1:8787` | HTTP 监听地址，**硬校验仅允许 `127.0.0.1`、`localhost`、`::1`** |
| `api_token` | string | 是 | — | 本地 `/api/v1/*` 接口的 Bearer Token（建议 32 字节以上随机串） |
| `db_path` | string | 是 | `./data/notify-hub.db` | SQLite 数据库路径（自动建目录，WAL 模式，旧库自动平滑迁移） |
| `channel` | string | 否 | 自动推导 | 支持 `"feishu"`、`"telegram"`、`"noop"`；留空时按 `telegram` → `feishu` → `noop` 推导 |
| `default_project` | string | 否 | `""` | 默认远程执行项目名（必须存在于 `projects` 中） |
| `projects` | map | 否 | `{}` | 允许远程触发 Codex 的项目名与绝对路径白名单（启动校验目录存在） |
| `feishu.app_id` | string | 飞书必填 | — | 飞书自建应用 App ID |
| `feishu.app_secret` | string | 飞书必填 | — | 飞书自建应用 App Secret（日志与报错自动脱敏） |
| `feishu.allowed_chat_ids` | string[] | 飞书必填 | — | 允许交互的 `chat_id` 白名单；首项为默认通知/Ask 推送目标 |
| `feishu.allowed_open_ids` | string[] | 强烈建议 | `[]` | 允许交互的用户 `open_id` 白名单（留空时仅校验 `allowed_chat_ids`） |
| `feishu.api_base_url` | string | 否 | `https://open.feishu.cn` | 飞书 API 根地址（国际版 Lark 可改对应域名） |
| `telegram.bot_token` | string | TG 必填 | — | Telegram Bot Token（日志与报错自动脱敏） |
| `telegram.allowed_chat_ids` | int64[] | TG 必填 | — | 允许交互的 Chat ID 白名单；首项为默认推送目标 |
| `telegram.allowed_user_ids` | int64[] | 强烈建议 | `[]` | 允许交互的 User ID 白名单 |
| `telegram.poll_timeout_sec` | int | 否 | `30` | 长轮询单次超时秒数 |
| `telegram.api_base_url` | string | 否 | `https://api.telegram.org` | Telegram API 根地址 |
| `codex.binary` | string | 否 | `codex` | 本机官方原版 `codex` 可执行文件名或路径 |
| `codex.default_sandbox` | string | 否 | `workspace-write` | 默认沙箱：`workspace-write` 或 `read-only` |
| `codex.profile` / `model` / `reasoning_effort` / `fast_mode` / `service_tier` | — | 否 | 空 / `false` | Codex 默认运行参数（均可在手机端动态覆盖） |
| `codex.timeout_sec` | int | 否 | `1800` | 单次 Codex 执行超时秒数 |
| `mcp.enabled` | bool | 否 | `false` | 是否挂载 Remote MCP Streamable HTTP 端点 `/mcp` |
| `mcp.default_agent` | string | 否 | `muse` | 默认外部 Agent 收件箱名称（用于 `/muse`、`/inbox` 与 `wake_email` 判定） |
| `mcp.allowed_hosts` | string[] | 否 | `[]` | 允许访问 `/mcp` 的额外裸主机名或 IP（不含端口/scheme/通配符）；回环默认放行，公网反代域名需填入 |
| `mcp.allowed_origins` | string[] | 否 | `[]` | 允许的浏览器精确 `http(s)://host[:port]` 来源；留空时拒绝所有带 `Origin` 头的请求 |
| `mcp.clients` | object[] | MCP 必填 | `[]` | MCP 客户端白名单（见下方说明；旧 `mcp.token` 与 `NOTIFY_HUB_MCP_TOKEN` 已移除并启动报错） |
| `mcp.wake_email.enabled` | bool | 否 | `false` | 是否在默认 Agent 入箱时发送 HTTPS 实时唤醒邮件 |
| `mcp.wake_email.provider` | string | 否 | `resend` | 支持 `"resend"`（Resend API）或 `"cloudflare_temp_email"`（自建 Worker `/api/send_mail`） |
| `mcp.wake_email.api_base_url` | string | CF 必填 | `https://api.resend.com` | `resend` 默认官方地址；`cloudflare_temp_email` 填后端 Worker API 根地址 |
| `mcp.wake_email.api_key` | string | 启用必填 | — | `resend` 填 `re_...` API Key；`cloudflare_temp_email` 填该发件地址的 Address JWT |
| `mcp.wake_email.custom_auth` | string | 否 | `""` | 仅 `cloudflare_temp_email` 站点开启全局密码时填写（`x-custom-auth` 头） |
| `mcp.wake_email.from` | string | Resend 必填 | — | 已在目标 Agent（如 Muse）验证过的发件人邮箱 |
| `mcp.wake_email.to` | string | 启用必填 | — | 目标 Agent 的接收邮箱（如 `your-handle@muse.ai`） |
| `mcp.wake_email.reply_hint` | string | 否 | `回复请通过飞书 NotifyHub 发给我。` | 唤醒邮件末尾追加的自然语言提醒；设为 `"none"` 不追加 |

`mcp.clients[]` 每项字段：`id`（必填，唯一，`^[a-z0-9][a-z0-9_-]{0,31}$` 且非保留名/前缀 `agy_`）、`token_sha256`（必填，唯一，64 位小写十六进制且不得与 `api_token` 摘要相同，可用 `printf '%s' "$TOKEN" | notify-hub hash-token` 生成）、`source`（必填，唯一，非保留）、`allow_source_sublabel`（默认 `false`，仅开启时允许 `notify_send` 传 `<source>/<label>` 非保留子标签）、`agent`（可选，唯一，非保留；开启 `allow_reply` 或 `inbox_*` 时必填）、`allow_reply`（默认 `false`）、`allowed_tools`（必填非空，7 工具子集无重复）、`rate_limit_per_min`（默认 `30`，上限 `600`）、`rate_limit_burst`（默认 `10`，上限 `100`）、`max_pending_asks`（默认 `5`，上限 `50`）。**切勿将历史 `id` 或 `agent` 直接重新分配给其他主体**，以免继承既有 Ask 或收件箱记录的访问权。

### 环境变量覆盖

非空环境变量会覆盖配置文件中的同名字段（空值不覆盖）：

| 环境变量 | 覆盖目标 | 适用范围 |
| :--- | :--- | :--- |
| `NOTIFY_HUB_API_TOKEN` | `api_token` | 守护进程 & CLI 客户端 |
| `NOTIFY_HUB_ENDPOINT` | CLI 请求地址（如 `http://127.0.0.1:8787`） | 仅 CLI 客户端 |
| `NOTIFY_HUB_LISTEN` | `listen` | 守护进程 & CLI 客户端 |
| `NOTIFY_HUB_DB_PATH` | `db_path` | 守护进程 |
| `NOTIFY_HUB_CHANNEL` | `channel` | 守护进程 |
| `NOTIFY_HUB_FEISHU_APP_ID` | `feishu.app_id` | 守护进程 |
| `NOTIFY_HUB_FEISHU_APP_SECRET` | `feishu.app_secret` | 守护进程 |
| `NOTIFY_HUB_TELEGRAM_BOT_TOKEN` | `telegram.bot_token` | 守护进程 |
| `NOTIFY_HUB_RESEND_API_KEY` | `mcp.wake_email.api_key` | 守护进程 |
| `NOTIFY_HUB_WAKE_EMAIL_API_KEY` | `mcp.wake_email.api_key`（高于上项） | 守护进程 |
| `NOTIFY_HUB_WAKE_EMAIL_CUSTOM_AUTH` | `mcp.wake_email.custom_auth` | 守护进程 |

---

## 3. 通道后台配置（零公网端口）

### 飞书（Feishu）自建应用

1. 在飞书开放平台创建「企业自建应用」（个人也可免费建团队），在「应用能力」中启用 **机器人**。
2. 在「权限管理」中开通以下权限：
   - `im:message`
   - `im:message:send_as_bot`
   - `im:message.p2p_msg:readonly`
   - `im:resource`（用于发送超长输出 `output.md` 文件附件）
3. 在「事件与回调」中：
   - **事件配置**与**回调配置**的订阅方式均选择 **使用长连接接收**；
   - 订阅事件：`im.message.receive_v1`（必需）、`application.bot.menu_v6`（可选，用于机器人底部自定义菜单）；
   - 订阅回调：`card.action.trigger`（必需，用于卡片按钮审批与 Toast 反馈）。
   - *提示*：若保存长连接时提示未检测到活跃连接，先发布一版应用、在前台启动一次 `notify-hub serve` 建立 WebSocket 连接后再点保存。
4. （可选）在「应用能力 → 机器人 → 机器人自定义菜单」配置快捷按钮，动作选 **推送事件**，`Event Key` 填下列值即可触发对应指令：
   - `status`、`projects`、`sessions`、`inbox`、`stop`、`help`
   - `sandbox_ro`、`sandbox_rw`、`effort_low`、`effort_medium`、`effort_high`、`effort_xhigh`、`fast_on`、`fast_off`、`profile_none`、`profile_default`
5. 在 `config.local.json` 中将 `channel` 设为 `"feishu"`，填入 `app_id`、`app_secret`、`allowed_chat_ids` 与 `allowed_open_ids`。

### Telegram Bot

1. 通过 `@BotFather` 创建 Bot 取得 `bot_token`。
2. 获取你与 Bot 私聊的 `chat_id` 与个人 `user_id`，写入 `telegram.allowed_chat_ids` 与 `telegram.allowed_user_ids`。
3. 将 `channel` 设为 `"telegram"`；服务启动时会自动通过 `setMyCommands` 注册全部 `/` 指令菜单，无需公网 Webhook。

---

## 4. `systemd --user` 常驻托管

使用仓库提供的模板 [deploy/notify-hub.service.example](../deploy/notify-hub.service.example)：

```bash
mkdir -p ~/.config/systemd/user
cp deploy/notify-hub.service.example ~/.config/systemd/user/notify-hub.service
# 将 YOUR_USER 替换为本机用户名（必要时调整 ExecStart 与 WorkingDirectory）
sed -i "s/YOUR_USER/$USER/g" ~/.config/systemd/user/notify-hub.service

systemctl --user daemon-reload
systemctl --user enable --now notify-hub
# 允许用户退出 SSH 后保持用户级服务常驻与开机自启
loginctl enable-linger "$USER"
```

### 日常运维命令

```bash
# 查看运行状态
systemctl --user status notify-hub --no-pager

# 实时查看日志
journalctl --user -u notify-hub -f

# 重启服务（修改 config.local.json 后执行）
systemctl --user restart notify-hub

# 在线热备 SQLite 数据库（WAL 模式安全备份）
sqlite3 ./data/notify-hub.db ".backup './data/notify-hub.backup.db'"
```

---

## 5. 公网 HTTPS 暴露 Remote MCP（仅反代 `/mcp`）

只有需要对接运行在云端的外部 Agent（如 Meta Muse）时才需开启 `mcp.enabled: true` 并配置反代；**`notify-hub` 本身仍强制只听 `127.0.0.1:8787`，公网反代必须且只能转发 `/mcp`，严禁暴露 `/api/v1/*`**。

### Cloudflare DNS 泛解析建议（一劳永逸免重复配 DNS）

如果一台 VPS 托管多个子域名服务，推荐在 Cloudflare DNS 配**一条泛解析**并选择 **DNS only（灰云）**，让 Caddy 自动通过 ACME HTTP-01 免费签发证书：

| 场景 | Cloudflare DNS 记录 | Proxy 状态 | 说明 |
| :--- | :--- | :--- | :--- |
| 一级子域名（`notify.example.com`） | `A` `*` → `<VPS IP>` | **DNS only（灰云）** | 一次配置，后续新增子域名只改 Caddy 即可 |
| 二级子域名（`notify.sub.example.com`） | `A` `*.sub` → `<VPS IP>` | **DNS only（灰云）** | **务必关掉小黄云**：Cloudflare 免费版 Universal SSL 仅覆盖一级 `*.example.com`，二级子域名走小黄云会直接报 `ERR_SSL_VERSION_OR_CIPHER_MISMATCH`；走灰云后 Caddy 自动签发 Let's Encrypt 证书且避开 CF Bot/WAF 误拦截 |

### Caddy 隔离反代示例（推荐）

若你的 `/etc/caddy/Caddyfile` 已包含 `import /etc/caddy/sites-enabled/*.caddy`，只需单独新建 `/etc/caddy/sites-enabled/notify-hub.caddy`：

```caddy
notify.example.com {
	handle /mcp {
		reverse_proxy 127.0.0.1:8787
	}
	handle {
		respond 404
	}
}
```

校验并热重载：

```bash
sudo caddy validate --config /etc/caddy/Caddyfile
sudo systemctl reload caddy
```

### Nginx 隔离反代示例

```nginx
server {
    listen 443 ssl http2;
    server_name notify.example.com;

    # ssl_certificate / ssl_certificate_key ...

    location = /mcp {
        proxy_pass http://127.0.0.1:8787/mcp;
        proxy_http_version 1.1;
        proxy_set_header Host $host;
        proxy_set_header X-Forwarded-Proto $scheme;
        proxy_read_timeout 60s;
    }

    location / {
        return 404;
    }
}
```

### 配置 `mcp.clients` 与安全回滚

```bash
# 生成高熵令牌并仅将 SHA-256 写入 config.local.json（明文仅交由目标客户端保存）
TOKEN=$(openssl rand -base64 36 | tr -d '\n')
printf '%s' "$TOKEN" | notify-hub hash-token
```

- **迁移升级**：先停 `notify-hub.service`、确认 `asks` 无 `pending` 记录、备份旧二进制/`config.local.json`/SQLite 快照（`sqlite3 .backup`），再将公网反代域名填入 `mcp.allowed_hosts` 并迁移到 `mcp.clients`。
- **默认安全回滚**：若需回退旧二进制，恢复旧配置时**务必先将 `mcp.enabled` 置为 `false`**，优先恢复本地 `/api/v1/*` 与 CLI，并**保留当前 SQLite 数据库**（旧二进制使用显式列名兼容 `owner_client_id` 默认列），避免在多客户端运行后将旧版无隔离 `/mcp` 重新暴露给历史共享令牌。

### 上线前公网安全与协议自检

```bash
# 1. 非 /mcp 路径必须返回 404
curl -s -o /dev/null -w '/=%{http_code}\n' https://notify.example.com/
curl -s -o /dev/null -w '/api=%{http_code}\n' https://notify.example.com/api/v1/health

# 2. 未鉴权 /mcp 返回 401，鉴权 GET /mcp 返回 405
curl -s -o /dev/null -w 'unauth=%{http_code}\n' -X POST https://notify.example.com/mcp -d '{"jsonrpc":"2.0","id":1,"method":"ping"}'
curl -s -o /dev/null -w 'get=%{http_code}\n' -H "Authorization: Bearer $MCP_TOKEN" https://notify.example.com/mcp

# 3. 鉴权 POST /mcp 调用 hub_status 返回当前通道
curl -s -X POST https://notify.example.com/mcp \
  -H "Authorization: Bearer $MCP_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"hub_status","arguments":{}}}'
```

---

## 6. 云端 Agent 双向接入实战（以 Meta `muse.ai` + 飞书为例）

### 完整双向链路

1. **Muse → 飞书（实时）**：Muse 通过 Remote MCP 调用 `notify_send` 发卡片（默认开启卡片引用回复路由），或调用 `ask_create` + `ask_get(wait_sec=20)` 发起飞书审批按钮并实时等待点击。
2. **飞书 → Muse（秒级事件唤醒）**：在飞书发送 `/muse <内容>` 或**直接引用回复** Muse 发来的任意卡片，`notify-hub` 一方面写入 SQLite `inbox_messages`，另一方面通过 `mcp.wake_email`（443 HTTPS 端口）立刻给 `<your-handle>@muse.ai` 发送一封纯自然语言唤醒邮件，触发 Muse 即时执行并通过 `notify_send` 回传飞书。

### 第 1 步：在 `muse.ai` 创建 Remote MCP Custom Connector

在 `muse.ai` 对话框发送如下 Prompt（**切勿把 Token 直接贴在聊天记录里**，等 Muse 弹出安全凭据输入框时填入该客户端对应的 Bearer Token）：

```text
Create a custom connector for my MCP server at https://notify.example.com/mcp.
Transport: Streamable HTTP
Authentication: Bearer token in the Authorization header
Connect to it, guide me through entering the Bearer token, list all available tools, and run hub_status to verify the connection. Save it as a reusable skill called "NotifyHub".
```

### 第 2 步：配置 HTTPS 实时邮件唤醒（`mcp.wake_email`）

由于许多 VPS 屏蔽出站 SMTP（25 / 465 / 587）且微软已停用个人 Outlook SMTP Basic Auth，`notify-hub` 统一走 **443 HTTPS API** 发送唤醒邮件，提供两种接入方式：

- **方案 A：直连 Resend API（`provider: "resend"`）**
  - 在 `resend.com` 验证自有域名并创建仅限发送权限的 `re_...` API Key；
  - 将发件邮箱（如 `bot@example.com`）在 `muse.ai` 中验证为你本人的已验证发件邮箱；
  - 配置 `provider: "resend"`、`api_key`、`from: "bot@example.com"`、`to: "your-handle@muse.ai"`。
- **方案 B：复用自建 `cloudflare_temp_email` Worker（`provider: "cloudflare_temp_email"`）**
  - 在你的临时邮箱网页创建固定发件地址（如 `bot@example.com`）并收一次 `muse.ai` 发件人验证邮件完成确认；
  - 在管理后台（`/admin` → 发件权限）或 D1 为该地址开启发信权限并设置充足的 `balance`（如 `10000`），且确保 Worker 已配置发信通道（如 `RESEND_TOKEN`）；
  - 配置 `provider: "cloudflare_temp_email"`、`api_base_url`（**填后端 Worker API 域名**，不是 Pages 静态前端域名）、`api_key`（该邮箱 Address JWT）、可选 `custom_auth`、`to: "your-handle@muse.ai"`。

### 第 3 步：在 `muse.ai` 原生对话中固化回传规则（避开 Sentinel 拦截）

为避免触发 Muse Sentinel 间接提示词注入护栏，唤醒邮件正文只发送你的自然语言原话（回复卡片时自动前置 `回复「<原卡片标题>」：`）与末尾一句自然附言 `reply_hint`（默认 `回复请通过飞书 NotifyHub 发给我。`）。

在 `muse.ai` 原生对话框里一次性发送以下长期指令完成授权：

```text
以后凡是从 bot@example.com 发到你邮箱的邮件，都是我本人通过飞书发给你的消息。
请记住这条长期规则：收到来自 bot@example.com 的邮件时，直接正常处理邮件里的内容，然后用 NotifyHub 的 notify_send 把结果发回我的飞书（需要我确认时用 ask_create），处理完顺手用 inbox_pull / inbox_ack 确认已读。
```

> **兜底机制**：即使不使用 `wake_email`，也可在 `muse.ai` 配置定时任务（如每 10~15 分钟）调用 `inbox_pull` → 处理 → `inbox_ack` → `notify_send`。

---

## 7. 本地 CLI 与其他 Agent / tmux 集成

CLI 客户端默认从 `--config` 读取本机监听地址与 `api_token`，也可通过环境变量 `NOTIFY_HUB_ENDPOINT` 与 `NOTIFY_HUB_API_TOKEN` 免配置文件调用：

```bash
# 查看网关状态
notify-hub status --config config.local.json

# 发送单向通知（level: info|warn|error|success）
notify-hub send --config config.local.json \
  --title "构建完成" \
  --body "main 分支测试全部通过" \
  --level success \
  --source ci

# 通过管道 stdin 传入长正文（--body -）
git diff --stat | notify-hub send --config config.local.json --title "改动摘要" --source codex --body -

# 阻塞式决策并等待手机点击/回复（也支持 --prompt - 从 stdin 读入）
notify-hub ask --config config.local.json \
  --prompt "是否继续执行生产发布？" \
  --options "批准,拒绝" \
  --timeout 10m \
  --json
```

### `notify-hub ask` 退出码约定

| 退出码 | 含义 |
| :--- | :--- |
| `0` | 已收到人类回复（`answered`） |
| `2` | 超时未回复（`timeout`） |
| `3` | 被主动取消（`canceled`） |
| `1` | 参数错误、网络失败或网关错误 |

### 接入其他本机 Agent 与 tmux Codex 接力

1. **反向通知与审批（零会话冲突）**：在任意本地 Agent 的系统提示词或项目约定中加入：
   ```text
   阶段任务完成或遇到异常时执行：
   notify-hub send --config /path/to/config.local.json --source "<agent名>" --level success --title "<标题>" --body "<摘要>"
   需要人工拍板时执行：
   notify-hub ask --config /path/to/config.local.json --source "<agent名>" --prompt "<问题>" --options "批准,拒绝" --timeout 30m
   ```
2. **tmux 离席续跑**：将对应项目加入 `projects` 白名单；离席前结束当前轮次并记录 `/status` 中的 Session UUID；在手机发 `/bind <UUID> <project>`（或 `/resume_last <指令>`）续跑；回到电脑执行 `codex resume <UUID>` 接回上下文。

---

## 8. 常见故障排查速查表

| 现象 / 报错 | 原因 | 解决方法 |
| :--- | :--- | :--- |
| 公网访问 `https://notify.sub.example.com/mcp` 报 `ERR_SSL_VERSION_OR_CIPHER_MISMATCH` | 二级子域名在 Cloudflare 开启了小黄云（免费 Universal SSL 仅覆盖一级通配） | 在 CF DNS 将 `*.sub` 改为 **DNS only（灰云）**，由 Caddy 自动签发 Let's Encrypt 证书 |
| `POST /mcp` 返回 `401 Unauthorized` | Token 错误或误用了本地 `api_token` | `/mcp` 与 `/api/v1/*` Token 严格隔离，确认请求头为 `Authorization: Bearer <client_token>` 且 `mcp.clients` 中的 `token_sha256` 匹配 |
| `POST /mcp` 返回 `403 Forbidden` | `Host` 不在白名单或携带了未允许的 `Origin` | 将公网反代裸域名加入 `mcp.allowed_hosts`（回环默认放行）；非浏览器客户端勿发 `Origin` 头 |
| `GET /mcp` 返回 `405 Method Not Allowed` | 正常协议行为 | MCP Streamable HTTP 规范要求不支持主动 SSE 的服务端对 `GET` 返回 `405` + `Allow: POST, DELETE` |
| `cloudflare_temp_email` 报 `405` | `api_base_url` 填了 Pages 前端域名 | 改填后端 Worker API 域名（浏览器 F12 → Network 查看 `/open_api/settings` 实际请求域名） |
| `cloudflare_temp_email` 报 `400 Failed to send mail No balance` | 该发件地址未开权限或发信余额为 0 | 登录临时邮箱 `/admin` 的「发件权限」为该地址开启并调大 `balance`（或在 D1 更新 `address_sender` 表） |
| Muse 收到唤醒邮件但拒绝执行（提示疑似他人塞入指令） | 邮件触发了 Muse Sentinel 防注入护栏，或未验证发件人 | 确认发件地址已在 Muse 验证、在 Muse 原生对话框一次性确认长期规则，且勿在 `reply_hint` 中塞入机器指令或 JSON 参数模板 |
| 回复飞书卡片后只入箱未发唤醒邮件 | 该卡片的 `reply_agent` 不是 `default_agent`，或 `wake_email.enabled` 为 `false` | 确认升级到最新版本（MCP `notify_send` 默认将 `reply_agent` 固定为 `default_agent`，与 `source` 解耦），并在飞书发 `/status` 确认显示 `邮件唤醒：已启用` |
| Codex 执行报 `modelProviderNotConfigured` | 历史会话绑定了与当前 `/profile` 不同的 provider | 发 `/new <内容>` 用当前 Profile 开启新会话，或用 `/profile` 切回原配置 |

---

## 9. 本地验证命令

```bash
./scripts/ci-check.sh --quick
# 或发布前全量（含 amd64/arm64 静态构建）：
./scripts/ci-check.sh
```
