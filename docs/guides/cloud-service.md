# Sous 云服务 · 运维指南

`sous cloud` 是独立的 Sous 云服务（决策 [0035](../decisions/0035-sous-cloud-service.md)）：邮箱验证码和可选 GitHub 登录、桌面设备登录、按周赠送额度的 OpenAI 兼容模型网关，以及每个项目的 Webhook 和收件邮箱（端到端加密暂存，电脑上线后取走）。它不是工作区 Hub，不保存对话、项目或任务。接口见 [core-cloud-service](../api/core-cloud-service.md)，容器部署文件在 `work/infra/cloud/`。

手机访问本机工作区不在这一版里，桌面「账号与设备」页也这样写明。

## 需要准备的东西

| 项目 | 用途 | 没有时 |
|---|---|---|
| 一台常在线的 Linux 服务器（1 核 1 GB 足够起步）和持久磁盘 | 运行服务和 SQLite | 无法部署 |
| 一个域名，例如 `cloud.example.com`，A/AAAA 记录指向服务器，开放 80/443 | HTTPS（Caddy 自动申请证书）和 `public_url` | 无法部署 |
| SMTP 账号（主机、端口 587 或 465、用户名、密码、发件地址） | 发送登录验证码 | 只能用 `mail.mode: log`，仅限开发 |
| 上游模型的 API 密钥和地址（任何 `openai-chat`、`openai-responses` 或 `anthropic` 兼容服务） | 模型网关 | 网关回 503 `no_model` |
| 可选：收件子域（如 `in.example.com`）的 MX 记录和一个支持入站 Webhook 的邮件服务商（Postmark、Mailgun、SendGrid） | 项目收件邮箱 | 只有 Webhook 地址 |
| 可选：GitHub OAuth App（回调地址 `https://cloud.example.com/auth/github/callback`） | GitHub 登录 | 只有邮箱登录 |

密钥只放在环境变量里，配置文件里只写变量名（`*_env`）。

## 部署（Docker Compose + Caddy）

在服务器上进入 `work/infra/cloud/`：

1. `cloud.example.yaml` 复制成 `cloud.yaml`，把 `public_url`、`mail`、`models`、`inbox` 换成自己的值。
2. `env.example` 复制成 `.env`，填 `SOUS_CLOUD_DOMAIN` 和各个密钥。`.env` 已被 Git 忽略，不要提交。
3. `docker compose up -d --build`。`docker compose logs -f cloud` 应出现 `sous cloud listening`。
4. 浏览器打开 `https://<域名>/login`，用邮箱验证码登录，确认能看到「账号」页。

不用容器时：在 `apps/core` 运行 `wok run core build-cloud-linux`（产物在 `build/core/cloud-linux-amd64/sous`），用 systemd 以专用无特权用户运行 `sous cloud --config /etc/sous/cloud.yaml`，数据目录权限 `0700`，前面放一个同机的 HTTPS 反代并设 `trust_proxy: true`。

## 让桌面连上

- 官方服务：构建桌面时加 `-ldflags "-X github.com/XiaoXianThis/Sous/apps/core/internal/cloudlink.DefaultServer=https://<域名>"`，登录框会预填这个地址。
- 自建服务：用户在桌面「设置 → 账号与设备」的 Sous 云里填 `https://<域名>`。

用户流程：点「登录 Sous 云」→ 桌面显示登录码并打开浏览器 → 浏览器里用邮箱登录、核对登录码、确认 → 桌面几秒内完成登录。之后在同一页或首次启动的模型选择里点「Sous 云 → 使用 Sous 云的模型」，负责人和助手就通过网关用运维配置的模型，不用填密钥。

## 收件

用户在桌面给项目新建收件地址，得到一个 Webhook 地址和（配置了 `mail_domain` 时）一个收件邮箱，可以填进 GitHub、Sentry、飞书 / 钉钉机器人等服务。邮件服务商要把 `<mail_domain>` 的入站邮件 POST 到 `https://<域名>/in/mail`，并带上 `SOUS_CLOUD_MAIL_SECRET`：

- Postmark：入站 Webhook 地址写 `https://x:<密钥>@<域名>/in/mail`（HTTP Basic）。
- Mailgun：Route 的动作 `forward("https://<域名>/in/mail?key=<密钥>")`。
- SendGrid Inbound Parse：目标地址 `https://<域名>/in/mail?key=<密钥>`。
- 其他服务：发 JSON `{"from", "to", "subject", "text"}`，请求头 `X-Sous-Inbound-Secret: <密钥>`。

收到的内容立即用那台电脑的公钥加密，服务端只有密文，读不到内容。电脑开着时每分钟取一次，取走后从服务器删除；没取走的保留 `retention_days`（默认 30 天）。

## 额度和用量

- 每个账号每周 `free_weekly_tokens`（默认 200 万，输入加输出），周一 00:00（北京时间）重置；`-1` 表示不限量。
- 用完时网关回 402，桌面会显示「本周的 Sous 云免费额度……已用完，将于……重置」。每台设备每分钟最多 `requests_per_minute` 次请求，超出回 429。
- 每次请求的用量记在 `usage_events` 表（账号、设备、模型、token 数），可以直接用 `sqlite3 cloud.db` 查。还没有付费和充值。

## 数据、备份和删除

- 所有数据在 `data_dir/cloud.db`（SQLite WAL）。备份时停服务，复制 `cloud.db`、`cloud.db-wal`、`cloud.db-shm` 三个文件。只运行一个实例。
- 服务端只存令牌和验证码的 SHA-256 哈希、收件地址的哈希、设备公钥和密文。日志不记录令牌；`mail.mode: log` 会把验证码写进日志，只在开发时用。
- 用户在账号页可以退出任一设备（同时删除该设备的收件地址和暂存内容），也可以删除账号和全部数据，立即生效。

## 已知限制

- 额度在请求前检查，最后一次请求可能略超额度。
- 限流计数在进程内存里，重启后清零。
- 收件地址绑定到创建它的那台电脑；换电脑要重新建地址。退出登录后旧设备的密钥丢失，未取走的内容无法再解密。
- 收件邮件只保存纯文本正文，不保存附件。
