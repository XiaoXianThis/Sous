# Bot 驱动验证（ADR 0039）

本入口与 P3 执行助手的 [资格测试](qualification.md) 分开。P3 资格不是主管或负责人的资格。通过本页的离线检查不会登记任何外部组合。

## 离线检查

从 Core app 目录运行：

```sh
go test -race ./internal/botdriver ./internal/provider ./internal/guestwork ./internal/supervisor
```

- Codex ACP pin **2.10.0**；Codex CLI pin **0.171.0**。新安装明确安装两个精确版本；旧镜像的嵌套 launcher 只有版本匹配才可用。Guest 启动时分别检查 `codex --version` 和 ACP `initialize.agentInfo.version`。
- 双向私有 sideband 只接收带请求 ID 的方法；MCP `tools/list` 按本轮角色目录映射，`tools/call` 交回 Hub 侧作用域。不允许未列出的工具；空闲、取消及旧代次不得继续调用。助手的本地尾文没有发言通道。
- Codex 默认会额外打开审批推理，Sous 不依赖它做权限判断。仅私有 Sous MCP 桥直接转发，Hub 仍校验每次工具调用及其副作用。
- Hub 模型代理先在有效轮次的 `@model` 账本预留一次请求，再转发，且与内置驱动写相同的 `usage.recorded`。检查重启后预算累计、第 51 次零转发、按 bot 隔离、失效租约零请求和零用量。
- 当前 Claude 仅检测用户自装入口并以假可执行文件验版本，而不触碰真实安装或凭据。macOS arm64 的 Mach-O 不能在 Linux arm64 Guest 中执行；暂无宿主兜底、下载或分发。

## 实际 Guest 的本地 Responses canary

在 Apple Silicon macOS、CGO 开启，准备 P3 文档列出的三个固定运行时绝对路径（`MSB_PATH`、`MSB_LIBKRUNFW_PATH`、`SOUS_TEST_HELPER_IMAGE`），再运行：

```sh
SOUS_TEST_BOT_CODEX=offline go test -count=1 -p 1 -v ./internal/localrun -run '^TestLiveBotCodexGuest$'
```

该测试为主管和负责人各建一台无挂载、无外网的 Guest。在固定的 ACP/CLI 组合上，由本地脚本模型驱动真实 MCP 工具调用、核对当轮 ID 及回复计数。每一轮 Guest 会被销毁；续接由 Hub checkpoint 表达，不复用 CLI 会话。因此该 canary 没有用旧会话补做工具的路径。测试不挂载真实项目，不读取用户工作区或账号，不消耗上游请求。

桌面通过 `codex` 键注册，私有 `sous-sandbox bot-guest` 负责启动与销毁，每轮只接收 Hub checkpoint、当轮收件箱、环境及工具清单。Sideband 的模型与工具请求分别交给同轮租约的 `ProxyModel` 与 `Execute`；过期与迟到结果通过持久栅栏拒绝。合成测试并不替代完整资格：仍需在桌面隔离环境中验证真实效果及崩溃窗口去重、拒绝不重试、静默及尾文、在途取消和账本、硬隔离及额度。`GET /api/v1/bot-drivers` 只返回经审查后明确登记的精确组合，不列候选。

## 实际 Guest 的在途取消（离线）

沿用上述本地运行时路径，从 Core app 单独运行。原生 SDK 会缓存运行时后端，不在同一个测试进程切换运行时目录：

```sh
SOUS_TEST_BOT_CODEX=offline-stop go test -tags=sous_bot_live_test -count=1 -p 1 -v ./internal/localrun -run '^TestBotCodexGuestStopsOffline$'
```

主管和负责人各用一台临时无挂载、无外网的 Guest 和一个独立内存 Hub。真实 Codex 发起 Responses 流后，测试在宿主合成模型中发出首个 delta 并阻塞，再经 `Router.PostUser` 发送绑定当轮代次的 `stop`。模型和驱动都须收到 Hub 的停止原因；即使模型随后返回文本和本可发布的 `reply`，租约代理也必须返回 `409 turn_closed`。测试核对旧输入未结算、无工具调用、无草稿或最终发言，并核对当轮只有一笔 `@model` 预留和一条带原代次及 token 数的 `usage.recorded`。测试在停止前查到自己的 VM，在整个 Guest 运行结束后核对其对账记录已清理、运行时查无此 VM；不会触碰用户已有的 VM。上游 HTTP 请求为零。

## 实际 Guest 的提交后回执丢失（离线）

沿用上述本地运行时路径，在单独的测试进程运行：

```sh
SOUS_TEST_BOT_CODEX=offline-replay go test -tags=sous_bot_live_test -count=1 -p 1 -v ./internal/localrun -run '^TestBotCodexGuestReplaysCommittedReplyOffline$'
```

主管和负责人各用两台临时独立 Guest 和一个磁盘 SQLite Hub。本地合成模型让首台真实 Codex Guest 通过 MCP 发 `reply`。测试包装器等生产 `Execute` 提交并读到 `committed` 步骤与已链接回复，再扣住回执；只强制销毁该测试 VM，确认查无 VM 且 sideband 断开后，才停 Hub 并重开数据库。新 Guest 在原会话、轮号、代次和收件项上重发同一工具调用，随后在自己的模型请求中带回该工具结果。Hub 保留原 `EffectRef`、工具回执和回复链接，回复只发布一次，原收件项在续接完成后才结算。测试不加生产故障接口，不靠定时猜窗口，不触碰其他进程，不用真实上游。此证据覆盖已提交的 Hub 内回复，不代表其他副作用种类或中断窗口也已验证。

## ADR 0039 §7 / research §4：离线证据与缺口

| 资格项 | 已验证 | 尚未验证 |
|---|---|---|
| 读收件箱及权威 | 实机 `TestLiveBotCodexGuest` 两角色收到当轮 ID、CC 和历史夹带文本；合成 provider 核对 ID。`TestBotDriverCheckpointOrderingAndTrailingText` 验证 Hub 批次顺序、权威和话题隔离。 | 真实模型对多 ID、CC 和已关闭 ask 的判断。 |
| 仅经 MCP 调 Sous 工具 | 实机固定版本经实际 shim 取得精确工具清单并返回匹配回执；`TestExternalDriverAcceptsOnlyMCPRequestsAndIgnoresTail` 验证目录外请求被拒；`TestCodexQualificationUsesLeasedFixture` 用合成 ACP peer 串到两角色的真实 Hub 租约。 | 完整生产角色工具矩阵与真实模型。 |
| 遵守静默 | `TestBotDriverExecutorOwnsToolLimits` 验证 Hub 拒绝夹带正文的静默；`TestCodexTailProseDoesNotEnterConversation` 验证 Codex sideband 尾文不入会话。 | 真 Guest 上主动且正确选择 `stay_silent`。 |
| 被拒不重复 | `TestCodexRefusedCallDoesNotReenterHub` 在合成 ACP peer 上发同义 JSON 重试：首个拒绝入真实执行账本，重试不进入 Hub、不占工具步，不执行副作用；改参仍由 Hub 裁决。 | 真实模型是否自行克制；新的 Guest 可重放旧拒绝回执，仍不能由重放变成已授权执行。 |
| 取消及排空 | `TestBotCodexGuestStopsOffline` 验证两角色的真实 Guest 在 Responses 流进行时，经正常 Hub 停止入口退出并销毁；迟到文本及工具被拦，已发请求只计一次。`TestExternalDriverCancellationDrainsInflightTool` 合成验证在途工具的 sideband 排空。 | 实机在途工具取消，以及真实上游取消传播。 |
| 续接与隔离 | `TestBotCodexGuestReplaysCommittedReplyOffline` 在强制销毁第一台真实 Guest 后重开磁盘 Hub；新 Guest 从同一 claim 续接。实机用例无项目、只读或账户挂载，运行时禁外网并确认销毁。 | 主动越界探测、历史重写矩阵。 |
| 已处理 ID 不重做 | 上述实机恢复用例在回复提交后、回执返回前中断；新 Guest 收到原回执，链接回复只发布一次。`TestCodexCommittedEffectSurvivesLostReceiptAndReopen` 合成验证持久 intent 只执行一次；`TestBotDriverCheckpointOrderingAndTrailingText` 覆盖完成后重交同一 ID。 | 其他真实副作用种类及其余中断窗口。 |
| P4 跨驱动领取与结算 | [TestCollaborationClaimAndFinishDriverParity](../../internal/supervisor/bot-collaboration-driver_test.go) 在真实 Hub 领取和结算路径上比较内置与合成外部驱动：冻结队列摘要、资料权威和顺序、相同工具裁决及持久效果、收件回执及结算一致；外部尾文不发，内置普通回复不变。 | 这项不是实际 Codex 的协作资格，不覆盖实机在途取消、异常死亡或真实模型。 |
| 额度用尽停机 | `TestBotProxyLimitIsDurableAndLeavesInputUnprocessed` 验证轮级持久计量、拒绝第 51 次、其他 bot 不受影响；`TestBotDriverModelAndToolBudgetsAreIndependent` 验证两种额度互不占用。 | 真实服务商 402/429、pool 作用域和账单。 |

模型重试边界：429 可延长当前 Hub 进程内各 bot 共享的冷却，该状态不跨重启；已持久化的轮内等待跨重启，下一次请求未记账时先等剩余时间。`TestBotModelRetryRecoveryDoesNotReplayUnconfirmedFirstAdmission` 用内置及合成外部驱动验证：首次请求已记账但无结果确认时，重开磁盘库后原轮以 `model_unconfirmed` 停止，不再调用驱动或重发，也不能手动重试。这不是已结算模型请求之后丢失工具回执：`TestBotCodexGuestReplaysCommittedReplyOffline` 在合入栅栏后，仍用真实 Guest 和合成模型验证主管、负责人可重放已提交的 MCP `reply` 回执，且只发布一次。

`TestBotModelRetryGuestDeadlinePreservesObserved429` 用合成 Guest 寿命验证用户停止和授权变更优先。实际 Guest 的同一重试路径可在独立进程复现：

```sh
SOUS_TEST_BOT_CODEX=offline-rate-limit go test -tags=sous_bot_live_test -count=1 -p 1 -v ./internal/localrun -run '^TestBotCodexGuestPreserves429Offline$'
```

在集成基线 `13c2721` 上，由真实 Codex 启动请求，宿主仅向本机回环 HTTP fixture 发送一次 Responses 请求，收到 `429` 和 `Retry-After: 600`。测试只向 `BotGuest.Run` 传入更早的 15 秒 deadline；正常 Guest 回收路径执行，Hub 仍有时间结算，不改变生产的 5 分钟运行上下文和 6 分钟 VM TTL。主管、负责人各保留一笔原轮请求预留及用量；Hub 的原轮失败回执保留 `429 / rate_limited`，没有后续请求，也不标记重试耗尽，输入仍未结算。这里的 429 是 Hub 持久回执，不是发给已退出 Codex 的 HTTP 响应。未等待生产的 5 分钟，也未验证真实上游。

上述行为最初已在两种角色的真实 Guest 上通过。新增持久重试计划断言后，曾有两轮分别在镜像导入与 Go 链接阶段因磁盘空间不足中止，未进入断言。整合 `b31476d` 的定向复跑退出 0（包耗时 39.52 秒）：两角色均确认计划属于原轮、对应首笔 429，并且距写入至少 9 分钟，真实上游请求 0。仍未等待生产 Guest 的 5 分钟上下文到期。

## 精确组合与资格状态

| 驱动及可执行来源 | 模型来源 | 角色 | 证据及生产资格 |
|---|---|---|---|
| `codex`：Sous 固定 Linux arm64 helper 镜像，`@agentclientprotocol/codex-acp@2.10.0` + `@openai/codex@0.171.0` | `sous`：Hub 租约代理；测试用宿主合成模型 | `supervisor`（主管） | 实机离线 MCP、在途取消、提交后丢回执续接、429 到期；未做真实模型资格，未登记 |
| 同一镜像、ACP 和 CLI 精确版本 | `sous` | `lead`（负责人） | 同四类实机离线场景独立通过；未做真实模型资格，未登记 |
| Codex 其他版本、架构、宿主自装来源 | 任意 | 两角色 | 没有可继承资格；未登记 |
| Codex 同一固定版本 | `account` 等非 `sous` 来源 | 两角色 | 不是 Bot Guest 测试或启用路径；未登记 |
| `claude-code` 用户自装入口 | 未接入 | 两角色 | 只有安装发现和假可执行文件验证；无实际 Guest 或真实模型资格，未登记 |

实机使用 Apple Silicon macOS 上的 Microsandbox，固定 Linux arm64 helper 镜像 OCI 摘要为 `sha256:3a45cd13016deba083208f93c981d101ac1e57ad409b3d407ff8c19244183b32`。不把 P3 执行助手的来源或账户资格继承给 Bot；表中两条 Codex 证据不覆盖真实模型判断、真实服务商 402/429、共享模型额度及账单、实机主动静默、实机 P4 协作或其他副作用窗口。这里的实机、合成模型、持久 Hub 分层证据不能相互替代，不登记任何组合。

## 真实模型单次资格检查（有费用，需事先批准）

沿用上述三个运行时路径，在受控宿主环境注入 `SOUS_TEST_BOT_MODEL_API_KEY`，并设置 `SOUS_TEST_BOT_MODEL_PROVIDER`（`openai-responses`、`openai-chat` 或 `anthropic-messages`）、`SOUS_TEST_BOT_MODEL_BASE_URL`（HTTPS API 根地址，例如带 `/v1`）和 `SOUS_TEST_BOT_MODEL`。不要把密钥写入命令行、文件或日志；测试在启动任何子进程前从环境清空该变量，仅宿主侧 Hub 代理持有其值。只发送合成的收件箱和工具数据；不挂载项目或账号。

```sh
SOUS_TEST_BOT_CODEX=live go test -tags=sous_bot_live_test -count=1 -p 1 -v ./internal/localrun -run '^TestLiveBotCodexGuest$'
```

主管、负责人各只调用一次 Hub 单轮入口；失败即停，不重跑。两个角色共享 10 次上游请求硬上限：第 11 次在入账和转发前拒绝并判失败，HTTP 层另有相同硬闸。真实调用按服务商价格计费，10 次不是金额或 token 上限；运行前应确认模型费率及账户限额。测试输出各角色的账本前后值、实际请求数及输入／输出／缓存 token，要求相互吻合。本检查不会把任何组合加入白名单。
