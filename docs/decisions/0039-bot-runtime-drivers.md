# 0039 Bot 运行时可替换：Hub 持有契约，驱动只做一轮决策

- Status: Proposed
- Date: 2026-11-26

## Context

用户希望主管和每个负责人背后的 agent 可以单独选：内置 sous agent、Codex、Claude Code 等，内置的也只是其中一种实现。0038 第 1 条只让子 agent 用 ACP，core-plan D1 规定主管和负责人「不回退到 ACP 旧循环」，两条都要改。

调研见 [bot-runtime/research.md](../../work/specs/bot-runtime/research.md)，要点：

- 现在主管和所有负责人共用一个 Provider，没有按 bot 选驱动的分支；一轮的输入、工具执行、去重、取消和续接都写在内置循环里（research §1、§2）。
- 外部 agent 都自带历史和原生工具。没有一个在已验收的条件下能做到「只留 Sous 的 MCP 工具」；外部 CLI 内部的模型调用次数 Sous 管不到；P3 模型代理不记每个 bot 的用量（research §3、§6）。
- 两个与驱动无关的现有缺口：P2 的 steer/stop 没有接到正在跑的模型流上；P3 的 `PrepareAgentPrompt`/`PrepareAgentInterrupt` 没找到生产调用方（research §1）。

## Decision

1. **编排归 Hub，驱动只管一轮怎么想。** Hub 负责领取收件箱、去重、权威标注、权限判定、工具执行、回执、额度、取消和续接；驱动拿到一轮的输入，决定说什么、调哪个工具。换驱动不改变任何权限和去重规则。
2. **一份契约，四个接口面。** 按 research §2 拆：
   - 输入：`InboxItem[]`（带消息 ID、seq、ref、Hub 给的 actor/authority）加 `EnvironmentSnapshot`（带 revision）。领取记录 `TurnClaim` 留在 Hub，不交给驱动。
   - 工具：Hub 的 `ToolCatalog` 按角色给出工具表，`ToolExecutor` 统一执行。silent-only、ask 次数、同一调用上限、每轮 50 次调用都在执行器里计，不在驱动里。
   - 结果：驱动交回 `TurnResult`，Hub 的 `FinishTurn` 落盘。驱动的尾部文字不自动发出：只有 `reply`/`send` 工具算发言，其余算沉默。
   - 控制：取消用 Hub 的代次栅栏，晚到的旧结果一律丢弃；续接以 Hub checkpoint 为准，驱动的 session 只是缓存，丢了就按 checkpoint 重建。
   - 内置驱动的既有最终答复是兼容路径，仅限 builtin，不属于驱动契约。
3. **内置 sous agent 是第一个驱动，也是默认。** 先把它原样搬到契约后面，行为不变，用现有 E2E 加契约级测试证明。开箱只配模型这一点不变。
4. **外部驱动跑在无项目挂载的 Guest 里。** 它的原生 shell 和改文件工具只能碰空沙盒；真正改项目仍然由子 agent 在副本里完成并经合并队列。所以「严格只留 MCP」不是硬门槛，「无挂载、无宿主访问」才是，由资格测试证明。
5. **外部驱动的模型调用必须经过 Sous 的模型代理。** 代理按 bot、按轮计请求数和 token，写进与内置相同的用量记录；超过每轮上限就截断这一轮。做不到的驱动不开放。
6. **上下文以 Hub 为准。** 外部 session 在会话分段边界（0020）和 P4 改写历史时轮换；去重只看 Hub 的持久 claim、receipt 和 effect，不看 CLI 是否记得。
7. **只开放通过资格测试的精确组合。** 组合是（驱动、版本、模型来源、角色）。资格清单按 research §4：读懂收件箱契约、只通过 MCP 调 Sous 工具、遵守沉默、被拒不重试、能被取消、续接和隔离、已处理 ID 不重做、额度用尽停机。没通过的组合不出现在选项里。
8. **接入顺序。**
   - 第一个外部驱动：Codex ACP。可复用现有 ACP 登记和 Guest pin，许可可分发。先把 Codex CLI 版本精确 pin 住。
   - 第二个：goose（Apache-2.0）。必须用 `_meta.enabledExtensions` 加 `envKeys` 注入 Sous MCP，不准把 shim token 写成内联 env（会落进它的会话库）。
   - Claude Code：不随 Sous 分发；只在用户自己安装、用自己的凭据时作为外部驱动，并且先确认许可和订阅凭据的使用条款。确认前不做。
   - Pi（MIT）：模型工具层能只留 MCP，但没有第一方 ACP，Node 版本高于 Guest，MCP 结果丢 `_meta` 会破坏回执匹配。三点有解再评估，不在本期。
9. **先修与驱动无关的缺口。** steer/stop 要真正取消正在跑的模型流；P3 送达三档要么接上生产调用，要么在界面和文档里如实标出未支持的档。这两项在抽契约之前做完。

## Alternatives

- **整个换成 Claude Code 或 Codex，不留内置。** 编排层的问题一个也不会消失，还多了每轮的耗时、费用和账号绑定；离线、开箱即用做不到。
- **让外部 agent 自带编排（自己记收件箱、自己判权限）。** 权限模型会随驱动变松，去重依赖 CLI 记忆，崩溃后无法证明没有重复执行。
- **先接 Pi 或 goose 再接 Codex。** Codex 已有 ACP 登记和 Guest 路径，代价最小；另外两个各有一项硬缺口。

## Consequences

- 替代 0038 第 1 条中「只有子 agent 用 ACP 助手」的部分，以及 core-plan D1「不回退到 ACP 旧循环」。0038 其余条款不变。
- P4 排在契约之后，契约要能表达 research §5 的语义：有效期、supersedes、合并键、三级优先、分层回执、待答链期限。
- 外部驱动比内置慢、贵，额度要按 bot 计；P5.1 benchmark 两臂都要有每个 bot 的用量记录，这要第 5 条先落地。
- 外部组合的资格会随版本漂移，升级版本要重跑资格测试。
