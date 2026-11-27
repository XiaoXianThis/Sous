# P3 Guest driver v1 · D 道接线

这是 P3 内部协议，不是浏览器、旧 Node、旧工作机或持久化事件协议。`sous-execution-agent --session` 是独立的 Linux arm64 入口；无参数入口保留旧的一次性协议。`--guest-mcp` 是 ACP 在 Guest 内启动的 stdio shim，不接收浏览器或 Hub token。

## Hub ↔ runner ↔ Guest

每个 incarnation 用一条可信、已隔离的双工字节流。runner 可透传同一流，也可逐跳终止再转发；后者需分别开 `guestwork.SessionPeer`，分别分配传输 ID 并映射到另一跳，不能混用两跳 ID。stdin/stdout 只放 UTF-8 NDJSON，每帧一个 `{version:1,type,id,payload}` 对象并以 `\n` 终止，含换行严格小于 8 MiB。缺终止、非 UTF-8、未知类型、方向错误、版本不符、重复或未知字段、错误关联、超限均关闭该连接；不回落到旧协议。遇到不支持的版本，先尝试发一次固定 v1 的 `protocol_error`（最多 1 秒冲刷），再关闭；收方不回第二个错误帧。只接收各方向单调增长的请求 ID（>0），响应复用原请求 ID，通知为 0。`SessionPeer` 对帧串行写出、单读循环分派响应；`Receive` 只由一个循环消费，重活按业务 ID 分派，不能在循环内等待 MCP `ask`、调用模型或等待另一跳终止。窗口每方向最多 32 个未完成请求；接收队列最多 16 帧、16 MiB。`Wait(ctx)` 超时不撤销已发送请求，迟到回复仍只能回到原关联；无法对账时关闭 transport，不复用代次。关闭函数须同时解除两端阻塞的 I/O。

| 发起方 | 类型 → 类型 | Payload（名称见 `internal/guestwork` 类型） |
|---|---|---|
| 父 | `start` → `ready` | `StartSession{Helper,Version,Run,LoadSessionID}`；Hub→runner 的 `Run.Cwd/Home` 可同时为空，runner 填入真实绑定再送 Guest，绝不转发前端字段。`ReadySession{SessionID,Loaded,Code}`；成功 SessionID 仅内用，失败无会话。一次连接只允许一个 start。 |
| 父 | `prompt` → `turn_end` | `PromptInput{Text}`；`TurnOutput{Outcome,Code,StopReason,TranscriptTail,Evidence,Cancelled}`。`transcript_tail` 仅作任务详情；旧驱动的 `summary` 也按详情处理，不是任务摘要。`outcome` 必填：`normal_end` 是匹配的 ACP 终止且未走取消路径；`cancel_drained` 是原 ACP prompt 已终止且无尚未写完的 cancel，或 ACP 自行返回 `cancelled`。两者均带已知 `stop_reason` 和 `evidence:"acp_response"`，仅后者带 `cancelled:true`。`not_accepted` 仅限 `prompt_active` 或 ACP 明确认证拒绝 `not_logged_in`，不带终止证据或 checkpoint。超时、断线、无效响应等不确定情形关闭 incarnation，不伪造 `turn_end`。 |
| 父 | `control` → `control_result` | `ControlInput{Action,PromptID}`，`cancel/stop`；对空闲执行 stop 用 0。`ControlOutput{Drained,Code}` 的 drained 只证明目标 ACP prompt 终止且 cancel 不会落到下一轮，不是 PID/进程组/副本静止证明。取消不自动发下一轮。 |
| Guest | `model_request` → `model_reply` | `ModelInput{PromptID,Path,Body}`；`ModelOutput{Status,Type,Body}`。父端复查有效 turn/source/允许路径与绑定池；模型额度扣减、可信 HTTP 429 及重置由宿主 C 道判断。Guest 原样转发父端的 HTTP 状态、类型和正文，不从 ACP 文本、工具或返回体推断额度。 |
| Guest | `mcp_call` → `mcp_result` | `MCPInput{PromptID,Call}`；`MCPOutput{Result,Code}`，成功 Result 为服务端组装的 JSON 对象。`GuestCall.Parse()` 支持 report/ask/inbox；业务幂等用 `(agent_id, request_id)` 和规范参数哈希，不用帧 ID。 |
| Guest | `mcp_returned` | `MCPReceipt{PromptID,CallID,RequestID,Evidence}`，即 `{prompt_id,call_id,request_id,evidence:"acp_tool_result"}`。须同时确认 shim 写出、ACP 子进程收到同一个成功结果。父端仅可对 **实际回给这一调用** 的批次提交 delivered，不代表 read。证据已就绪时先发，仍可能迟于 `turn_end`；未取得证据看作未确认，不能猜测。 |
| Guest | `checkpoint` | `CheckpointNotice{PromptID}`：有匹配 terminal ACP response 的轮边界采样提示。宿主自己安全遍历、校验哈希；这不是 Guest 声明的一组路径。 |
| Guest | `process_exit` | `ExitNotice{Code:closed\|lost}`：确认 ACP 直接子进程退出或被回收时发送。驱动掉线或缺帧时不推定退出；B 还须证明整组进程/UID 已 drain 才能释放或接管副本。 |
| 任一侧 | `protocol_error` | 固定 v1、ID 0，`ProtocolErrorNotice{Code:"unsupported_version",SupportedVersion}`。这是版本拒绝，不是进程退出或 drain 证明；`SessionPeer` 读到后以 `ErrUnsupportedSessionVersion` 关闭，不交给业务事件循环。runner 若在首帧改写前拒绝，应先用 `SessionFrameVersion` 识别版本，再在终止前用 `WriteSessionVersionError` 写出同一拒绝帧。 |

调用：`NewSessionPeer(ParentSide, in, out, closeTransport)` → `Begin` 返回带 `.ID` 的 `SessionCall` → `.Wait(ctx, &typedReply)`；`Receive(ctx)` 返回 `SessionFrame`，用 `.Decode(&typedPayload)`；`Reply(frame.ID, type, payload)`；无请求 ID 的通知用 `Notify`。先通过 `start/ready` 协商、绑定会话和落库，再发送首轮；失败不能创建路由或回执。追踪 `(task, agent, runtime_epoch, session_incarnation)` 及请求与消息 ID 的对应仅在可信父端，根据连接的服务端绑定推导，绝不从 Guest 帧或 MCP 工具入参采信。

写业务回执的 Hub 父侧用 `NewOrderedParentSessionPeer(in, out, closeTransport)`：`start/ready` 仍走 `Wait`；`Begin` / `BeginBound` 为 prompt、control 分配 ID，但这两类回复只能从 `Receive` 消费。读循环在同一有界 FIFO 按到达顺序投递 `mcp_returned`、`turn_end`、`control_result`。回复必须匹配未完成的请求 ID 和类型；工具回执必须匹配已回复成功的 MCP 调用中的 `prompt_id`、`call_id` 和 `request_id`，不匹配、重复或已从有限历史窗口淘汰的回执不入队。Hub 必须用一个消费者按序应用三类事件；模型请求和阻塞 ask 可另行处理。真实晚到的回执不重排，仍由父侧按原轮次和账本验证。旧构造和 v1 帧不变。

## B、E/F、G 如何对接

- **B**：只让版本匹配的 `--session` 绑定单 agent UID、挂载副本、私有可写 0700 HOME（`/home/<uid-name>`）和只读根安装树。写副本用 `/sous/projects/.sous/<project>/<agent>`，只读用 `/var/lib/sous/readonly-agents/<uid-name>/project`；驱动核对 start 的 cwd/HOME 与 runner 实际 exec 的目录和环境一致。runner 需替换 start 绑定时，用 `guestwork.SessionScanner` 保持终止符及帧大小边界。宿主磁盘布局独立于此路径。源凭据由父端/适配档显式装配，不能共享可写 HOME。控制断线 / `drain_timeout` / `stale_prompt` 竞态由 B 通过 OS/VM fence，不能凭 `turn_end` 回收副本。等待额度期间不按 idle 超时杀进程；真正的过期 / 会话回收由 B/C/F 管。驱动限制 setup 90 秒、每个 ACP prompt 55 分钟、主动 drain 10 秒，relay 每次 2 分钟、每轮最多 600 次。应对父端阻塞写设置 worker deadline 并关闭 pipe。驱动不做宿主验证、采样、Git 基线或 Git 写回。
- **E/F**：对已送达消息，只有送达所在轮的匹配 `turn_end` 同时满足 `outcome:"normal_end"`、`evidence:"acp_response"`、`stop_reason:"end_turn"` 且未取消，才能按轮标为 `read`；不要求非空 `summary` 或额外处理证据。另一条路径是 agent 用 `inbox.ack_ids` 显式确认已送达给它的消息；`mcp_returned` 本身只证明送达。`start` 携原 ACP ID 时，`loaded:true` 才确认加载；load 重放只发生在无活跃 prompt 时，不转发。`load_unsupported` 才允许走不支持分支，`load_uncertain` 不自动创建新 session。有效委派、可见 refs、reply_to/ack 收件归属、响应数据权威、真实截止时间/20 分钟上限及 request_id 幂等均在可信服务校验。Agent 发言一律 data；shim 根本没有 from/to/authority/project/cwd 参数。
- **G**：通过 `guestwork.SessionProfile(helper, version, source)` 门控，匹配后 `DeliveryModes()` 决定真实档位；当前没有通过全链验收的档位，因此不要发布能力或开启 P3 路由。不要把 wire ID、ACP ID、stderr、MCP token、冷却原证据或路径作为浏览器 API 字段。Guest 传输 stderr 保持进程私有；若从助手回复或汇报中拆出限长、脱敏的诊断行，只能作为子线程折叠运行日志，不能路由到浏览器收件箱、摘要或任务卡。

## A v1 持久化映射（可信父端）

| 边界 | 父端映射 |
|---|---|
| `start/ready` | 以可信 task/lease 读取 `Store.AgentForTask` 或事务内 `Writer.Agent`；`ReadySession.SessionID` 只填 `AgentRef.ACPSessionID`。确认是同一 ACP session 的 load 保持 `SessionIncarnation`；重建 ACP session 才递增。新 worker 用新的 `RuntimeEpoch`，即使成功 load 原 ACP ID。`PutAgent` 用该 agent 行自己的 `Version` 做 CAS；这些字段都不是 wire ID。 |
| `prompt/turn_end` | 先提交 `BeginAgentPrompt(PromptIntent)`；它同时领取本轮 `InputIDs`。同一 intent 重试返回原轮次，不自动授予第二次发送。只有首次提交的发送者才调用 `BeginBound(Prompt, PromptInput{Text:…}, bind)`；通过 `bind` 在写帧前登记 `SessionCall.ID → (绑定, TurnNo)`，避免 Guest 的第一条回调抢在映射之前。`bind` 只操作内存，不在传输锁里写库；发出状态不明时 fence，不重投。`ActiveAgentPrompt` 用于查询当前轮，不用于猜测迟到帧的归属。`SetAgentPromptState` 用**该轮**的 `Version` 做 CAS。 |
| 接受与停止 | 只有受验证档位的匹配 `turn_end.evidence="acp_response"` 才可交给 E 生成 `prompt_accepted`，管道写入和 `control_result` 都不算。需要取消时，同轮先处理匹配的 `turn_end`，再提交 `control_result` 的 drain；两者虽按帧顺序写出，父端异步回调可能反序完成。`turn_processed` 仅由匹配的 `turn_end` 产生：`outcome:"normal_end"`、`evidence:"acp_response"`、`stop_reason:"end_turn"` 且未取消，只推进该轮已送达的消息。`summary` 可为空；取消、出错或无匹配终止证据不推进已读。显式 `inbox.ack_ids` 按上面的独立路径确认。 |
| `mcp_call/mcp_returned` | `MCPInput.PromptID` 仅在本连接绑定表中解析到持久轮次；E 在生成结果的事务内用 `DeliveryClaim.RequestID` 领取消息。发送 `MCPResult` 前登记 `mcp_call` 帧 ID 与 `(绑定, TurnNo, 业务 RequestID, 实际返回批次)` 的关联；`mcp_returned` 的 `prompt_id/call_id/request_id` 和证据类型均匹配后，才走 E 的 `ConfirmAgentMCP` / `RecordAgentDelivery(kind=inbox_returned)`。已换 `RuntimeEpoch`、`SessionIncarnation` 或 claim 已重领便不采纳；写出结果帧不算确认。若已取消且账本不接受迟到回执，保留未确认，不补造已读或送达。 |

`DeliveryEvidence` 的轮次、代次、会话代数和 `MessageID` 均由父端从这条连接及已提交 claim 推导；业务 `EvidenceID` 在绑定范围内稳定去重，不直接使用可能随新连接重复的帧 ID。Guest 不引用 store，也不判断项目、任务或授权归属。

## 私有 MCP

ACP `new/load` 使用固定 `/opt/sous/driver/sous-execution-agent --guest-mcp`（环境传 socket 路径和每 incarnation 随机 token）。socket 在每 agent 私有 HOME 的 0700 目录、0600 文件，重启换 token；不是公网服务，也不复用旧 Node IPC。安全边界是 Guest per-agent UID + 有效父连接；同一 UID 内不把 shim 视为另一主体。每个 stdio 请求单独连 socket，阻塞 ask 不占读循环；主动 cancel 会停本地 wait，父端判断已提交问题是否仍应保留。成功响应含文本 JSON 和 `structuredContent`：report `{message_id,inbox}`，ask `{ask_id,message_id,deadline,state,answer?,inbox}`，inbox `{items,has_more}`。送达条目形状按 P3 计划 §5.2，由可信父端生成。丢失 `mcp_returned` 时不冒领 delivered，可由 E 以持久业务键对账／重放。

成功的 shim 结果把一次性标记放在 MCP result `_meta["cc.wxian.sous/receipt"]`，不放进正文或 `structuredContent`。IPC 的独立随机 nonce 只确认该 shim 写出结果，不作为 ACP 送达证明。driver 还必须在对应 prompt 活跃或排空时，从所绑定 ACP 会话的 `tool_call_update` 观察到 `status:"completed"`、非空 `toolCallId`，且 `rawOutput._meta` 携同一个标记。两条信号可任意顺序到达，匹配后只发一次 `mcp_returned`；普通完成、原始输入、标题、模型文本、其他轮或会话的标记都不算。未取得匹配、队列溢出或失联时保留未确认。此信号来自已验收的适配器，不是对同一 UID 内恶意进程的隔离承诺；验收需证明标记不会由模型正文伪造或回显为 ACP 证据。

## 能力矩阵（当前）

| 适配器 pin | 来源 | P3 可登记能力 |
|---|---|---|
| Codex ACP 2.10.0 | Sous / 自有账号 | 均未完成真实隔离 Guest 全链验收，未登记 |
| Claude ACP 0.110.1 | Sous / 自有账号 | 均未完成真实隔离 Guest 全链验收，未登记 |
| opencode 1.19.6 | Sous / 自有账号 | 均未完成真实隔离 Guest 全链验收，未登记 |
| Qoder 1.1.96 / CodeBuddy 2.185.0 | 自有账号 | 未验收，不登记 |
| Kiro / Cursor（旧安装未 pin） | 自有账号 | 不登记；需先 pin 再验收 |
| lite | 内置 | 非 ACP，不登记 |

Apple Silicon 上，旧 `TestLiveWorkstation`（lite + 脚本模型）与 `TestLiveHelperInRealGuest`（真实 Guest、旧一次性 helper 路径 + 脚本模型）通过；它们不验证 P3 MCP、多轮、cancel 或 load。本机 Codex ACP 2.10.0 试跑在 loopback-only macOS Seatbelt 中因捆绑 CLI 无法启动（`spawn Unknown system error -88`）未完成。未进行真实账号或付费调用。

合成 ACP 覆盖不能代替具体适配器实测，也不能代替 B 的 UID/文件系统隔离实测。仅在 MCP、具体结果的 ACP 返回证据、多轮、cancel、接受证据以及 load 或明确的 fresh-session 恢复链都通过后加入对应版本 × 来源条目；先核对安装产物中与适配器组合使用的底层 CLI 版本，不能只凭 ACP 的自报版本。
