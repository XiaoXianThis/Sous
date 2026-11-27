# P4R：同任务返工与新候选

核对基线 `13c2721`。本规格补 [P3 §3.3](p3-plan.md#33-排队交付和冲突处理) 的生产入口，不改现有冲突跟进契约，也不覆盖 G 的同候选 `retry_review`。产品入口保持关闭；组件证据及验收缺口见下文。

## 准入边界

- 只接 Git `isolated_rw`、原 `dev` 执行已 `done`、agent `ended`，有匹配的排空/租约释放证据、无未结 prompt/interrupt 或在途发布/写回，副本 `retained`，原候选、checkpoint、产物、分支和原 ACP 会话可证明。只接当前仍开放的待办：`blocked` 且有可信审查记录明确要求修改，或所有者明确要求修改该当前候选。单纯模型失败、低置信、目标移动不推断为要求改动。无证据、授权漂移或任一精确针脚变动，拒绝；不接受已 merged/rejected/superseded、`conflict`、未证实写回或非 Git 候选。
- 发起者必须是任务所属项目的当前负责人，使用 Hub 认证的 bot/turn 权威，不接受 agent、peer 数据或请求体自报身份。要求明确的修改说明及其来源；所有者要求修改分支须引用同项目可信用户指令并绑定当前候选，不是扩大授权。每次准入、挂载/加载、发送、采集和发布都重查任务/项目、负责人现权限、原委派完整链及绝对期限、原 scope、目录身份/epoch、绑定和精确候选。修改不越出原 scope，不新建/续期委派、不延长原截止时间；修改说明是新意图，不自动接纳旧轮消息为指令。
- `kind=review` 永远只读，不经过返工入口，不产出候选。现有「交给负责人解决」仍建独立、可追溯的 `follows` 任务；旧授权失效时，独立跟进也必须另获有效授权。**同任务解冲突本轮不开放**：未来需把两侧可归属需求、用户最终要求、固定目标和正向独立审查绑定同 task 的新 rev；不能因为现有独立跟进有该逻辑就放开。
- 产品默认不开放。只允许验收过的精确组合（宿主/Guest runner、helper/adapter/CLI 版本、来源/执行绑定、原会话加载能力）；测试注入、离线跑通或既有 `Load` 资格不自动等于返工资格。组合未知、变更或原会话不可验证时拒绝，不用 `session_new` 代替、不回落到新任务。

## 写入契约与状态机

1. **接单事务。** 操作键 `(task_id, source_rev, source_candidate_version, lead_bot_id, turn_no, tool_step_key)` 唯一；另设任务级至多一个未终结返工。对规范化请求（含固定预期候选、修改说明和来源引用）存摘要。同键同摘要返回原 `intent_seq` 和当前状态，异摘要拒绝；不同键争抢同源候选只允许一次（失败或停机后不自动把同一源候选重新发起）。事务锁定源候选版本与原授权、排空版本、计划 `next_rev=source_rev+1`、可信观测的目标 OID；Git 针脚在拿宿主物理锁后仍须复核。接单即冻结源候选的普通入队/批准/重排/冲突跟进，旧审批不可消费；竞争动作先成交则返工拒绝。幂等补读不授权副作用。
2. **执行。** `accepted → preparing → running → publish_pending → review_pending → awaiting_approval`；`awaiting_approval` 表示返工已交给合并队列，不表示批准或合并。各阶段可停为 `blocked`（保留具体阶段及原因）。失败不恢复旧审批；未决外部效果须先对账，不释放互斥锁给另一返工。接单不是执行许可；调度 writer 按 `intent_seq` 唯一领取，在有效授权内拿新执行 lease，原 `task/agent/copy` 与会话身份不变，`runtime_epoch` 单调前进并栅栏旧结果。不要把 `ended` 伪装成 `interrupted`，也不要走 rev 1 首发。宿主在同一逻辑副本下分阶段准备固定基线：先保全可读旧 OID（不可变保留引用）、manifest、产物与 checkpoint，再暂存并校验新工作树；只有已落盘的准备证据、同代 lease 和 scope 对得上才挂载。激活新基线清当前 checkpoint 指针，旧 checkpoint 仍可按 seq 读。原会话只接受可验证的 `session/load`；prompt 键 `rework:<intent_seq>`，先意图再发送，结果未知不重发。返工阶段不能被旧 `done` 当成新一轮完成或被普通恢复扫描复活。
3. **发布。** 只有新执行排空、验收成功且产出实际变更才写 `(task_id,next_rev)` 的 `branch_intended`；无改动/验证失败收口，不造候选。该事务绑定新 checkpoint、manifest、祖先基线与旧/新 OID，同步结束执行并释放 lease；旧 rev、审查和旧产物不被覆盖。Git 在物理锁内复查权限、目录、目标和源 ref，通过持久意图以旧登记 OID CAS 自有分支；新 ref 观察证据和新候选入队同事务。历史产物定位按 `(task,rev)` 的已封存 checkpoint/transfer 身份，不读当前 agent epoch/incarnation 来猜旧文件。不得原地覆盖历史产物或用新 manifest 冒充旧 manifest。
4. **恢复和审批。** 准备中断：凭准备记录对账，未证明完成不挂载。prompt 已预约但结果不明：停止自动重发。`publish_pending` 要被启动扫描发现：若 ref 已是预期新 OID且树/manifest 等证据匹配，仅补一次观察/入队；旧 OID 或第三个 OID 无确证时收口，不重放 CAS、不回滚用户改动。已变更引用的观察可记事实，授权失效不能据此继续执行或写回。队列对新 rev 重新预检、验收（结果树改变则重验）和审查，先落新审查及精确批准 pin 才进入 `awaiting_approval`；须有本 rev 新的人类批准，旧政策允许自动合并也不例外。在无可信批准前，普通合并入口无权写回。`ManualReviewAfter` 目前专属目标移动重排，不改变其语义。目标在发布前漂移则停；发布后按既有 `ref_moved` 处理同 rev，仍不能沿用旧批准。

## I 交付验收清单

### 已验：未装配的组件基础

- **A1 `e927b75`**：Store 定向回归和 race 覆盖 SQLite 重开、幂等与竞争领取、针脚失效、旧代拒绝、领取回滚不留租约，以及新 rev 交给审批前拒绝旧 rev 审查。冻结查询已提供，不等于共享入口已拦截。
- **A2 `96bf656`**：独立准入和 runner 契约及其定向测试，未注册生产入口。注入式 runner 不是原 ACP 会话可在真实 Guest 中续接的证据。
- **A3 `2159d1a`**：旧证据保全、Git 发布与观察、按 rev 读取产物的组件与回归；激活前置检查在锁内核对旧代排空、ref 和新代准备收据。检查是只读的，不授予挂载权限。组件通过不等于已装配闭环。

### 待验证：I 在最终集成树验收

- [ ] 先独立验收 G 的 `retry_review`：同 task/rev/OID，仅重新审查，不挂载新工作树、不产生新候选；目标移动重排仍是同 rev，`resolve_conflict` 仍产生不同 task。此项不等返工资格。
- [ ] 返工保持关闭；在隔离 Hub 用真实 Git 和 scripted runner 验证：当前负责人在原授权下发起 → 冻结旧 rev → 同 task/agent/copy 进入新代 → 保全旧材料并发布 rev N+1 → 新审查 → 新人工批准 → 恰好一次写回。旧审批不可消费，原策略允许自动合并也不能绕过新批准。无权、漂移、失效、同任务冲突等请求拒绝。
- [ ] 在准备、prompt 预约、Git CAS 与观察之间注入停启：未证实准备不挂载；未知 prompt 不重发；已观察到预期新 ref 只补一次入队；旧/第三方 OID 不触发重放或回滚。记录最终树提交、测试范围和环境；scripted 结果与真实 Guest／签名桌面结果分别记账。

### 目前硬阻塞：真实 Guest 续接

F 核对固定 Guest SDK `v0.7.16`：专用 Guest 在创建时静态绑定旧工作树，现有接口不能为同一运行中的 Guest 更换挂载源。**新 Guest 只挂新工作树叶目录在挂载层可行，不代表会话可迁移。** 目前没有经过验证的、无需迁移凭据又能加载同一 ACP 会话及其原历史的导入路径。共享 Guest 的私有 staging 也尚未安全接通；不得扩大导出范围来绕过隔离。不得复制整个 home 或磁盘，不得回退 `session/new`，不得开放产品入口。

### 后续独立资格：每个精确组合单独放行

- 固定宿主/架构、Guest 镜像与 SDK、runner、helper/adapter/CLI 及会话存储格式版本；任一变化重新取证，不沿用普通 `Load` 资格。
- 实证 `session/load` 续接原 ACP 会话及原历史，而不只是返回相同 ID；若换 Guest，只允许经验证的最小会话数据导入，不迁移凭据。原委派、scope 和绝对期限不得改变。
- 实证旧进程与旧挂载已排空和栅栏，新代只获得新叶、同范围的挂载权限；旧树和第三方工作树不得变成新代可写路径。
- 用该组合在真实 Guest 做停启：旧代迟到无效，准备/加载中断可对账，未知 prompt 不重发，发布恢复与新审批满足上面的闭环。未全部通过维持关闭；这不阻塞同候选重审交付。

## 实施分工

每组只写自己的文件；先用新文件与定向测试并行，跨组接线由 I 串行合入。路径以下均相对 `apps/core/`。遇需改其他组的文件先报告；只在接到实施简报后开工。

- [ ] **A1 / Store 账本与争抢** — `internal/store/bot-rework*.go` 及 Store 迁移登记；接管 `bot-agents-copy.go`、`bot-agents-session.go` 的新代约束。先交付 intent DTO、CAS/幂等语义、状态和冻结查询给 A2/A3/I。断言重放、异参、不同键并发、过期待办、旧代、审批/跟进互斥、重启期间原审批不可消费；旧 rev 与事件仍可查询。若需触及 G 在改的 `bot-delivery-action.go` 或队列审批文件，出接口由 I 接线，不并行编辑。
- [ ] **A2 / 负责人准入与运行** — `internal/autowork/{bot-rework*,bot-work.go,scheduler*.go}`、`internal/hub/{bot-agent-rework*,bot-agent-launch.go,bot-agent-runtime.go,bot-agent-recovery*.go}`。依赖 A1 的准入/领取 DTO；先并行写权限与 runner 故障用例。断言只读 review、伪造或转发指令、他项目/越 scope、期限不变、无排空证据/会话不匹配均不启动；正例同 task/agent/copy/ACP 会话、较高 epoch、一条新 prompt；旧进程迟到和不明 prompt 不执行第二次。
- [ ] **A3 / 副本保全、产物与分支发布** — `internal/localrun/*rework*.go`、`internal/hub/{bot-rework-publish*,bot-agent-commit.go,bot-agent-result.go}`、`internal/autowork/{delivery.go,merge-host.go}`。与 A2 先锁定准备/挂载证据输入，接受 A1 的 rev/意图契约；不得互改 runtime。实 Git 测同分支 CAS、第三方移动拒绝、私有副本准备中断、保留引用使旧提交经 reflog 无关仍可读、旧 manifest 按旧 rev 可查；在 CAS 后回执前杀进程，重启只补一次，旧/第三 OID 路径不写 ref。
- [ ] **I / 产品接线、复验与资格门禁** — 独占 supervisor 工具/轮权威路由、Hub assembly、共享 merge/action/approval 文件（先接 G 的同版本重审，再接冻结/新审批）、`cmd/sous/*rework*test.go`。A1–A3 的包级断言先跑绿；再用隔离 Hub、真实 Git 与 scripted runner/Guest 验证一条闭环：受阻候选 → 负责人新意图 → **同任务** rev N+1 → 新审批 → 一次写回；对照 G 仍是同 rev，同任务解冲突仍拒绝，原 `resolve_conflict` 仍产生不同 task。覆盖原策略开自动合并也必须等批准、旧 pin 被拒、新 pin 一次性消费。最终只有精确组合通过原会话加载、失联栅栏、发布恢复、端到端权限及审批验收才可单独启用；未验组合保持关闭。全量与 race 只在最终树统一跑；fixture 通过不记作真实 Guest 或签名验收。
