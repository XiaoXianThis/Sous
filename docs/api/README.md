# api

Contracts between apps. This is the only source-level agreement apps share.

## Rules

- A contract may be prose or a machine-readable schema (`openapi.yaml`, `*.proto`, JSON Schema, ...). When a schema exists, the schema wins.
- Code generated from a schema lives in the app that uses it, not here.
- When a contract changes, update the provider and every consumer in the same task. Record breaking changes in `docs/decisions/`.
- Kebab-case file names, starting with the provider app's name, such as `server-http.yaml`. No subdirectories.

## Contracts

| contract | provider | consumers |
|---|---|---|
| [core-hub-http](core-hub-http.md) | core（独立本机或托管 Hub，同源直连） | web、desktop |
| [core-bot-chat](core-bot-chat.md) | core（启用 Bot 聊天的独立桌面 Hub） | web（独立桌面 WebUI） |
| [core-sandbox-cli](core-sandbox-cli.md) | core（sous-sandbox） | desktop |
| [core-desktop-auto-work](core-desktop-auto-work.md) | core（本机 Hub 的 `internal/autowork`：`/api/v1/auto-tasks`、助手任务的进程和 Guest 帧） | web、desktop、core（`sous-sandbox`、Guest 内的 `sous-execution-agent`） |
| [core-desktop-sandbox-dispatch](core-desktop-sandbox-dispatch.md) | core（独立本机 Hub） | web、desktop |
| [core-cloud-work](core-cloud-work.md) | core（独立云 Hub） | web、core（专用云 worker） |
| [core-cloud-capacity](core-cloud-capacity.md) | core（独立云 Hub） | core（容量控制器、托管 worker）、web |
| [core-external-mcp.md](core-external-mcp.md) | core（托管 Hub） | 外部 MCP 客户端、Web 授权页和撤销界面 |
| [core-topics-plans](core-topics-plans.md) | core（所有 Hub 的 `internal/plans`） | web |
| [core-cloud-service](core-cloud-service.md) | core（`sous cloud`） | core（本机 Hub 的 cloudlink）、web（经本机 Hub）、浏览器、邮件服务商和 Webhook 发送方 |

## 历史契约（已退役）

[中继](core-relay.md) · [加密信封](sous-envelope.md) · [大脑 RPC](core-brain-rpc.md) · [Hub ↔ Node](core-hub-node.md) · [daemon IPC](core-daemon-ipc.md)。这些协议不用于当前工作区。
