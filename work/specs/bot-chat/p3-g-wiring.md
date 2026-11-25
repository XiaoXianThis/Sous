# P3 G 道接线表

各道交来的真实代码名和装配要求，G 照此在 hub 接线。规则以 [p3-plan.md](p3-plan.md)「实现期间的拍板」为准，这里只记签名和顺序。

## E：消息、送达和权威

- `Router.Agents = &botchat.AgentMessaging{Ledger, Authorize, Modes}`
  - `Ledger func(*store.Writer) botchat.AgentLedger`：用调用方已有的 writer，不开第二个。生产适配器（store.Writer → AgentLedger）由 E 在 A v1.1 交付后写，在真实 SQLite 上测试；G 只负责装配。
  - 人工合并审批：E 的 botchat 审批类型直接从 A ㉒ 的 `store.ManualMergeApproval` 构造，不另存一份；actor 由落盘事件推导，不由调用方填写。
  - `Authorize func(context.Context, *store.Writer, store.AgentRef, botchat.AgentAction) (time.Time, error)`：交叉核验当前任务、副本、目录、委派链、策略；prompt 还要核对 C 保留的资源；返回实际授权期限。
  - `Modes func(store.AgentRef, store.DeliveryMode) bool`：来自已验证的能力档位（D 的 `SessionProfile`）。
- `(*botchat.Router) PrepareAgentPrompt(ctx, b botchat.AgentBinding, key string) (botchat.PreparedAgentPrompt, fresh bool, error)`
- `(*botchat.Router) PrepareAgentInterrupt(ctx, b) (botchat.AgentInterruptIntent, fresh bool, error)`
- `(*botchat.Router) FinishAgentInterrupt(ctx, in botchat.AgentInterruptIntent, drained bool) error`
- `(*botchat.Router) ObserveAgentTurn(ctx, b, turnNo int64, o botchat.AgentTurnObservation) error`（由 `AgentMCP.ObserveTurn` 内部调用）
- `PostUser(ctx, conversationID string, req botchat.UserMessage) (botchat.PostedMessage, error)` 不变。
- `botwork.AgentMCP{Router, Binding}`，`Binding = {AgentID, RuntimeEpoch, SessionIncarnation}`，只从父连接取，不取 Guest 帧字段。
  - `Call(ctx, turnNo int64, call guestwork.GuestCall) guestwork.MCPOutput`
  - `Confirm(ctx, p botwork.PendingAgentMCP, proof guestwork.MCPReceipt) error`
  - `ObserveTurn(ctx, turnNo int64, promptID uint64, result guestwork.TurnOutput) error`：已读由本轮 `normal_end` + `acp_response` 证据 + `end_turn` + 未取消决定，没有单独的 processed 参数。
- P3 lead→agent 工具门控：`botchat.P3ToolNames()`（steer、stop、order_delivery）、`botchat.P3ToolAllowed(role, mode, name, enabled, profile AgentToolProfile{HelperID,Version,Source})`、`P3ToolSpecs(...)`、`ParseP3Tool(...)`。G 要改三处：`internal/supervisor/bot-loop.go` 的 `botSpecs`（P2 集合 ∪ 有门控的 P3 集合）、`internal/leadagent/tools.go` 的 Specs/handler 过滤（如果最终在那里注册工具）、`cmd/sous/bot-wiring.go` 的 `resolveControl`（门控打开后接受 lead→agent）。P3 工具不进 P2 allowlist。
- 合并排序工具 `order_delivery`：handler 为 `botwork.OrderDeliveryHandler(authorize OrderDeliveryAuthority)`，spec 和解析用 B 的 `OrderDeliveryToolSpec` / `DecodeOrderDeliveryArgs`，在同一个 writer 里调 `PlanDeliveryOrder` → `WriteDeliveryProjection`。它属于 P3 集合，由 `P3ToolAllowed` 统一门控：要求 lead/chat、`SOUS_BOT_AGENTS` 打开，不要求 SessionProfile（队列本身和适配器无关）。G 只按 P3 集合注册一次。界面中文名「排合并顺序」。
  - 发布：`botchat.P3ToolSpecs(role, mode, enabled, profile, botchat.ToolSpec(autowork.OrderDeliveryToolSpec()))`，第 5 个可选参数只在装了 handler 时传，按名去重一次。
  - 分发：先 `P3ToolAllowed`，再用 B 的 `DecodeOrderDeliveryArgs`；不走 P2 或通用控制解析。
- `leadagent.BotToolOptions.AgentQuestions = 同一个 Router`；HTTP 把 `ErrAskAnswered` 映射为 409 `ask_already_answered`。
- 生产账本：`AgentMessaging.Ledger = botchat.NewAgentLedger`（签名 `func(w *store.Writer) AgentLedger`，复用当前 writer）。`Authorize` 和 `Modes` 仍由 G 注入，分别来自可信授权和已验证的能力档位。
- 回执（⑱）：只有带 `report.reply_to_id` 的报告才会调用 `RecordAgentReplyReference` 推进回执，普通的 report、ask 不算。`ConfirmAgentMCP` 只认原来那次调用的元组和 native claim；不能因为 owner 后来变了，就否定已经发生的观察。
- MCP 返回：在实际序列化回复之前调 `botwork.AgentMCP.CheckReturn`。只有能证明没尝试写帧、而且还持有原来的映射时，才调 `w.ReleaseAgentMCPDelivery(..., Reason: "not_dispatched")`。
- 叫停（㉑）：撤销原 delegation 的同一个 writer 里，关闭还没到期的 ask，并追加一次 todo remove，`reason_code: stopped`。已经到期的照旧按 expired 处理。
- 人工审批读取（㉒）：`botchat.ReadManualMergeApproval(w, id)` 只读 A 的 ActorUser 事件投影，映射确切的 pins、At 和 ConsumedBy。B 有自己的 native 读取和消费路径，可以选用这个读取映射。
- P3 工具分发：`botwork.NewP3Dispatcher(botwork.P3DispatcherOptions{Router, Enabled func() bool, Permissions func(ctx, store.Bot) (botchat.BotPerms, error)}) botwork.P3Dispatcher`。
  - 类型：`func(ctx, *store.Writer, supervisor.BotTurnContext, supervisor.BotStepKey, provider.ToolCall, botwork.P3DispatchPhase) (supervisor.BotToolOutcome, error)`。phase 有 `P3Check`、`P3Execute`、`P3Replay` 三种。
  - Check 可以传零值 StepKey，Execute 和 Replay 要传真实的步骤键。G 只做转发，P2 不改。
  - 授权：P3 专用的 policy gate 在 E 这边，steer 和 stop 仍以 `AgentMessaging.Authorize` 做实时事实校验。排序沿用项目已有的委派和排序权限，走 B 的 decoder、check、execute，绝不调用 StageMerge。
- 首条 prompt：`(*botchat.Router).PrepareAgentLaunchPrompt(ctx, b botchat.AgentBinding, brief string) (botchat.PreparedAgentPrompt, fresh bool, error)`。
  - 返回的 `PreparedAgentPrompt.Text` 是封签后的完整文本。每个 agent 的 key 和 kind 都固定为 `launch`，查询用 A 的 `AgentPromptByKey`。允许空的批次。
  - 只有 fresh 为真时才发送完整文本。
  - 普通的 `PrepareAgentPrompt` 和 F 的恢复路径都不变。
- 默认送达档：GET 和 POST 共用 `botchat.DefaultAgentDelivery(modes []string) string`，优先 piggyback，其次 queue，都没有就返回空。实际可用的档位从 `(*botchat.AgentMessaging).DeliveryModes(a store.AgentRef) []string` 读。
- P3 开发库要重建：hash 已经移出 request_id，旧的开发 hash 不做迁移。只影响开着 `SOUS_BOT_AGENTS` 的开发库。

## 与 D 帧的装配顺序

1. prompt：用 `BeginBound` 在发帧前把 wire `prompt_id` 关联到持久 turn；只有 `fresh=true` 才发，重试 key 不二次发送。
2. `mcp_call`：校验属于当前 prompt；回成功结果前存 `PendingAgentMCP{TurnNo, PromptID, CallID, RequestID}`。
3. `mcp_returned`：三个 ID 都相同且 `evidence=acp_tool_result` 才调 `Confirm`，只推进到已送达。
4. 已读：已送达，且该轮 `outcome=normal_end` + `end_turn` + 未取消；或 agent 用 inbox `ack_ids` 显式确认已送达的 ID。
5. `turn_end` 的 `normal_end` / `cancel_drained` / `not_accepted` 分开处理；没帧或关联错误按不确定处理，不能当作未发出。
6. 中断：先按本轮 `turn_end` 调 `ObserveTurn` 落库，再用关联的 `control_result{drained:true}` 调 `FinishAgentInterrupt` 解除 fence。分 goroutine 处理时也要保持这个提交顺序。drain 不明确就不启动新 prompt。
7. 阻塞 ask 断线：只取消 RPC，答复保留原 ID 等下一个 prompt；槽位不由 E 释放，由 C 在可证暂停、可重拿时决定。
8. 未接线时保持 nil，走 P2 行为，不恢复旧 Node 转发。
9. 回结果前复核：父连接最终写出 `mcp_result` 前，在 C/G 自己的串行边界里调 E 的 `AgentMCP.CheckReturn(ctx, turnNo)`，复核实时绑定、活跃 prompt、委派和授权；如果叫停已经先提交，就拒绝写出已有结果。`mcp_returned` 是已发生的事实，只做观察，不能用授权复核把叫停之前真实返回的结果抹掉。
    `CheckReturn` 在实际 Reply 之前拒绝，且有原请求映射时，调 A 的 `ReleaseAgentMCPDelivery` 写 `not_dispatched`，释放这批 claim；已提交的 report/ask 副作用保留。transport 丢失不能用它来猜，按不确定处理。
10. 叫停关闭 ask 时，待办事件带 `reason_code=stopped`（A ㉑），界面显示「已叫停」。

## F：恢复和子线程摘要

- `autowork.RecoverAgent(ctx, journal AgentRecoveryJournal, hooks AgentRecoveryHooks, i AgentInterruption)`；C 的 `RecoveryAdmission` / `AgentRecoveryDispatchHooks` 和启动时 `reconcileStartupAnchors` 已接，按 agent 串行调用。
- `supervisor.(*Supervisor).RefreshAgentSummary(ctx, agentID, source AgentSummarySource, budget AgentSummaryBudget)`
  - budget：C 的 `Service.AgentSummaryBudget(compactor store.PoolBinding, label string) AgentSummaryQuota`，compactor 传压缩模型实际所属的池。
  - source：**G 负责实现** `AgentSummarySource.AgentSummaryFacts(ctx, store.AgentRef, afterSeq int64, limit int) (AgentSummaryBatch, error)`，从 store 读同 agent、同项目、同子会话的 P3 事件和消息，跨项目或归属不符的不返回。
- 幂等解析共用 E 的 `botchat.ParseAgentMCPCall(call guestwork.GuestCall) (AgentMCPCall, error)`。
- 会话丢失回执走 A ㉓：新建之前独立提交旧 incarnation 的 read/replied 标注，保留原状态、时间和回复 ID；新建失败也不回滚标注，不标 delivered-only 或新 incarnation。首次启动锚（A ⑬，incarnation 0→1）不是丢失会话，不做标注。
- F 的回归用真实 scheduler、事件日志及 SQLite；宿主退出与 checkpoint 证据、Guest 和队列是测试夹具。G 负责生产接线和完整恢复快照装配。
- 恢复 prompt：`autowork.SealRecoveryPrompt(w *store.Writer, opened store.AgentRef, in store.ResumeIntent, p RecoveryPrompt) (intent store.PromptIntent, fresh bool, err error)`。
  - Kind 为 `recovery`，Key 为 `recovery:<agentID>:<interruptionSeq>`，IntentHash 是 resume hash 与实际 `RecoveryPrompt` 的 JSON 封装的 SHA-256；底层复用 A 的 `Writer.BeginAgentPrompt`。
  - 同 key 同意图返回原轮，`fresh=false`；意图漂移拒绝。只有 writer 已提交且 `fresh=true` 才能走最终发送门禁，不以重读得到的 intent 补发。
  - load/reattach 要求 `Strategy=load` 且代次不变；brief 只准 `opened.SessionIncarnation = in.SessionIncarnation + 1`，包括明确 unsupported 后的 fallback。
  - 用 `InterruptionSeq` 在同一 writer 核对持久 ResumeIntent 的原运行代次、原 incarnation、顺序一致的 InputIDs、SummarySeq 和 IntentHash；首次封存要求该 intent 仍是 `intended` 且 version 匹配，并核对实际已打开的 ACP 绑定。
- 恢复收件箱：`autowork.ReadRecoveryInbox(ctx context.Context, w *store.Writer, i AgentInterruption, limit int) (RecoveryInbox, error)`，在核对副作用之后、新建或 load 之前调用。
  - `Pending` 用 A 的 `Writer.PendingAgentDeliveries(agentID, "", limit+1)`，`PreviouslyRead` 按同 agent、同子会话和旧 incarnation 的实际路由查询，不把历史当作重放授权。
  - 两组各返回最早的有界首批（limit 1–64，无 cursor），`MorePending`、`MoreRead` 分别标记截断；不得把截断首批当完整快照。
  - 只返回路由和回执元数据，不读正文；选中的消息重新授权后，用 `Writer.ResolveMessage(conversationID, messageID)` 在原子会话里取正文。

### 恢复 hook 装配（G 按此接）

1. C：`RecoveryAdmission{Interruption{Ref,Seq}, Lease, Copy, ThrottleEpoch}`。`reserve(ctx, w, lease, seq)` 在同一个 writer 里做围栏和资格，`authorize(ctx, w, admission)` 重新核对授权，`bind(admission)` 把五个 F hook 和 writer 内的 `BlockRecovery(ctx, w, interruption, reason)` 合在一起。内部类型由 C 的 integration seam 注册，Hub 不复制 scheduler。
2. B → `Inspect/Reconcile`：用持久的 copy ID、epoch、lease，可信的 `localrun.AgentCopySpec{Home,Project,Agent,Source,SourceIdentity,TargetRef,BaseOID,Mode}` 和 `AgentCopyBaseline{PhysicalKey,TargetRef,BaseOID,ManifestDigest}`。先 fence 再 resume，核对实际 checkpoint 的 seq、manifest、paths，对不上就按 uncertain 处理。
3. D → `Open`：从 Ref 的 HelperID、AdapterVersion、池 pin 和原 ACP ID 构造 `guestwork.StartSession{Helper,Version,Run,LoadSessionID}`。收到匹配的 Ready 后调 `CheckRecoveryLoadReady(originalID, ready)`，只有明确返回 unsupported 才退回新建。
4. `Continue`：用实际打开后的 `AgentRef`、原 `ResumeIntent` 和 `RecoveryPrompt` 调 `SealRecoveryPrompt`；提交后只在 `fresh=true` 时经 C 的发送门禁发帧，后续交 E/D 核验 ACP 处理证据。
5. `MarkSessionLost`：退回新建之前，用原 agent、epoch、incarnation 和 intent 调 A 的 `MarkRecoverySessionLost`，先把标注落库。不能依赖换代成功时 store 的自动副作用，因为换代失败时它不会执行。生产入口由 G 写，现在没有独立的 E 入口。
6. 摘要：budget 传压缩模型实际所属的可信 Source/SourceRef/BindingRevision（有 PoolID 时用同一个 pin），不传子 agent 的池。source 按 agent、conversation、project、task 读最旧的一页，同一水位上的未结束 ask 也要返回。

## C：调度、叫停和最终发送门禁

- `Service.Run(ctx)`：在 P2/P3 分支前统一调用 `FenceAgentVerifications(ctx)`；失败则两条路径都不派发，包括 P3 未安装时。P3 还需 fence 旧运行并核对中断锚点。可选 `AgentRuntime.StartupReady func()` 只在 fence 均成功且锚点核对 writer 提交后、首次派发前调用一次；它在事务外运行，必须立即返回。G1 用该信号启动 merge/queue maintenance，不用 `Ready`（额度设置读也会调用 `Ready`）。
- 叫停：`AgentStopRuntime{CancelPrompt, DrainAgent, StopAgent}`（`internal/autowork/scheduler-stop.go`），由 G 接 B/D 的真实进程和 VM。OS/VM drain 证据必须匹配任务、agent、租约、运行代次和 `SessionIncarnation`（未建立会话才为 0）。G1 在 `Stop.Settle` 先结清 prompt，再把同代次的 host proof 交给 A 的 `RetireStoppedAgentInterrupt`；旧代次仍用 `ReconcileAgentInterrupt`。OS/VM exit 不能写成 ACP `drained`。只有结清且证据匹配，C 才释放租约。
- 最终发送门禁：`CheckAgentEffect` / `WithAgentEffect(ctx, log, kind, ref, leaseID, authorize func(*store.Writer) error, apply func() error)`。prompt、MCP 返回、写回三处都要接在实际发送点。
- MCP 返回顺序：父连接按 agent 串行，结果已准备、`PendingAgentMCP` 已保存、异步等待都结束后：
  1. 调 `AgentMCP.CheckReturn(ctx, turnNo)`（它自己开 writer，不能嵌套在 `WithAgentEffect` 里）；
  2. 再用 `WithAgentEffect(..., AgentMCPReturn, ...)` 包住实际的 `SessionPeer.Reply(MCPResult)`；
  3. 确定没发出且有原映射时调 `ReleaseAgentMCPDelivery`；尝试过写帧但结果不明的，不当作未发送。
  不能把通过检查的结果放进另一个未经检查的发送队列。
- 等额度：`workquota.Pool.Observe`、`Choose`。续跑只用原池 pin、原运行代次、已存在的 ACP 会话，不进 F 的恢复，不换池。
- 摘要：`Service.AgentSummaryBudget(compactor, label).TryAgentSummary(ctx, agent, run)`。
- 树验收：`Service.WithAgentVerificationSlot(ctx, run func() error) error` 只占一个与 P2/P3 共用的本机槽，不占 quota pool、bot 位或项目执行排他。调用方在 `StartupReady` 之后、writer 外调用；等槽时可取消，不持锁。runner 已排空才可正常返回或返回普通错误，归还槽会唤醒调度。如无法证明排空，回调返回或包装 `autowork.ErrAgentVerificationDrainUnproven`：当前 Service 保留该本机槽，不能重用；重启后必须先 fence 旧验证 runner，再开始派发。
- 首次启动落锚（⑬）：`claimAgent` 的同一个领取 writer 内，Hub 的 `sealAgentLaunch` 依次调用 `PutCopyLease(reserved)`、`PutAgent(starting, 空 ACP ID, incarnation 0)`、`SealAgentLaunch(agentID, ownerEpoch)`。`PutAgent` 持久化 `HelperID`、`AdapterVersion` 和已领取 lease 的 `Pool`（`PoolID`、`BindingRevision`、source/slot）；提交后才挂载副本。恢复与额度续跑都读这组 pin。
- 会话丢失（㉓）：在 C 的 `MarkRecoverySessionLost` 聚合 hook 里用独立的 `eventlog.Log.Write` 调 A 的接口，在尝试新建会话之前提交。
- 无改动完成：`(*Service).FinishAgentWorkNoChanges(ctx, w, lease store.ResourceLease, result *guestwork.Result, evidence AgentNoChangesEvidence) error`，`AgentNoChangesEvidence{CheckpointSeq int64; Drain AgentDrainEvidence}`。
  - 可写副本要用真实的最终 checkpoint 和 baseline 对比；只读委派可以没有 checkpoint。两种都要有匹配的 OS/VM drain 证据。
  - 对比发现漂移时，记为 blocked，原因 `unreported_changes`，然后正常提交；不返回错误，否则会触发回滚。
  - `blocked_work` 待办按 A 段接口，在任务状态转换的同一个 writer 里更新。
- 等额度暂停的证据：`AgentRuntime.QuotaReceipt(ctx, w, evidenceID) (AgentQuotaQuiesceReceipt, error)` 由 G1 接 B 的同会话静止回执；`AgentQuotaQuiesceReceipt{ID, TaskID, AgentID, LeaseID string; RuntimeEpoch, SessionIncarnation, Seq int64}`。D 的 `ControlOutput.Drained` 不证明副本停止写入；整 UID drain 会杀原会话，两者都不算这类回执。
  - `PauseAgentForQuota` 在同一个 writer 核对任务、agent、lease、运行代次、incarnation 和回执 ID；同一 incarnation 的 `Seq` 必须比上次大。只有上一轮已结清且上述检查通过，才记 `waiting_quota` 和释放租约。B 的回执适配未接入时，只有 `ObserveAgentThrottle` 冷却额度池，保留原租约，不宣称已安全暂停。
  - 冷却结束后只由同一个 scheduler 重新领取原会话。`AgentClaim` 带 `QuotaPauseSeq` 与绑定旧回执和新 lease 的 `QuotaContinueKey`；`Seal` 必须在领取 writer 内用这个 key 落所对应的 `PromptIntent`。无匹配记录则回滚，不发帧。
- 额度池设置：`ReadQuotaPoolViews(ctx, tx, inspect, ready)` 在调用方读事务内计算公开投影，`WriteQuotaPoolLimit(w, poolID, configVersion, limit)` 在调用方 writer 内做 CAS。池上限 `1–64`，默认复用 P2 的助手并行槽数；bot 上限仍为 `10`。不修改绑定或冷却。

## B：本机 runner 子命令（sous-sandbox）

| 子命令 | 入参 | 输出 |
|---|---|---|
| `agent-protocol` | 无 | stdout `{version:1}` |
| `agent-pin` | source、source-identity、project、agent、target-ref、base-oid、copy-mode | stdout 封存的 baseline JSON |
| `agent-session` | 同 `agent-pin`，加 output、verify | stdin/stdout 只走 v1 NDJSON；宿主侧 output 写 `copy-ready.json` / `copy-result.json` |
| `agent-checkpoint` | physical-key、base-manifest | stdout 宿主 checkpoint JSON |
| `agent-fence` | 同 `agent-pin` | 无业务 stdout；失败码写 stderr，exit 1 |
| `agent-verify` | `--physical-key --expected-tree --target-oid --task --project --candidate-rev --queue-version --workspace-db` 加工作机定位参数；父进程保持 stdin 管道打开，不写数据 | 证明已排空后 stdout 一条宿主回执；子命令 exit 0 不代表验收命令通过，要看 `exit_code` |
| `agent-verify-fence` | 工作机定位参数；可选 `--project --copy --physical-key` 三项齐传，只排空指定尝试；省略则做启动排空 | 无业务 stdout；证据不明时 exit 1 |

版本不认识时，先写固定的 `protocol_error` 再关闭。G 先调 `agent-protocol` 核对版本，再用其他子命令。

- 首次和恢复的 `agent-session` 都必须传 `--physical-key`；Git 副本另传 `--target-ref --base-oid`。
- runner 在开 VM 前重查一次，持物理锁准备副本时再查一次。漂移时 Go 侧返回 `localrun.ErrAgentCopyPinDrift`（用 `errors.Is` 判断）；CLI 退出码 1，stderr 以 `agent_copy_pin_drift:` 开头，不发 `copy-ready`，也不启动 Guest 会话。G 把它当作副本漂移处理（停下并交人工），不重试。
- `agent-pin` 不锁 Git，可以在持久化前用已知 key/OID 重新探测；DB 和 Git 无法原子提交，消费时的重查才是最终的门。

### B：副本、合并队列和写回（最终报告）

- pin：`localrun.ResolveAgentCopyPin(ctx, AgentCopySpec) (AgentCopyBaseline, error)`，只读探测，ManifestDigest 为空，非 Git 的 ref/OID 也为空。C/G 在 copy/launch intent 里固化可信源身份和这组 pin；恢复按原 receipt，不因目标前进重置旧副本。
- 队列：`NewMergeQueue(db, host)`。
  - db 实现 `ReadMergeQueue`（`DeliveryQueueFromStore` 加同一次可信读里的 CopyLease，补人工审批）、`ReplayDeliveryOrder`、`WriteMergeQueue`（在 writer 里把 project、expected、change 和同项目在线收件人交给 `WriteDeliveryProjection`）。
  - host 实现 `Lock/Preflight/Review/WithApplyAuthority/Apply/Observe`，传 grant 目录、runtimeHome/physicalKey/plain、已登记的前任分支 OID、宿主 artifact/backup 目录、准确的 target/result/resultTree、paths、review seq/policy 和三个门。
- 自动写回授权：`(*BotBridge).WithBotMergeAuthority(ctx, e DeliveryEntry, p PreparedDelivery, review DeliveryReview, apply func() error) error`，自开授权 writer，`apply` 里不能再嵌套事件 writer；`ManualApprovalID` 非空直接 `ErrDenied`。
- 用调用方 writer 的：`WriteCandidateIntent` 的 put、`WriteDeliveryProjection`、E 的 `OrderDeliveryHandler`；`DecodeOrderDeliveryArgs`、`PlanDeliveryOrder` 无副作用。自建 writer 的入口：`CallOrderDelivery`、`RunNext`、`RecoverProject`。重启先 `RecoverProject`，uncertain 不重放。
- checkpoint（⑰）：结果提交 writer 用实际报告采样 `RecordCheckpoint` 取 seq，在 `WriteCandidateIntent` 的 put 回调里赋给 `MergeCandidate.SourceCheckpointSeq` 再 `PutMergeCandidate(c, expectedVersion)`；不事后查 latest，不混用两个 digest。
- 写回通知（⑲）：路径相对、排序、去重、截断 100，PathCount 为截断前数量；立即不确定 `Reason=writeback_not_confirmed`，恢复时只知可能受影响 `Reason=recovery_evidence_incomplete`。
- 人工写回授权（㉒）：`(*BotBridge).WithManualMergeAuthority(ctx, e DeliveryEntry, p PreparedDelivery, review DeliveryReview, mergeEntryID string, apply func() error) error`。G 持物理锁，传可信的合并条目 ID 和真实的审批 pin。回调里不能嵌套 writer。有人工入队时，绝不回落到自动路径。消费结果或写回效果不确定时，按已提交的 intent 观察，不重放。目标 ref 已移动，直接返回 `ErrDeliveryMoved`；候选、树或审批对不上，停在 `needs_review`。
- 候选绑定（⑰）：`autowork.WriteStoreCandidateIntent(w *store.Writer, e DeliveryEntry, source store.Checkpoint) (DeliveryEntry, error)`。sample 用 `CollectReport` 同一次返回的可信结果。在同一个 writer 里先调 `RecordCheckpoint` 取 seq，把 seq 填回 sample，再调这个方法。只有提交之后才能发布分支。
- 分支发布：`(*BotBridge).PublishAgentGitCandidate(ctx, e DeliveryEntry, opts StoreMergeHostOptions) error`。用于 Finish 之后、job 已 Done 的 Git 候选；`PublishGitCandidate` 只是 CAS 原语，G 不直接调。内部持物理锁，在短 writer 里重读 exact branch intent 和持久 predecessor，沿用 Done job 的 `StageDelivery/OpExecute` 规则、C 的 `AgentWriteback` 叫停和归属围栏，以及 live 目录和物理身份。它不授予自动合并，也不改恢复观察接口。
- 结果目录迁移通知：G1 在核对原 runner 的 drain 后原子迁移成果并同步目录，才提交候选和任务完成。G1 将可信 transfer/checkpoint 解析器装入 `BotBridgeOptions.ResolveAgentResult func(context.Context, DeliveryEntry) (guestwork.Result, error)`；B 用已提交候选调用，不在 writer 中开文件，也不保存 worker 提供的目录路径。完成事务对有改动的成果发 `bot.team.changed`（`reason=artifact_ready`，绑定任务 ID，不含宿主路径）；网页重读现有按任务 ID 的成果接口。解析不到匹配回执时不返回文件。
- 合并宿主：`autowork.NewStoreMergeHost(bridge *autowork.BotBridge, opts autowork.StoreMergeHostOptions) autowork.DeliveryBackend`。
  - opts 字段：
    - `RuntimeHome string`；
    - `LockDelivery func(ctx, runtimeHome, key string, plain bool) (func(), error)`；
    - `Artifacts func(ctx, autowork.DeliveryEntry) (guestwork.Result, error)`；
    - `BackupDir func(ctx, autowork.DeliveryEntry) (string, error)`：只用于非 Git 项目，按 task 和 revision 固定为绝对路径；
    - `RunVerify func(context.Context, autowork.AgentVerifyRequest) (localrun.AgentVerifyReceipt, error)`：G1 装配 `service.AgentVerificationRunner(databasePath)`，用 Hub 实际 workspace DB 的绝对路径，不从 `SOUS_HOME` 猜。`AgentVerifyRequest{TaskID, ProjectID, PhysicalKey, TargetOID, TreeOID string; Revision, Version int64}` 只标识已持久化的任务、候选和队列尝试，不承载命令或超时。
  - grant 和策略由 B 从 Store 查，并记录 Review seq。G 不填任何门禁 flag、回执或策略值。
  - Git 合并必须指向显式的本地分支；`HEAD`、空 Git ref、非 `refs/heads/` 的 ref 和候选分支命名空间都不能进入预检或写回。只有无 Git 钉、绑定 `serial_rw` 副本的普通目录成果允许空 ref。旧 detached 成果的候选分支保留及终态排空不授予合并权。
- agent 任务授权：`(*BotBridge).AuthorizeAgentJob(ctx context.Context, w *store.Writer, taskID string, action botchat.AgentAction) (AgentJobAuthority, error)`，返回 Directory、Identity、Epoch、ExpiresAt 和当前 Agent。另有 AgentJobLaunch 和 AgentJobRecover 两个入口。`authorizeJob` 用 E 的 `botchat.ScopeWithin(liveLeaf, initialScope)` 校验不可变上限，授权用实时 leaf；steer 的提议仍由 E 对实时 leaf 校验，不能恢复已移除的范围。
- detached 哨兵：`localrun.AgentCopyDetachedTarget = "HEAD"` 仅用于识别旧记录，不能 pin、启动、写回或审批。`ResolveInitialAgentCopyPin` / `ResolveAgentCopyPin` 遇到实际 detached checkout 或传入此值时返回 `localrun.ErrAgentDetachedHead`，不返回可用 pin；只读和可写委派相同。G 用 `errors.Is(err, localrun.ErrAgentDetachedHead)` 在 copy intent 前阻塞为 `detached_head`。终态 fence 仍按旧回执核对，不要求有效目录授权或当前分支。
- 标记 agent 任务：`BotBridgeOptions.MarkAgentWork func(w *store.Writer, taskID, helperID string) (bool, error)`。在 BotAutoWorkAssigned 之后，用同一个 writer 调用；G 判定合格才 mark。hook 为空或在 P2 下行为不变，返回错误就回滚。
- 预期树验收：只有结果树等于已封存源树才可用原验收结果。结果树不同且策略要求验收时，先运行 `agent-verify`；策略未配置命令时不额外运行验收，仍须通过成果来源、硬规则、审查和写回授权检查。
  - runner 只读当前 workspace DB，匹配已提交的任务、候选版本、物理 key、目标 OID 和预期树意图，取已授权并持久化的 `job.Verify` 及当前 `Bot.PermVersion`；使用现有验收策略的 10 分钟上限。CLI 不收命令、超时、目录或权限参数。只检出预期树，不读原工作区的脏文件；不能完整检出就不发回执。不安装或启动 Guest driver、agent，不提供模型或助手凭据。
  - `localrun.AgentVerifyReceipt{Binding AgentVerifyBinding; ExitCode int}`，JSON `{ "binding": { "tree_oid", "policy_version", "command_sha256", "timeout_ms" }, "exit_code" }`。宿主核对绑定及当前策略后记录验收结果，审查记录引用它；最终写回 writer 再核对。非零验收结果停在候选 `blocked`，同事务发负责人 `needs_user` 待办，`code=reason=verify_failed`，不自动重试。缺失或不匹配的回执、策略漂移和超时均 fail closed；待办 `code=reason=verify_unproven`，不创建新的写回意图。目标 OID 已移动则仍走 `target_moved`。
  - 在当前 `reviewing` 版本上先持久化 `task.merge_verification_started`，收到且确认匹配回执后写 `task.merge_verification_finished`，不改 MergeCandidate schema。重启先排空，再 `RecoverProject`：一个开始标记无结果时可重跑一次；两次仍无结果则阻塞并通知。已经记录的失败不重跑；已记录的成功仅能重用于同候选、同目标、同预期树、同策略。已有 `apply_intended` 只观察，绝不重放写回。
  - B 通过 C 的 `WithAgentVerificationSlot` 占一个本机槽位，不占额度池或 bot 位。同项目队列和物理项目锁在验收期间等待。异常退出后先用 `agent-verify-fence` 核对原 Guest boot、封住迟到执行并做整 UID 排空；未证实则返回 `ErrAgentVerificationDrainUnproven`，保留槽。C 的 `Service.Run` 在 P2/P3 共同的调度启动门调用 `(*Service).FenceAgentVerifications(ctx context.Context) error`；未证实不开放派发，G1 不重复调用。
- drain 回执和 fence：`(*AgentWorkspace).Drain(ctx context.Context) error`；`(Workstation).FenceAgentWorkspace(ctx context.Context, spec AgentCopySpec, expected AgentCopyBaseline) error`。CLI 的 `agent-fence` 不再需要 `--source`、`--source-identity`，改用 project、agent、mode、physical key、ref、OID、base manifest，再加上持久化的宿主身份来验证。需要连接时只 Connect 原 Guest，核实 boot ID 后排空整 UID，并卸载只读挂载，再写回执。
  - 证据不足时返回 `ErrAgentFenceUnproven`，stderr 以 `agent_fence_unproven:` 开头。首次挂载中途出错，或证据不够，都停在 D7，不释放资源。
  - drain 确认（不论正常还是异常结束）和 fence 读的是同一份只读、已 fsync 的回执。确认已经排空后再跑一次，返回 0，不依赖 copy-result。
  - 新的 launch 先撤销上一轮的回执，再发布 mounting fence。
- 同会话静止：`agent-session --quota-control-fd=3 --quota-task <taskID> --quota-lease <leaseID> --quota-epoch <runtimeEpoch> --quota-incarnation <incarnation>`。G 用 `exec.Cmd.ExtraFiles` 传一端已连接的 Unix stream socketpair（fd 可换，必须 ≥3）；不传则原行为不变。`--agent` 即该绑定的 `agent_id`。与 stdin/stdout 的 Guest v1 独立，不发送给 Guest；每行一个严格 JSON 对象，最多 4096 字节，同一控制连接串行请求。
  - DTO 在 `localrun`：`AgentQuotaBinding{TaskID, AgentID, LeaseID string; RuntimeEpoch, SessionIncarnation int64}`；`AgentQuotaReceipt{AgentQuotaBinding; ID string; Seq int64}`，JSON receipt 中绑定嵌在 `binding`，字段是 `task_id, agent_id, lease_id, runtime_epoch, incarnation`。`AgentQuotaRequest{Version, Action, Binding, Receipt, NextLeaseID}` 对应 `version, action, binding, receipt, next_lease_id`；`AgentQuotaReply{Version, Code, Receipt}` 对应 `version, code, receipt`，成功时无 `code`。`AgentQuotaProtocol=1`，未知版本回 `quota_unsupported_version` 后关闭。
  - `quiesce` 只传 `binding`，必须与原启动或上次续跑绑定完全一致。匹配并转发 ACP 的 `turn_end` 后，runner 核对原 Guest boot，冻结私有 UID 的 cgroup，只保留确切的 driver 与 ACP 进程，结束工具子树，确认清空并把副本设为只读，期间拒绝发新的 Guest 帧。只有这些步骤全部成功才回 `receipt`；`seq` 在原 runner/incarnation 内严格递增。Guest `control_result.drained`、EOF、进程退出都不是此回执。
  - G 只把仍由原活 runner 持有的正向回执映射给 C 的 `AgentRuntime.QuotaReceipt`。`continue` 只传完整的原 `receipt` 和**已领取**的新 `next_lease_id`；先提交 C 的续跑 intent，再调本接口，成功（无 `code`、无 `receipt`）后才经 C 的最终发送门发 prompt。成功即消耗原回执，下次静止绑定新 lease。`quota_stale_receipt` 或 `quota_binding_mismatch` 不解围。
  - 未结 prompt/control 返回 `quota_not_idle`；内核操作失败或不能证明完整静止/解围返回 `quota_unproven` 并关闭控制通道。错误、超时或结果不明时走终止式 drain，不释放未确认的租约，不接回新 runner，也不重发 `continue`。终止式 drain 先封存原 Guest 上的 quota admission，拒绝迟到的 spawn/prepare，再核验整 UID 和挂载清理。
  - 依赖原 Guest 的 cgroup v2 freezer、同一父子进程身份和私有挂载；不能证实就拒绝。只给真实验证过暂停/续跑的适配器启用；离线 `TestLiveAgentQuiesceKernel` 证明宿主围栏，不新增适配器资格。该测试和 `TestLivePrivateAgentIsolation` 分开跑，各用独立进程和 VM runtime。
- 顺序：先提交 copy/launch、branch、apply、retirement intent，再做 VM、发布 ref、写回、退役 rename；队列状态、证据、待办和 agent 通知在一个 writer，事务外发送只在提交后。

## D：能力档位和送达证据

- `internal/guestwork/capabilities.go`：基础档只有 `queue`、`interrupt`；`piggyback` 还要求经过验证的 `MCPReceipt`，默认关闭。生产矩阵为空，G 接 E 的 `Modes` 时按这里的能力集合。
- marker 路径按「适配器 + 精确版本」登记（`cmd/sous-execution-agent/receipt.go`）：Codex ACP 2.10.0 为 `rawOutput.result._meta`，其余为 `rawOutput._meta`，不回退。
- 有序父侧：`guestwork.NewOrderedParentSessionPeer(r io.Reader, w io.Writer, closeTransport func()) *SessionPeer`。旧的 `NewSessionPeer` 不变。
  - start、ready 仍用 `Wait`。
  - `Prompt`、`Control` 仍用 `Begin`、`BeginBound` 分配 ID。
  - `TurnEnd`、`ControlResult` 只能从 `Receive` 收，和 `MCPReturned` 在同一个 FIFO 队列里。G 用单个消费者，按到达顺序提交这三类业务结果。
- 资格测试只在 `SOUS_TEST_P3_ALLOW_UPSTREAM=1` 时调上游，要用户授权；清单见 `apps/core/cmd/sous-execution-agent/qualification.md`。

## 人工合并审批

- 用户在界面点「合并」时，HTTP 入口（真实用户身份）先调 A 的 `RecordManualMergeApproval`，审批绑定当时展示给用户的候选 OID 和树（非 Git 为清单摘要），再调 `EnqueueManualMerge`。两步在同一个 writer 里。
- E 的 `StageMerge` 人工路径只接受审批 ID，不接受 `ManualMergeIntent` 当审批。
- B 的最终写回 writer 重读并消费审批（规则见 p3-plan「合并授权」）。审批对不上时界面待办原因为 `needs_review`。

## 界面需要的接口字段（G 接线时补）

- team 接口每个 agent 可选：`machine_queue_pos`（等机器的位次，从 1 起）、`merge_queue_pos`（排队合并的位次）。没有就不给，界面不推算。
- 状态码按 design.md 9.6.1 的表，包括 `preparing`、`verifying`、`recovering`、`draining`、`idle`；`idle` 带 `idle_since`。
- 叫停按钮需要 `delegation_id`；过期提问要给处置结果（`reminded` 或 `closed`），界面才写「已提醒负责人」「已关闭」。
- 额度池停用或凭据失效时给 `state: unavailable`。

## A：存储接口（v1.1）

| 项 | 签名 | 说明 |
|---|---|---|
| ⑬ | `Writer.PutAgent(AgentRef, int64) error`；`Writer.SealAgentLaunch(agentID string, ownerEpoch int64) (int64, error)` | 副本仍为 `reserved` 时可写空 ACP ID、incarnation 0 的 `starting` 和未发送的 `interrupted` 锚点 |
| ⑱ | `Writer.RecordAgentReplyReference(AgentReplyReference) error` | 只接受显式带 `reply_to_id` 的 `report`；`ask` 带引用也被拒，回执不变 |
| ㉑ | `event.BotTodoChangedPayload.ReasonCode string`（JSON `reason_code,omitempty`） | ask 的系统叫停收口使用 `event.BotTodoReasonStopped`；`blocked_work` 更新使用下列固定原因码 |
| ㉒ | `RecordManualMergeApproval(ManualMergeApproval) error`；`ManualMergeApproval(id string) (ManualMergeApproval, error)`；`ConsumeManualMergeApproval(id, mergeEntryID string) error` | 审批和入队分开记录，审批只能消费一次。`ManualMergeApproval.TargetOID string` 保存用户批准时的 Git 目标提交；非 Git 必须为空 |
| ㉓ | `Writer.MarkRecoverySessionLost(ref AgentRef, runtimeEpoch, incarnation int64, intent ResumeIntent) error` | 受当前 owner epoch 约束；不依赖换代成功和活租约；只标注旧 incarnation 已读或已回复的回执，重复调用幂等 |
| CopyLease | `Writer.CopyLease(id string) (CopyLease, error)` | 在当前 writer 的事务里做只读查询，和 `Store.CopyLease` 同语义；找不到时 `errors.Is(err, store.ErrNotFound)` 为真，可读到同一事务刚写入的副本租约 |
| blocked_work | `Writer.PutBlockedWorkTodo(taskID, reasonCode string) (BotTodo, error)`；`Writer.CloseBlockedWorkTodo(taskID string) error` | 只在 P3 开启时写；C 先写任务状态，再在同一个 writer 调 Put 或 Close。每个任务共用稳定 ID，新观察覆盖原因和锚点并递增 `revision`；离开 blocked 时收口，无未结待办时 Close 幂等 |

`Store.BotTodos(ctx, "blocked_work", botID, limit)` 返回未结条目，`source_id` 为任务 ID，`message_id` 指向当前锚点。固定 `reason_code` 为 `detached_head`、`binding_changed`、`unreported_changes`、`recovery_uncertain`、`recovery_evidence_incomplete`、`evidence_incomplete`。`bot.todo.changed` 的 upsert 带原因码和 revision，remove 只带 revision。v35 先备份再重建表，P2 的四种 kind 不变。

叫停同代次收口：`Writer.RetireStoppedAgentInterrupt(in AgentInterruptIntent, ownerEpoch int64, evidence AgentDrainEvidence) error`。`store.AgentDrainEvidence` 含 `ID, TaskID, AgentID, LeaseID, Source string`（`Source=os|vm`），`RuntimeEpoch, SessionIncarnation int64`。G1 在 `Stop.Settle` 先结束原 prompt，再调此接口；已明确撤权，且宿主证据核对同一 owner、incarnation 和原执行租约后才记 `retired`，不记 ACP `drained`。同一凭证重试不再写事件；不释放租约，由 C 在同一 writer 继续 `CancelAgentWork`。旧代次仍用 `ReconcileAgentInterrupt`，ACP ACK 仍用原路径。

同一 P3 候选 revision 内的审批 pin：

- `reviewing → blocked` 只在 `BlockedCode=review_required`（待办 `Reason=needs_review`）时才能写入可信预检的 `CandidateTreeOID` 和 `ExpectedTargetOID`；两者缺一不可，不写 `ExpectedResultOID`。`ApplyMergeQueueChange` 从同次变更的待办取 `BlockedCode`。冲突或目标漂移不写新的审批 pin。
- `apply_intended → blocked` 清空这两个 pin 前，必须已有绑定原 apply intent 的 `unchanged` 证据；可通过同一个 `ApplyMergeQueueChange` 先记录证据、再转状态。不确定或冲突证据不能用来清除原 pin。
- `blocked → queued` 可保留原来展示的树，不能换树。`EnqueueManualMerge` 只为同 ID、同 pin 的有效审批保留展示树；只有入队请求时清空旧 pin。两种情况都清空候选队列的旧目标 OID、结果 OID 和 review 元数据；审批事件里已封存的 `TargetOID` 不变。
- ㉒ 在同一个 writer 用可信的 blocked 候选校验 Git 审批：`TargetOID` 必填，且必须等于 `ExpectedTargetOID`；非 Git 禁止填写。字段追加到原有 `bot.agent.merge.approved` 事件，不改迁移。旧 Git 审批没有 `TargetOID`，只保留为历史，不得消费；需按当前目标重新审批，不必重建数据库。`TargetRef=HEAD` 不可审批、消费或进入 `apply_intended`。
- E 的 `ReadManualMergeApproval` 从审批事件映射 `TargetOID`。最终 writer 将它和可信预检的目标 tip 比较，再一次性消费同一个审批；只增加空提交也要重新审批，不能只比较结果树。队列适配器的 `ManualApprovalTargetOID` 也必须来自审批事件，不能用当前候选的 `ExpectedTargetOID` 回填。

## 待各道补充

B 的 quiesce/continue 回执，在交付后补进对应段落。
