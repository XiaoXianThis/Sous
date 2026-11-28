# decisions

Architecture decision records: what was decided, why, and which options were rejected.

## Rules

- File names are `NNNN-slug.md`, numbered from `0001`, such as `0001-use-postgres.md`.
- Start from a copy of `0000-template.md`.
- Never delete a record or rewrite its decision. When a decision is reversed, add a new record and set the old one's status to "Superseded by NNNN".
- No subdirectories.

## Records

这些记录保留当时的决策和状态。旧机器接入、大脑与中继（包括 0030、0031 和 0033 中的配对运行时）以及兼容主管已退役；现行入口和信任边界见[工作区文档](../README.md#选择工作区)。独立发布签名和更新仍然支持。

| record | title | status |
|---|---|---|
| [0001](0001-super-agent-architecture.md) | 参考 Super-agent 的常驻架构，用 Go 自研 | Accepted |
| [0002](0002-hub-thinks-node-acts.md) | Hub 只动脑，Node 才动手 | Superseded by 0030 |
| [0003](0003-apps-split.md) | 拆成 core、web、desktop 三个 app | Accepted |
| [0004](0004-acp-for-sub-agents.md) | 子 agent 统一走 ACP | Partly superseded by 0036（本机助手不走 ACP） |
| [0005](0005-permission-modes.md) | 三档权限模式，加一条底线 | Accepted |
| [0006](0006-inspector-instead-of-budget.md) | 不设花费上限，由巡检 agent 监督 | Accepted |
| [0007](0007-storage-and-models.md) | 存储用 SQLite，模型多协议、默认 DeepSeek | Accepted |
| [0008](0008-manual-update-unsigned.md) | 手动更新，不做代码签名 | Accepted（不做代码签名被 0026 取代） |
| [0009](0009-deliver-by-pull-request.md) | 代码任务以 PR 交付，sous 永不合并主分支 | Superseded by 0022 |
| [0010](0010-policy-is-a-safety-net.md) | 权限策略是安全网，执行隔离放到第二期 | Accepted |
| [0011](0011-supervisor-owns-tasks.md) | 第一期由主管自己维护任务，不单独设置 extractor | Accepted；任务归属被 0038 修改（归派发它的 bot） |
| [0012](0012-remote-agent-admin.md) | 从页面远程管理机器上的 agent，只跑内置的命令和文件 | Accepted |
| [0013](0013-personas.md) | 人员就是岗位档案，不是有记忆的拟人员工 | Superseded by 0024（岗位改成预设） |
| [0014](0014-server-role-and-ops-tasks.md) | 服务器作为机器接入，部署和维护走运维任务 | Accepted（部署触发被 0022 取代） |
| [0015](0015-project-shells-and-hardening.md) | 页面上的项目终端，以及配套的安全收紧 | Accepted |
| [0016](0016-models-configured-on-the-page.md) | 模型在页面上配置，存在 Hub 的数据库里 | Accepted（存放位置被 0030 修改） |
| [0017](0017-web-search-and-fetch.md) | 主管可以联网：web_search 和 web_fetch | Accepted |
| [0018](0018-phone-liquid-glass.md) | 手机端按原生 App 做：WebView 行为 + Liquid Glass 外观 | Accepted |
| [0019](0019-auto-approval-layers.md) | 自动审批分层：确定性规则、审批 agent、硬上限 | Accepted |
| [0020](0020-long-thread-context.md) | 长对话的上下文：分段、结构化摘要、查回原文 | Accepted |
| [0021](0021-mcp-servers.md) | 主管支持 MCP：页面上管理，agent 只能提议、用户批准 | Accepted |
| [0022](0022-flexible-not-preset.md) | 灵活优先：去掉固定流程，交给主管判断 | Accepted（第 1 条被 0028、0038 修改；第 2 条顾问被 0038 取代） |
| [0023](0023-ai-decides-most.md) | AI 代理用户决定大多数事项 | Accepted（“验收默认由 AI 判断”被 0024 取代） |
| [0024](0024-presets-machine-agents-and-a-lighter-supervisor.md) | 预设、每台电脑的 agent，以及更顺手的主管 | Accepted；第 1 条调用上限、第 3 条对 bot 的部分被 0038 修改 |
| [0025](0025-supervisor-loop.md) | 主管的闭环：任务进展叫醒主管、结构化结果、子 agent 能问能报、路由只是偏好 | Accepted；叫醒对象和 ask/report 被 0038 推广到所有 bot |
| [0026](0026-self-signed-darwin-releases.md) | 发布的 macOS 二进制用自签名证书签名 | Accepted（发布的信任根被 0030 修改） |
| [0027](0027-chat-topics.md) | 对话按话题整理：一份上下文，按话题分轮和显示 | Partly superseded by 0034 |
| [0028](0028-direct-agent-chat.md) | 用户可以在项目对话里直接和子 agent 对话 | Accepted；被 0038 推广为子 agent 线程 |
| [0029](0029-meetings.md) | 会议：在独立上下文里讨论，散会后把纪要交回对话 | Partly superseded by 0034、0038（会议改成协作会话） |
| [0030](0030-zero-trust-relay.md) | 零信任：服务器只当盲中继，Node 只认用户的签名 | Superseded（已退役）；启动解锁另被 0036 取代 |
| [0031](0031-decentralized-brain.md) | 去中心化的大脑：用户指定机器、租约选主、不做第二道防线 | Superseded（已退役）；主管运行方式见 0036 |
| [0032](0032-summary-budget-and-archive.md) | 摘要的预算：过期待办丢弃，旧决定和偏好归档到长期记忆 | Accepted |
| [0033](0033-device-passkeys-and-device-keys.md) | 每台设备用自己的 Passkey 解锁；不支持 PRF 的设备用设备密钥 | Superseded（已退役）；桌面启动解锁见 0036 |
| [0034](0034-topics-and-plans.md) | 话题与方案：外部线索进收件箱，话题有自己的讨论区，方案由用户通过一次 | Accepted；归属从唯一负责人改为各项目负责人（0038） |
| [0035](0035-sous-cloud-service.md) | Sous 云服务：账号、设备登录、模型网关和加密收件箱 | Accepted |
| [0036](0036-autopilot-desktop.md) | 开箱即用的桌面负责人：分支交付、联网助手、免解锁和常驻负责人 | Accepted；D2 的一次性虚拟机、D3 的固定 Codex 和手动合并由 0037 取代；D6 单一负责人由 0038 取代 |
| [0037](0037-workstation-acp-helpers.md) | 常驻工作机、选装的 ACP 助手和审查后自动合并 | Accepted；同项目串行和每项目一份副本由 0038 改为每 agent 一份副本加合并队列 |
| [0038](0038-bots-and-chat.md) | Bot 和聊天：一个主管、每个项目一个负责人、各自带子 agent 团队 | Accepted；第 1 条的运行时限制由 0039 替代 |
| [0039](0039-bot-runtime-drivers.md) | Bot 运行时可替换：Hub 持有契约，驱动只做一轮决策 | Accepted |
| [0040](0040-pin-manual-merge-approval.md) | P3 人工合并审批绑定预览 | Accepted |
