# architecture

How the system is built: what each app is responsible for, how apps relate, data flow, deployment.

## Rules

- Describe the current state only. History and trade-offs go to `docs/decisions/`.
- One topic per document, kebab-case file names, such as `overview.md` or `data-flow.md`.
- No subdirectories.
- Prefer Mermaid diagrams inside Markdown, so agents can read, edit, and diff them.

## 当前状态：Apple Silicon 桌面

桌面外壳拉起一个本机 Hub，WebView 同源载入工作台。负责人「Sous」常驻在 Hub 进程里；助手任务由 `autowork` 的工作池调度，每个任务一台 Microsandbox 虚拟机。决策见 [0036](../decisions/0036-autopilot-desktop.md)。

```mermaid
flowchart LR
  U[WebUI 工作台] <-- "HTTP / WebSocket（同源，回环）" --> H[本机 Hub]
  D[桌面外壳] -- "继承管道：免解锁授权、项目授权" --> H
  H <--> L["负责人 Sous（常驻，supervisor lead 模式）"]
  L -- "task_execute / merge / discard" --> P["autowork 工作池（并发槽位，排队 ≤ 50）"]
  P -- "trigger.fired 唤醒" --> L
  P -- "每个任务一个进程" --> S[sous-sandbox auto-agent]
  S -- "Microsandbox，公网放行，宿主/局域网/元数据封锁" --> G["Guest 虚拟机：sous-execution-agent + Codex CLI"]
  G -- "127.0.0.1:18080 的请求作为 http 帧" --> S
  S -- "帧经 stdout/stdin" --> P
  P -- "Responses/Chat 转换，带用户密钥" --> M[(模型服务或 Sous 云网关)]
  P -- "私有索引生成提交，只新建 refs/heads/sous/*" --> R[(项目 git 仓库)]
  H -. "可选：cloudlink 登录、收件箱" .-> C[(Sous 云)]
```

- **数据**：Hub 的事件日志和 SQLite 在 `SOUS_HOME` 下；助手成果在 `SOUS_HOME/auto-results/`，非 git 项目的备份在 `SOUS_HOME/backups/`。
- **边界**：虚拟机里只有项目快照（不含 `.git`、密钥类文件和依赖目录），没有模型密钥和上游地址；模型请求只能是 `/v1/responses`、`/v1/chat/completions`、`/v1/models`，每次尝试最多 600 次。宿主上的 git 操作关闭钩子和用户配置。
- **其他平台**：Windows 桌面、Intel Mac 和浏览器里的 `sous hub` 没有工作池和虚拟机，负责人只能聊天、管理项目和记忆。

## Documents

- [本机工作区](../guides/local-workspace.md)：桌面和 CLI 共用独立本机 Hub，负责人常驻其中。
- [Bot 聊天与子 agent](bot-chat.md)：桌面开关、会话和授权，以及 P3 的能力准入、执行与交付边界。
- [桌面自动工作](../guides/desktop-auto-work.md)：助手的安全环境、限额和分支交付。
- [独立托管工作区](../guides/hosted-workspace.md)：单所有者 HTTPS 源站，独立存储；可选专用云工作机，不接入个人电脑。
- [Hub API](../api/core-hub-http.md) 与[助手任务接口](../api/core-desktop-auto-work.md)：两种工作区均同源直连。
- [Sous 云服务](../guides/cloud-service.md)：账号、设备登录、模型网关和收件箱，不保存对话和项目。

## 历史参考

以下保留旧工作台、兼容主管或配对运行时的设计，不是当前部署说明。

- [工作台](workbench.md) · [现场](dispatch.md) · [系统状态](system-map.md)
- [兼容主管的上下文](supervisor-context.md) · [旧中继的信任模型](trust.md)
