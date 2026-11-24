# Sous 云服务（core-cloud-service）

提供方：core 的 `sous cloud`（`apps/core/internal/cloudsvc`）。使用方：core 的本机 Hub（`internal/cloudlink`、`internal/hub/cloud_link.go`）、Web 的 `CloudAccount.tsx`（只经本机 Hub）、浏览器、邮件服务商和任何能发 Webhook 的服务。决策见 [0035](../decisions/0035-sous-cloud-service.md)。

云服务与工作区 Hub 不共享数据库和会话。所有地址都相对于配置的 `public_url`（HTTPS origin）。JSON 错误统一是 `{"error": {"code", "type", "message"}}`（OpenAI 形状，`message` 是给人看的中文），设备授权的令牌端点按 RFC 8628 回 `{"error", "error_description"}`。

## 浏览器页面（Cookie 会话）

服务端渲染的表单，不含脚本。CSP：`default-src 'none'; style-src 'self'; form-action 'self'; frame-ancestors 'none'`。写操作要求同源（`Origin` 是 `public_url` 或没有），登录后的表单还要带会话的 `csrf` 字段。会话 Cookie `__Host-sous_cloud_session`（HTTPS 时）：HttpOnly、SameSite=Lax、30 天。

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/login?next=` | 邮箱表单；配置了 GitHub 时有 GitHub 登录。`next` 只允许 `/device…` 和 `/account` |
| POST | `/login/code` | 表单 `email`。发 6 位验证码，10 分钟有效。限流：同一邮箱 10 分钟 3 次、一天 10 次，同一 IP 一小时 10 次，超出 429。不透露账号是否存在 |
| POST | `/login/verify` | 表单 `email`、`code`。错 5 次验证码作废；同一 IP 一小时错 20 次后 429。成功后建账号（首次）和会话，303 到 `next` |
| GET | `/auth/github?next=`、`/auth/github/callback` | 可选 GitHub OAuth（`user:email`），state 绑定在 10 分钟的 Cookie 上；用 GitHub 已验证的主邮箱找到或创建账号并关联 GitHub 用户 id |
| GET / POST | `/device?code=`、`/device` | 设备授权的确认页。表单 `user_code`、`action=approve\|deny`、`csrf`。同一账号 10 分钟最多 10 次 |
| GET | `/account` | 邮箱、本周额度、设备列表（含收件地址数和待取条数） |
| POST | `/account/devices/{id}/revoke` | 退出该设备：令牌失效，它的收件地址和暂存内容一起删除 |
| POST | `/account/delete` | 表单 `confirm` 填本账号邮箱。删除账号及会话、设备、授权、用量、收件地址、暂存内容、验证码 |
| POST | `/logout` | 结束会话 |

## 设备登录（RFC 8628 设备授权）

| 方法 | 路径 | 请求 | 回答 |
|---|---|---|---|
| POST | `/api/device/code` | `{"name": "Sous 桌面 · mac", "public_key": "<X25519 公钥，base64，32 字节>"}` | `{device_code, user_code: "XXXX-XXXX", verification_uri, verification_uri_complete, expires_in: 600, interval: 5}`。同一 IP 10 分钟 10 次 |
| POST | `/api/device/token` | `{"device_code", "grant_type"}` | 成功：`{access_token: "sct_…", token_type: "Bearer", device_id, email}`。否则 400：`authorization_pending`、`slow_down`（间隔加 5 秒）、`access_denied`、`expired_token`、`invalid_grant` |

设备令牌是 32 字节随机数，服务端只存 SHA-256。用户码只含 20 个不易混淆的辅音字母，确认页同时显示设备名，用户需核对桌面上显示的码。

## 设备接口（`Authorization: Bearer sct_…`）

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/api/me` | `{email, device_id, device_name, models: ["sous-default"], inbox_mail, quota: {limit, used, resets_at}}`；`limit` 为 -1 表示不限量 |
| POST | `/api/device/revoke` | 退出本设备（同账号页的退出） |
| POST | `/api/inboxes` | 新建收件地址，绑定到本设备的公钥：`201 {id, webhook_url, email?}`。每账号最多 50 个。地址只在创建时返回一次，服务端只存哈希 |
| GET | `/api/inboxes` | 本设备的收件地址：`{inboxes: [{id, created_at, pending}]}`（不含地址） |
| DELETE | `/api/inboxes/{id}` | 删除收件地址和它的暂存内容 |
| GET | `/api/inbox/items?limit=100` | 本设备待取的条目（最多 200）：`{items: [{id, inbox_id, received_at, sealed}]}`，`sealed` 是 base64 |
| POST | `/api/inbox/ack` | `{"ids": [...]}`（最多 500），删除已取走的条目，只删本设备的 |

## 模型网关

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/v1/models` | 运维配置的模型 id |
| POST | `/v1/chat/completions` | OpenAI Chat Completions（含 `stream`、工具调用），由 `provider.ServeHTTPBody` 转成配置的上游 |
| POST | `/v1/responses` | OpenAI Responses，同上 |

请求的 `model` 选配置里同名的模型，不认识就用第一个；上游模型、密钥和推理强度由运维决定，请求不能指定。每个回答最多 `max_output_tokens`，并且不超过本周剩余额度。

- 401 `unauthorized`：没有或无效的设备令牌（已退出、账号已删除）。
- 402 `quota_exhausted`：本周额度用完，消息里写明重置时间（周一 00:00 北京时间）。
- 429 `rate_limited`：每台设备每分钟超过 `requests_per_minute`；429 `upstream_rate_limited`：上游限流。
- 503 `no_model`：没有配置模型。

每次请求记一条用量（账号、设备、时间、模型、路径、状态、输入和输出 token），并累加到本周用量。额度在请求前检查，所以最后一次请求可能略超额度。

## 收件

### Webhook

`POST /in/{secret}`：`secret` 是 32 位十六进制（128 位随机）。任意正文，最多 256 KiB。回 202 `{"ok": true}`；未知地址 404；每个收件地址每分钟 120 次、每个 IP 每分钟 600 次，超出 429；待取满 `max_items`（默认 1000）时 507 `inbox_full`。

### 入站邮件

地址格式 `p-<26 位 base32 小写>@<inbox.mail_domain>`。把邮件服务商的入站 Webhook 指到 `POST /in/mail`，并用共享密钥证明身份：请求头 `X-Sous-Inbound-Secret`、查询参数 `?key=` 或 HTTP Basic 密码三选一，密钥错 401。支持的正文：

| 格式 | 字段（大小写不敏感） |
|---|---|
| JSON（Postmark 等） | `from`/`sender`，`to`/`recipient`（字符串或数组，可带显示名），`subject`，`text`/`TextBody`/`plain`/`body-plain`/`stripped-text` |
| 表单或 multipart（Mailgun、SendGrid Inbound Parse） | `from`/`sender`，`recipient`/`to`，`subject`，`text`/`body-plain`/`stripped-text` |

只保存第一个匹配的收件人；没有匹配的收件人也回 202（`stored: false`），免得服务商重试。不保存附件和 HTML 正文。

### 加密暂存

服务端收到后立即用收件地址所属设备的公钥做 NaCl 匿名密封（`crypto_box_seal`：X25519 + XSalsa20-Poly1305，`golang.org/x/crypto/nacl/box.SealAnonymous`），只存密文。明文信封：

```json
{"kind": "webhook", "received_at": "…", "content_type": "application/json", "body": "…", "body_base64": "…(非 UTF-8 时)",
 "headers": {"User-Agent", "X-GitHub-Event", "X-Gitlab-Event", "X-Event-Key", "X-Sentry-Resource"}}
{"kind": "email", "received_at": "…", "from": "…", "to": "…", "subject": "…", "text": "…"}
```

条目在被取走（ack）或超过 `retention_days`（默认 30 天）后删除。

## 桌面侧（本机 Hub）

只在桌面装配（`--desktop-agent-switch`，本机工作区）开放，都需要会话和 CSRF；标 * 的还要求同源 `Origin` 和 `RequireWorkspaceSettings`（与模型设置相同）。回答不包含设备令牌或私钥。

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/api/v1/cloud` | `{link: {linked, server, default_server, email, device_id, pending?: {user_code, verification_uri_complete, expires_at, error?}, inboxes: [{id, project_id, webhook_url, email}], last_sync, last_error, imported}, account?, account_error?, model_active?}` |
| POST* | `/api/v1/cloud/login` | `{"server": "https://…"}`（空用构建时的 `cloudlink.DefaultServer`）。开始设备登录；Hub 在后台按 `interval` 轮询令牌 |
| DELETE | `/api/v1/cloud/login` | 取消等待中的登录 |
| POST* | `/api/v1/cloud/logout` | 在云端退出本设备并删除本机链接文件 |
| POST* | `/api/v1/cloud/model` | `{"generation", "model"?}`。按 `PUT /api/v1/supervisor/model` 的同一流程（准备、合成探测、空闲切换）保存 `openai-chat`、`base_url = <server>/v1`、`api_key = 设备令牌`，负责人和助手直接用网关 |
| POST | `/api/v1/cloud/inboxes` | `{"project_id"}`，项目必须存在 |
| DELETE | `/api/v1/cloud/inboxes/{id}` | 删除收件地址 |
| POST | `/api/v1/cloud/sync` | 立即收取；本机还不能接收线索时回 `notice` |

链接状态存在 `<SOUS_HOME>/workspace/cloud-link.json`（0600）：服务器地址、设备 id、令牌、X25519 密钥对、收件地址到项目的映射。后台每分钟收取一次：解密、转成线索、经本机的 `POST /api/v1/projects/{id}/signals`（`{text, source, author, url}`；`source` 是 `webhook`、`github`、`gitlab`、`sentry` 或 `email`）在进程内导入，成功或被永久拒绝（401、409、429 以外的 4xx）后 ack；接口不存在（404 `no such endpoint`、405、501）、401、409、429 或 5xx 时保留在云端，下次重试。

手机访问（经中继访问本机工作区）不在这一版范围内。
