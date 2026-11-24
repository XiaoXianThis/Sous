# guides

How-to guides for people: setting up a development environment, using, deploying, troubleshooting.

## Rules

- Only steps that work today. Update them when they change.
- Commands for a single app belong in its `AGENTS.md`. Guides cover flows across apps or for end users.
- Give both Windows and macOS/Linux commands when they differ.
- Kebab-case file names, no subdirectories.

## Guides

| guide | for |
|---|---|
| [deploy.md](deploy.md) | 现行部署入口、独立 CLI 签名更新与发布（另附旧中继部署记录） |
| [macos-signing-and-permissions.md](macos-signing-and-permissions.md) | macOS：固定代码签名身份、发布签名与文件访问授权 |
| [supervisor-benchmark.md](supervisor-benchmark.md) | 主管能力、编排差与版本升级的自动评测和读分 |
| [local-workspace.md](local-workspace.md) | 在桌面版或命令行使用独立本机工作区；负责人和高级 ACP 主管 |
| [desktop-auto-work.md](desktop-auto-work.md) | Apple Silicon 桌面：负责人派助手干活，联网安全环境、分支交付、合并和撤销，真实环境测试 |
| [models.md](models.md) | 选择模型：服务商预设、本机 Ollama 和 LM Studio、Sous 云、测试错误码、助手模型和 Codex 协议转换 |
| [local-sandbox.md](local-sandbox.md) | Apple Silicon 上手动运行命令的 Microsandbox 预览（断网）、工作台待授权派发、审阅写回和故障恢复 |
| [hosted-workspace.md](hosted-workspace.md) | 独立单所有者云工作区部署预览、HTTPS、Passkey 初始化及持久存储 |
| [ec2-worker.md](ec2-worker.md) | EC2 按需 worker 的独立驱动、镜像、权限、对账与真实云验收 |
| [external-mcp.md](external-mcp.md) | 已注册外部 MCP 客户端的托管项目授权、草稿和撤销 |
| [cloud-service.md](cloud-service.md) | Sous 云服务（`sous cloud`）的部署、桌面连接、收件、额度和数据删除 |

## 历史指南（已退役）

- [0.3 中继部署与旧版迁移](deploy.md#历史参考03-中继部署已退役)
- [旧版机器接入与常驻服务](connect-machine.md)
