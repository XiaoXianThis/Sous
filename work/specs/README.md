# specs

Requirements, designs, and tasks: documents about work in progress.

## Rules

- One directory per spec: `work/specs/<slug>/`, with a kebab-case slug.
- Inside it, add `requirements.md`, `design.md`, and `tasks.md` as needed. This matches Kiro's spec layout.
- `tasks.md` lists tasks as checkboxes. The spec is done when every box is checked.
- When done, distill lasting conclusions into `docs/` and keep the spec as it is.
- TODOs and ideas that belong to no spec go to `backlog.md`.
- No subdirectories inside a spec directory.

## Specs

| spec | apps | status |
|---|---|---|
| [sous-mvp](sous-mvp/) | core, web | 设计评审中 |
| [agent-admin](agent-admin/) | core, web | 已实现，部分 agent 待实测 |
| [m5-workbench](m5-workbench/) | core, web | 已实现并验收（含真实模型），Linux 真机待验收 |
| [workbench-single-page](workbench-single-page/) | web | 已实现并验收（浏览器） |
| [multi-machine-sync](multi-machine-sync/) | core, web | 已实现并验收（浏览器） |
| [long-main-thread](long-main-thread/) | core, web | 已实现并验收（含真实模型） |
| [supervisor-memory](supervisor-memory/requirements.md) | core, web | 长期记忆改进规格，待评审 |
| [e2e-review-2026-11](e2e-review-2026-11/) | core, web | 已完成端到端测试（浏览器/CLI），修复任务待排期 |
| [flexible-workflow](flexible-workflow/) | core, web | 已实现并通过自动测试（含端到端），真实模型验收进行中 |
| [supervisor-loop](supervisor-loop/) | core, web | 已实现并通过自动测试（含端到端），真实 agent 实测 sous mcp 待做 |
| [modular-sous](modular-sous/discussion-results.md) | core, desktop, web | 模块化讨论结论、[架构图](modular-sous/architecture.md)、[技术设计](modular-sous/design.md)与[任务](modular-sous/tasks.md)；本机工作区及第一方 ACP 预览，完整发布未验收 |
| [desktop-out-of-box](desktop-out-of-box/requirements.md) | core, desktop, web | 整客户端开箱验收与[交付任务](desktop-out-of-box/tasks.md)；已被 autopilot-desktop 取代，不再单独推进 |
| [autopilot-desktop](autopilot-desktop/requirements.md) | core, desktop, web, site | 开箱即用的「项目负责人」：诊断、[方案](autopilot-desktop/design.md)、[话题与方案](autopilot-desktop/topics-and-plans.md)与[分期任务](autopilot-desktop/tasks.md)；P0/P1 主体、T1 和 Sous 云已实现并通过自动测试（含可选的真实 Guest 测试），发布验收、公证、云端部署、Windows/Intel 执行和手机访问待做 |
| [chat-topics](chat-topics/) | core, web | 已实现并通过自动测试和浏览器验收（mock 主管），真实模型验收待做 |
| [message-hygiene](message-hygiene/) | core, web | 诊断与方案待拍板（[plan](message-hygiene/plan.md)，统计 SQL 待在 hub 上跑） |
| [approval-friction](approval-friction/) | core | 已分批实施并自测，见[实施与16条对比](approval-friction/implementation.md)；medium/300额度仍按方案等待观测 |
| [notes-meetings-agent-chat](notes-meetings-agent-chat/) | core, web | 设计和执行说明完成，待实现（顺序：记事本 → 会议 → 直接对话） |
| [system-map](system-map/) | core, web | 已实现；工作台的“现场”视图（人、任务、机器的流转，Canvas2D 2.5D），模块状态在设置的“系统状态” |
| [sous-benchmark](sous-benchmark/requirements.md) | core | 主管 runner、严格判题和版本配对已实现；查看[持续更新成绩表](sous-benchmark/results.md) |
| [zero-trust](zero-trust/) | core, web | 已实现并通过 Go/浏览器端到端测试；文档、Vercel 实际部署、真机验收待做 |
| [alpha2-speed-and-unlock](alpha2-speed-and-unlock/) | core, web, desktop | 已实现并通过自动测试，发布与真机验收进行中 |
| [workstation-acp-helpers](workstation-acp-helpers/requirements.md) | core, web, desktop | 常驻工作机、选装 ACP 助手、审查后自动合并；已实现并验收（真实虚拟机，脚本模型），真实模型待用户可用的服务商实测 |
| [bot-chat](bot-chat/requirements.md) | core, web | 主管加每项目负责人的 bot 聊天：[设计](bot-chat/design.md)与[分工和任务](bot-chat/tasks.md)；进行中 |
| [bot-workspace](bot-workspace/requirements.md) | bot-workspace | 独立桌面应用已实现；Windows 安装版真模型核心流程及双端安装冒烟通过，双端首发尚未放行。见[分平台验收记录](bot-workspace/acceptance.md)与[放行条件](bot-workspace/tasks.md#放行方式) |
