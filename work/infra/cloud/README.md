# Sous 云服务部署

`sous cloud` 的容器部署：Sous 云服务（账号、桌面设备登录、模型网关、加密收件箱）加 Caddy 自动 HTTPS。运维说明见 [docs/guides/cloud-service.md](../../../docs/guides/cloud-service.md)，接口见 [docs/api/core-cloud-service.md](../../../docs/api/core-cloud-service.md)。

| 文件 | 用途 |
|---|---|
| `Dockerfile` | 多阶段构建 `sous`（构建上下文是 `apps/core`），运行 `sous cloud --config /etc/sous/cloud.yaml` |
| `Dockerfile.dockerignore` | 不把 `apps/core/.data`、`.env`、`bin`、`dist` 送进构建上下文 |
| `docker-compose.yml` | `cloud` + `caddy`，数据卷 `cloud-data`（SQLite）、`caddy-data`（证书） |
| `caddyfile` | `$SOUS_CLOUD_DOMAIN` 反代到 `cloud:8790`，长回答不超时 |
| `cloud.example.yaml` | 配置样例，只有占位符，没有密钥 |
| `env.example` | 需要的环境变量；复制成 `.env`（已被忽略，不提交） |

## 部署步骤

在一台有公网 IP 的 Linux 服务器上（需要 Docker 和 Compose 插件），在本目录运行：

1. 域名：把 `cloud.example.com`（换成你的）的 A/AAAA 记录指向服务器，放行 80 和 443 端口。
2. 收件邮箱（可选）：把 `in.example.com` 的 MX 记录指向你的邮件服务商（Postmark、Mailgun、SendGrid 等），在服务商后台把入站邮件转发到 `https://cloud.example.com/in/mail`，并带上共享密钥（请求头 `X-Sous-Inbound-Secret`、`?key=` 或 HTTP Basic 密码）。
3. 复制配置：`cloud.example.yaml` → `cloud.yaml`，`env.example` → `.env`，填上域名、SMTP、上游模型和共享密钥。
4. 启动：`docker compose up -d --build`。看日志：`docker compose logs -f cloud`，应看到 `sous cloud listening`。
5. 验证：浏览器打开 `https://cloud.example.com/login`，用邮箱验证码登录；在桌面 Sous 的「设置 → 账号与设备」里填这个地址并登录。

升级：`git pull` 后再 `docker compose up -d --build`。备份：停服务后备份 `cloud-data` 卷（`cloud.db*` 三个文件一起）。

本地试跑不需要容器：在 `apps/core` 里用 `mail.mode: log` 的配置运行 `go run ./cmd/sous cloud --config <cloud.yaml>`，登录验证码会打印在日志里。
