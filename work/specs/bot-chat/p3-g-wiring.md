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
- 新建 session 失败时，C 的聚合 hook 调 E 的回执标注，只把 read/replied 保留原状态和时间，delivered-only 和新 incarnation 不标；由 G 接到生产 E。
- 仍为 fixture、G 要换成真实的：启动时的 host/Guest/inbox、队列、外部退出证据。

### 恢复 hook 装配（G 按此接）

1. C：`RecoveryAdmission{Interruption{Ref,Seq}, Lease, Copy, ThrottleEpoch}`。`reserve(ctx, w, lease, seq)` 在同一个 writer 里做围栏和资格，`authorize(ctx, w, admission)` 重新核对授权，`bind(admission)` 把五个 F hook 和 writer 内的 `BlockRecovery(ctx, w, interruption, reason)` 合在一起。内部类型由 C 的 integration seam 注册，Hub 不复制 scheduler。
2. B → `Inspect/Reconcile`：用持久的 copy ID、epoch、lease，可信的 `localrun.AgentCopySpec{Home,Project,Agent,Source,SourceIdentity,TargetRef,BaseOID,Mode}` 和 `AgentCopyBaseline{PhysicalKey,TargetRef,BaseOID,ManifestDigest}`。先 fence 再 resume，核对实际 checkpoint 的 seq、manifest、paths，对不上就按 uncertain 处理。
3. D → `Open`：从 Ref 的 HelperID、AdapterVersion、池 pin 和原 ACP ID 构造 `guestwork.StartSession{Helper,Version,Run,LoadSessionID}`。收到匹配的 Ready 后调 `CheckRecoveryLoadReady(originalID, ready)`，只有明确返回 unsupported 才退回新建。
4. E → `Continue`：用实际打开后的 `AgentBinding{AgentID,RuntimeEpoch,SessionIncarnation}`、原 ResumeIntent 的 seq 和 version，以及 `RecoveryPrompt{Key,Mode,Text,Inputs,Through}`。先持久化 PromptIntent 再发送，并核验 ACP 处理证据。
5. `MarkSessionLost`：退回新建之前，用原 agent、epoch、incarnation 和 intent 调 A 的 `MarkRecoverySessionLost`，先把标注落库。不能依赖换代成功时 store 的自动副作用，因为换代失败时它不会执行。生产入口由 G 写，现在没有独立的 E 入口。
6. 摘要：budget 传压缩模型实际所属的可信 Source/SourceRef/BindingRevision（有 PoolID 时用同一个 pin），不传子 agent 的池。source 按 agent、conversation、project、task 读最旧的一页，同一水位上的未结束 ask 也要返回。

## C：调度、叫停和最终发送门禁

- `Service.Run(ctx)`：先 fence 旧运行、核对中断锚点，再进同一个调度循环。
- 叫停：`AgentStopRuntime{CancelPrompt, DrainAgent, StopAgent}`（`internal/autowork/scheduler-stop.go`），由 G 接 B/D 的真实进程和 VM。只有匹配任务、agent、租约、运行代次的 OS/VM drain 证据才释放租约。
- 最终发送门禁：`CheckAgentEffect` / `WithAgentEffect(ctx, log, kind, ref, leaseID, authorize func(*store.Writer) error, apply func() error)`。prompt、MCP 返回、写回三处都要接在实际发送点。
- MCP 返回顺序：父连接按 agent 串行，结果已准备、`PendingAgentMCP` 已保存、异步等待都结束后：
  1. 调 `AgentMCP.CheckReturn(ctx, turnNo)`（它自己开 writer，不能嵌套在 `WithAgentEffect` 里）；
  2. 再用 `WithAgentEffect(..., AgentMCPReturn, ...)` 包住实际的 `SessionPeer.Reply(MCPResult)`；
  3. 确定没发出且有原映射时调 `ReleaseAgentMCPDelivery`；尝试过写帧但结果不明的，不当作未发送。
  不能把通过检查的结果放进另一个未经检查的发送队列。
- 等额度：`workquota.Pool.Observe`、`Choose`。续跑只用原池 pin、原运行代次、已存在的 ACP 会话，不进 F 的恢复，不换池。
- 摘要：`Service.AgentSummaryBudget(compactor, label).TryAgentSummary(ctx, agent, run)`。
- 卡在 A：⑬ 预启动落盘、㉓ 独立的 `MarkRecoverySessionLost`。

## B：本机 runner 子命令（sous-sandbox）

| 子命令 | 入参 | 输出 |
|---|---|---|
| `agent-protocol` | 无 | stdout `{version:1}` |
| `agent-pin` | source、source-identity、project、agent、target-ref、base-oid、copy-mode | stdout 封存的 baseline JSON |
| `agent-session` | 同 `agent-pin`，加 output、verify | stdin/stdout 只走 v1 NDJSON；宿主侧 output 写 `copy-ready.json` / `copy-result.json` |
| `agent-checkpoint` | physical-key、base-manifest | stdout 宿主 checkpoint JSON |
| `agent-fence` | 同 `agent-pin` | 无业务 stdout；失败码写 stderr，exit 1 |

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
- 顺序：先提交 copy/launch、branch、apply、retirement intent，再做 VM、发布 ref、写回、退役 rename；队列状态、证据、待办和 agent 通知在一个 writer，事务外发送只在提交后。

## D：能力档位和送达证据

- `internal/guestwork/capabilities.go`：基础档只有 `queue`、`interrupt`；`piggyback` 还要求经过验证的 `MCPReceipt`，默认关闭。生产矩阵为空，G 接 E 的 `Modes` 时按这里的能力集合。
- marker 路径按「适配器 + 精确版本」登记（`cmd/sous-execution-agent/receipt.go`）：Codex ACP 2.10.0 为 `rawOutput.result._meta`，其余为 `rawOutput._meta`，不回退。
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

## 待各道补充

B、C、F、D、A 的签名在各自最终报告后追加到这里。
