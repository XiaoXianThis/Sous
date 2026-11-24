# 开箱即用的「项目负责人」：分期任务

> 依据[诊断与需求](requirements.md)、[方案设计](design.md)和[话题与方案](topics-and-plans.md)。每一期结束时都要能交给别人安装试用。D1–D7 已于 2026-11-23 拍板。

## 第 0 步 · 拍板
- [x] 确定 D1 到 D7（见 requirements 第 6 节）
- [x] 在 `docs/decisions/` 为 D1、D2、D3、D4、D5、D6 和话题方案系统新增记录；0027、0029、0030、0031 等旧记录标为被取代

## P0 · 体验止血：让已有能力在发行包里被用上（建议 2 周）
目标：发行包装好、配完模型，就能在 Apple Silicon 上交付一个依赖很少的小任务，聊天风格像负责人。

**安装和首次启动**
- [x] 发行包带上执行 Agent、`msb`、`libkrunfw` 和镜像（或者首次使用时下载），核对摘要；补上 GPL 源码说明
- [x] 欢迎页选模型：服务商预设、`/models` 列表、本机 Ollama 和 LM Studio 自动发现、测试工具调用、按类别给出错误原因、超时放宽到 60 秒
- [ ] 密钥存进钥匙串；推理强度改成下拉框；跟随系统代理（已做：推理强度下拉、跟随系统代理；未做：钥匙串，macOS 仍是 0600 私有文件）
- [x] (D4) 启动不再需要解锁，改用外壳注入的随机令牌；敏感操作才要 Touch ID
- [x] Hub 改用随机端口；日志落盘；「导出诊断」（端口按上次端口 → 8787 → 系统分配的空闲端口选择）

**负责人**
- [x] 用旧人设和简短规则替换 ACP 那一句话的系统提示，每轮注入当前看板
- [x] 补上 `stay_silent`、`notify`、`ask`、`task_list`、`task_status`、`task_result` 工具（`task_result` 并入 `task_status`）
- [x] 主对话可以调用 `task_execute`（指定项目）；去掉每轮只能派一次的限制，改成按消息加序号去重
- [x] 任务结束时写入 `trigger.fired` 唤醒负责人，按 20 秒批量处理
- [x] 连发消息合并：主输入框不再每条都开新话题；回合开始前聚合未读消息

**界面**
- [x] 任务卡片移进聊天时间线，原地更新，详情可以展开
- [x] 长回复折叠；工具调用和事件默认隐藏
- [ ] 原生通知、Dock 和托盘角标、真实未读数（已做：原生通知、Dock 角标、真实未读数；未做：托盘角标）
- [ ] 设置默认打开「模型」；隐藏机器、预设、现场；清理旧术语（以 `apps/web/src` 中旧术语出现 0 次为准，只允许出现在高级页）（已做：默认打开「模型」，机器、预设、现场移到「高级」；未做：旧术语清零）

**P0 验收**：requirements 第 4 节的路径 A，以及路径 B 的简化版（无外部依赖的仓库），在干净的 Mac 上跑通。

## P1 · 能干真活（建议 4 到 6 周）
目标：真实的 Node、Python、Go 仓库能装依赖、改代码、跑测试，在新分支上交付；可以多个助手并行。

**沙盒**
- [ ] (D2) 构建 sous-dev 镜像（预装 Codex CLI、codex-acp、OpenCode），固定摘要，提供国内下载镜像（已做：Debian 助手镜像带 Codex CLI，按清单摘要固定，可首次启动下载；未做：codex-acp、OpenCode、国内镜像）
- [x] (D2) 网络默认完全联网：放行公网，封锁宿主、局域网和云元数据；在所用的 Microsandbox 版本上实测，必要时升级版本
- [ ] (D2) 记录每个任务访问的域名和流量，单任务流量上限；「仅包源」「离线」两档作为项目选项
- [ ] 资源调到 4 vCPU、4 GiB、20 GiB；导入包含 `.git`；导入前做密钥扫描；每个项目一块依赖缓存盘（已做：资源、导入上限 8 MiB / 256 MiB / 20000 项；未做：导入 `.git`（现在排除，宿主按基线提交生成分支）、密钥扫描（只按文件名排除）、依赖缓存盘）
- [ ] 虚拟机内的模型代理端点，每个任务一个令牌，按任务记录用量和预算（已做：`127.0.0.1:18080` 端点经帧交给宿主，每次尝试最多 600 次请求；未做：每任务令牌（现为固定占位值）、按任务记录用量和预算）

**助手和交付**
- [x] (D3) 默认助手 Codex CLI：经 codex-acp 驱动，宿主生成配置（关闭内层沙盒和审批），核实适配器许可证（实现为 `codex exec --json` 直接驱动，不经 codex-acp，因此没有适配器许可证要核实）
- [x] (D3) 模型代理提供 `/v1/responses`，转换到 Chat Completions 和 Anthropic，含工具调用和流式事件
- [ ] (D3) 助手可选：OpenCode、自研轻量循环、用户自己登录的 Agent；扩展 benchmark，按模型比较完成率并给出推荐（已做：`lite` 轻量循环；未做：OpenCode、用户自己登录的 Agent、benchmark）
- [x] (D1) git 分支交付：用 bundle 取回、只写 `sous/*` 引用、一键合并、冲突交回负责人处理；非 git 项目一键应用并自动备份（没有用 bundle：宿主按审阅过的成果文件用私有索引生成提交；另有撤销）
- [ ] 助手提问 `ask_lead`，负责人用 `answer_helper` 回答
- [ ] 项目体检：加项目时自动生成项目档案，决定镜像和放行的包源
- [x] 授权不再绑定模型指纹

**调度和负责人**
- [ ] 工作池并发，槽位按机器配置计算；排队上限 50；任务依赖；每个任务的时间、重试和 token 预算（已做：工作池、槽位公式、排队 50、依赖、60 分钟、验收失败返工 1 次；未做：按任务可调的重试次数和 token 预算）
- [x] (D6) 第一方负责人改成常驻；回合中间吸收新消息，有副作用的调用先暂停
- [x] 为新路径打开长对话压缩和摘要；补上 `memory_save` 和 `schedule_*`

**P1 验收**：路径 B、C、D、E、F 全部跑通；20 个仓库的任务集零点击完成率达到 70% 或以上。

## P2 · 商用发布（建议 3 到 4 周，可以和 P1 后半段并行）
- [ ] Developer ID 签名、hardened runtime、虚拟化权限、公证，用 DMG 分发
- [ ] 应用内自动更新，更新前备份，迁移前预览，支持回滚
- [ ] 隐私页、数据去向说明、可选开启的崩溃报告、「删除所有数据」（已做：设置里的隐私和数据去向说明、导出诊断；未做：崩溃报告、删除所有数据）
- [ ] 成本可见：每个任务的用量和费用；每日上限
- [ ] Windows 和 Intel Mac：如实标明「只支持聊天」；评估本机沙盒方案并给出结论
- [ ] 用户文档和官网改写，只讲负责人、助手、项目三个概念
- [ ] 删除已退役的模块（配对、中继运行时、Node 执行、`legacyagent`）；文档中过时的描述改掉

**P2 验收**：找 5 个没接触过 Sous 的普通用户，在不看说明的情况下完成路径 A 和 B，并记录卡住的地方。

## P3 · 云端（D5：需要云端）
- [x] Sous 云账号：多种登录方式、设备列表、删除数据（代码和测试完成，真实部署未做）
- [ ] 模型网关：赠送额度、按量计费、OpenAI 兼容和 Responses 接口；欢迎页「登录即用」（已做：每周赠送额度和计量、Chat Completions 与 Responses、欢迎页 Sous 云卡片；未做：按量计费）
- [ ] 手机扫码绑定，端到端加密中继访问本机工作区
- [x] 收件箱云端暂存：每个项目一个收件邮箱和 Webhook，电脑关机时加密暂存
- [ ] 第二版：工作区「搬到云端」、云端助手（真实云验收）；不支持本机沙盒的电脑把任务派到云端
- [ ] 自建服务器的容器镜像和连接码（高级选项）（已做：`work/infra/cloud/` 的 Docker Compose，桌面可填自建地址；未做：连接码）
- [ ] 不支持本机沙盒的电脑把任务派到云端，按项目确认一次上传

## 话题与方案（见 [topics-and-plans.md](topics-and-plans.md)）
T1 可以在 P1 负责人常驻（D6）完成后开始；T3 依赖 P3 的收件箱云端暂存。

**T1 · 本机闭环**
- [x] 数据：`signals`、扩展 `topics`、`topic_links`、`plans`、`plan_topics`，任务加 `plan_id` 和 `kind`；对应事件和投影
- [ ] 收件箱：手动粘贴、拖入、转发，记事本一键发送；规则去重；负责人批量分拣，用助手模型；忽略列表保留 30 天（已做：粘贴、拖入、去重、批量分拣、30 天；未做：转发、记事本发送、分拣换用助手模型）
- [x] 外部内容不可信：分拣回合只给归类工具；来源链上有外部线索的任务首次执行前需要确认
- [x] 话题讨论区（会议线程改为 `topic`）：简报、看板卡、随时聊，沿用收件箱循环
- [x] 讨论中派调研、复现、原型任务，结果卡片贴回话题
- [x] 方案：固定栏目、出处校验、段落评论、通过 / 改一下 / 否决、版本差异；主对话中可以确认
- [x] 方案通过后拆任务：开发 → 验收（独立助手）→ 交付，按依赖调度
- [x] 项目页：话题、方案、任务、收件箱四个标签；主对话摘要和待确认卡片；方案通过、话题结束时写入项目记忆
- [ ] T1 验收：30 条真实反馈从分拣走到一个通过验收的分支，全程只做一次正式决定

**T2**
- [ ] GitHub Issues 和 PR 评论渠道
- [ ] 开会模式、按需召集专家顾问
- [ ] 关系图视图；后续方案；分拣规则学习

**T3**
- [ ] 邮件、Webhook、飞书、钉钉、企业微信渠道（依赖 Sous 云）
- [ ] 对外回复原反馈人，默认每次确认

## 实施记录（2026-11-24）

依据代码和测试核对，证据如下（`apps/core` 下 `go test`，`apps/web` 下 `vitest`）：

- 负责人（D6）：`internal/leadagent` 的 `TestBurstIsOneTurnWithOneReply`、`TestBurstWithASlowModelIsStillOneReply`、`TestStaySilentLeavesNoVisibleReply`、`TestMainThreadDispatchesSeveralTasks`、`TestProjectChatCannotDispatchToAnotherProject`、`TestTaskNewsWakesTheLead`、`TestAskPostsAQuestionCard`。
- 工作池和交付（D1）：`internal/autowork` 的 `TestExecuteDedupsAndChecksProjects`、`TestPoolRunsInParallelAndWakesTheLead`、`TestDependenciesAndConfirmation`、`TestDeliverBranchLeavesTheWorkTreeAlone`、`TestMergeConflictAborts`、`TestApplyToPlainFolderWithBackupAndUndo`、`TestUnsafeResultPathsAreRejected`、`TestRevocationAndCancellationFenceCompletion`。
- 真实环境（D2、D3）：`TestLiveHelperInRealGuest`（真实 Guest + Codex CLI + 真实模型，验收命令检查公网可达、宿主和局域网不可达、`.env` 和 `.pem` 未导入，分支生成、工作树不变）和 `TestLiveLeadDeliversFromOneMessage`（路径 B）；需要 `SOUS_TEST_LIVE_GUEST`、`SOUS_TEST_LIVE_CODEX`、`SOUS_TEST_LIVE_MODEL`、`SOUS_TEST_GUEST_AGENT`。协议转换：`internal/provider` 的 `TestResponsesRoundTripsToolCalls`、`TestChatCompletionsStreamAndPlain`。
- 模型接入：`internal/acpagent` 的 `TestModelPresetsShape`、`TestListModelsShapesAndSavedKey`、`TestLocalModelServersUsesInjectedAddresses`、`TestProbeModelCodes`、`TestModelClientProxyFromEnvironment`、`TestDesktopProfileHelperAndLAN`。
- 桌面外壳（D4）：`apps/desktop` 的 `TestManagedHubAutoLogin`、`TestAutoLoginLimit`、`TestChoosePort`、`TestLogRotation`、`TestProxyEnv`、`TestRedactLine`、`TestDiagnosticsZip`、`TestDesktopBridgeAllowsOnlyMainWorkspacePage`。
- 界面：`apps/web/src/components/autopilot.test.tsx`（选模型、合并与冲突、提问卡片、长回复折叠、简洁模式隐藏工具调用、未读数、默认打开「模型」）。
- Sous 云：`internal/cloudsvc` 的 `TestLoginCodeLimitsAndExpiry`、`TestDeviceGrantFlow`、`TestGatewayAuthQuotaAndMetering`、`TestInboxIsSealedToTheDevice`、`TestDeleteAccountPurgesEverything`、`TestGitHubLogin`。
- 决策记录：`docs/decisions/0034`、`0035`、`0036`；0004、0027、0029、0030、0031、0033 的状态行已更新。
- 没有做的验收：P0、P1、P2 验收路径未在干净的 Mac 上跑过；Developer ID 公证没有实际运行；Sous 云没有真实部署。
