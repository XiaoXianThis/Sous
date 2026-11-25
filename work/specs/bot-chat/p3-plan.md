# P3 · Core 实施方案

依据 [设计 §3、§5–7、§9.5–9.6、§12 与 P2 边界](design.md)、[P3.1–P3.5 清单](tasks.md#p3-子-agent)、[P2 Core 方案及 D1–D7](core-plan.md#8-待决定已由设计负责人拍板)、[0037](../../../docs/decisions/0037-workstation-acp-helpers.md)。本文是实现草约，不是已上线契约；§8 的建议待拍板。**已定：额度用完就等待，恢复后在同一 ACP session 继续；不自动换池。** P3.5 只定义数据契约，不定界面。

## 1. 接入方式与阶段边界

- 在已开启 bot chat 的桌面 `lead/none` 上分阶段启用；建议加独立、默认关闭的 `SOUS_BOT_AGENTS=1`，只有 Hub、沙盒 runner 和 Guest 驱动协议版本匹配才可登记 P3 工作。没有可用运行环境时，保留 P2 的聊天与历史，明确报告不可用，不改用旧 Node、宿主直跑或伪造 agent 回执。托管、`sup` 自有团队、`misc` 仍不纳入执行；P4 才做平级、协作会话和逐级提问上浮。
- 以 P2 的真实 `auto_work` + `BotBridge` 为任务与授权主链，`botwork` 扩充工具适配，不新建第二套任务引擎。用户原消息/批准计划的根授权、当前目录 grant、bot 策略、委派范围及 0037 门禁继续取交集；模型产出的 `report`、`ask`、摘要及文件内容都不是授权。`steer`、`stop` 在 [P2 控制策略](../../../apps/core/internal/botchat/policy.go#L447)中显式拒绝 helper，P3 新增窄的 lead→所属 agent 控制分支，不放开原主管→负责人权限。负责人的一轮仍串行；放开的是**子 agent 执行**，不是 bot 回合、Git 合并或非 Git 写入。
- **已核对的断点**：[`autowork.claim/nextQueued/Recover`](../../../apps/core/internal/autowork/work.go#L408) 是机器 semaphore + `occupied[projectKey]`、按创建顺序领取、重启标中断；[`Workstation.RunTask`](../../../apps/core/internal/localrun/workstation_darwin_arm64.go#L640) 另持项目 `flock`、以项目 UID drain、同步固定副本；[`runAgent`](../../../apps/core/cmd/sous-execution-agent/acp.go#L233) 是 `NewSession → Prompt → Close`，验证失败的再跑也不是同 session；[Guest relay](../../../apps/core/cmd/sous-execution-agent/relay.go#L21) 用固定回环端口和同步读入。P3 不能只删除 `occupied`，也不能把现有 runner 的同步请求当成双向会话。
- [`botchat.PostUser`](../../../apps/core/internal/botchat/route.go#L160) 和 [control](../../../apps/core/internal/botchat/handoff.go#L184) 明确拒绝子 agent 送达；[P2 收件泵](../../../apps/core/internal/botchat/inbox.go#L35) 只投递用户和 bot。[`nodehub` 的 `run.ask`](../../../apps/core/internal/nodehub/conn.go#L447) 和 [`askTrigger`](../../../apps/core/internal/nodehub/peers.go#L95) 服务旧 Node Run；P2 的 [审批待办](../../../apps/core/internal/nodehub/approval-todo.go#L24) 仍保留。P3 不用设备帧、旧 `run_message` 或 [旧 `sous mcp` 的 daemon IPC](../../../apps/core/internal/sousmcp/sousmcp.go#L1) 给本机 Guest 建一条通往 Hub 的旁路。

## 2. 存储、切换和回滚（A）

### 2.1 只追加迁移

现有最后一条是 [v30](../../../apps/core/internal/store/migrate.go#L641)，建议追加 v31，不改已发布 DDL。主体方案如下，列名为实施草约；时间 Unix 毫秒，版本/锚点用事件 seq。正文、附件、引用、实际收件与回执继续在 `messages / bot_messages / bot_inbox`，待办复用 `bot_todos`；不为 Guest 再存一份聊天正文。

| 投影 | 字段、约束与索引 |
|---|---|
| `bot_agent_sessions` | `agent_id` 主键、`task_id UNIQUE` → `auto_work`、`conversation_id UNIQUE` → `conversations`、`bot_id/project_id`、`helper_id`、`pool_id`、`binding_rev`、`adapter_version`、`state`、`runtime_epoch`、`session_incarnation`、内部 `acp_session_id`、`copy_id`、`updated_seq`。`agent_id` 是 Sous 的逻辑会话 ID，永久用于 `agent:<id>`；供应商 session ID 不作路由身份、不外露。`(bot_id,state,updated_seq)` 供团队；真实可路由状态由服务端判定。`conversations.kind=agent, subject_id=task_id` 沿用 P2 关联；成员仅主人、所属 bot、该 agent。 |
| `bot_agent_copies` | `copy_id` 主键、`task_id UNIQUE`、`project_id/directory_epoch`、`write_mode: isolated_rw\|shared_ro\|serial_rw`、`source_base_oid?`、`base_manifest_digest`、`candidate_rev`、`checkpoint_seq`、`status`；磁盘相对位置由安全 ID 推导。基线清单/结果留在私有磁盘，只记摘要与已发布清单代次。 |
| `bot_agent_turns` / `bot_agent_deliveries` / `bot_agent_calls` | turn 主键 `(agent_id,turn_no)`，持久化输入消息 ID、有序摘要水位、`intent_hash`、运行代次、状态及中断锚点；每 agent 至多一个活跃 prompt（部分唯一索引）。delivery 主键 `(message_id,recipient)` → `bot_inbox`，记 `mode`、claim/turn、接受证据、尝试次数；允许重试同一行，不另建收件。call 主键 `(agent_id,request_id)`，存 `tool/args_hash/state/result_ref` 与原 ACP 轮号；区分传输请求 ID 和业务去重键。 |
| `bot_agent_asks` / `bot_agent_recoveries` | ask 主键为提问的 `message_id`，记 `agent_id`、`wait`、`deadline`、`state: open\|answered\|expired\|closed`、`answer_message_id?`、`terminal_seq`；部分唯一索引保证每 agent 最多一个 `open AND wait` 的提问，另索引 `(state,deadline)`。恢复主键 `(agent_id,interruption_seq)`，唯一恢复意图、策略、输入水位及 `state: intended\|accepted\|done\|blocked`；进程重启不能重置次数。 |
| `bot_work_pools` / `bot_work_leases` | 池：公开不透明 `pool_id`，内部 `source_ref UNIQUE`、`configured_limit`、`effective_limit`、`cooldown_until`、`throttle_epoch`、`backoff_step`、`success_streak`、`config_version`、`updated_seq`；另存池的公平游标，必要时存全局调度游标。租约：`lease_id`、`task_id/agent_id?`、`runtime_epoch`、`pool_id`、`bot_id`、`resource_state`、`acquired_seq/released_seq`；每任务仅一活跃执行租约，`(pool_id,resource_state)`/`(bot_id,resource_state)` 用于承载量。等待原因从持久化资格/冷却和活跃租约计算，耗用不靠客户端猜。 |
| `bot_merge_entries` / `bot_scope_warnings` | 队列主键 `(task_id,candidate_rev)`，`project_id`、目标 ref、源 OID、基线/候选哈希、依赖及排序、`ready_seq`、review 绑定、`expected_target_oid`、write intent 与结果 OID、状态；索引 `(project_id,state,ready_seq,task_id)`，每个仓库目标有至多一个应用中的 intent；对同一实际仓库/目录的多个 project 另做物理串行。预警键 `(project_id,task_lo,task_hi,kind)`，记录最新检查点代次、路径集合摘要、版本和活跃状态；版本有变化才更新。 |
| `bot_agent_summaries` | `(conversation_id,through_seq)` 唯一，存上一次水位、结构化、可选精炼文本、来源事件区间/哈希、版本；工作临时态不作历史事实，摘要原文从不充当 `instruction`。 |

`auto_work` 建议追加不可变 `execution_protocol`（既有行默认为旧/P2）、优先级来源/入队 seq；不复制其任务状态，也不把 `waiting_quota` 生造为任务失败。`phase` 与原因作为 P3 投影，`auto_work` 的成功/失败/合并仍由验证后的任务结果驱动。P3 资产不能通过旧 runtime 被重新领取。所有领域变更走 `eventlog.Log.Write`：内部事实 → 投影 → 可公开的变更事件/有界 outbox，同事务提交；跨 SQLite、文件系统、Git、子进程的操作先记 intent，再凭可核对证据收口，不宣称跨系统原子提交。信号与 WS 只作唤醒，启动/定时都扫持久队列。`Service.mu` 不跨长 I/O/模型调用，Store writer 内不递归调用拿 `Service.mu` 或另开写事务的入口；公布项目副本、进程终止与 Git 写回都有明确的锁/代次和临界点。

### 2.2 备份、启动与回退

1. 把 [先备份再迁移](../../../apps/core/internal/store/bot-backup.go#L14) 扩成版本门槛：从 v30 升级产生校验过的 `hub-pre-v31-*`，从更早一次跨两版时留一份原始版本快照；校验 `quick_check`、原 schema 与 workspace 身份，失败不改原库。旧任务、历史、批准和原回执不升级成可恢复 session，不导入未知 Guest 副本。从 P2 未结束任务沿用 P2 恢复语义。
2. 启动次序：工作区锁 → 迁移 → P2 回填/项目装配 → 检查 P3 runner 能力 → 核对并 fence 旧运行代次、磁盘副本及待完成 Git intent → 处理过期/撤销/遗留租约 → 启动恢复与调度 → 投递。旧进程未 drain 或无法确认来源的副本/intent 不被新 worker 夺取。平稳退出可保存可恢复状态；不把用户 `stop` 或任务取消当崩溃。
3. 关 P3 时停止领取、排空或停放 P3，保留副本、分支、收件、历史、冷却和待决项；同一支持 v31 的二进制可继续 P2，P2 `Recover/nextQueued`、旧手动 merge/apply 路由不接管 P3。若真降级，须由用户接受备份后的数据库写入丢失，再离线用可验证备份恢复；数据库备份不能撤销写入的分支和已发送通知，也不含副本及附件。

## 3. 副本、范围与交付（P3.1，B）

### 3.1 副本与并行边界

- 把 [`ProjectCopy.Sync/Collect`](../../../apps/core/internal/localrun/projectcopy_darwin.go#L391) 分为「同步项目 base」「从固定清单克隆并发布单 agent copy」「在该 copy 校验并收集」。保留 `Fclonefileat`、无跟随遍历、排除凭据/.git/链接/特殊文件和容量限制；新建私有 staging 后核对目录身份/提交/清单，原子发布 `SOUS_HOME/projects/<key>/<agent>`。基线清单与原始文件在宿主私有侧，Guest 只接收对应该任务的挂载。Git 基线记录开工的目标 ref、HEAD OID 与可核对的文件清单；不能把任意脏快照的文件静默当成该 OID 的内容，具体处置见 D3。活跃 copy 不随 base 原地同步，恢复不重跑 `gitBaseline`。只读任务用版本固定的共享只读挂载，私有 scratch/home 可写；**不能强制只读就不启该档**，不能用提示词代替权限。
- 一台常驻 VM 不变。现有同项目 Linux UID 可以互访、`stopProjectProcesses` 会清空该 UID，不能用于新并行。建议受控的单 agent UID/process group、仅该 agent 可写的工作副本/IPC、私有会话目录、隔离的回环模型 relay（至少不再抢 `:18080`，仅改端口也不足以鉴权）；APFS clone 不等同 Guest 隔离。只读 base 只把读权授给对应项目的已授权任务；账号共享是单独的、经验证的凭据适配，不让通用可写 `HOME` 顺便共享会话历史或邻居工作目录。找不到可靠适配不启用该模式的 P3。兼容的 P2/旧 helper 仍持旧项目独占；同一物理位置上不让其与 P3 该项目写任务混跑。
- 锁拆成短的项目 base 同步锁、每 copy 的写执行租约、项目交付串行锁；非 Git 用真实目录身份的**单写租约**，从首个写运行直到结束/明确停放或进程确认退出。只在已确认不能继续写时释放；等待同 session 的非 Git 写任务保留其项目写权，直到完成/取消并 drain，不因释放额度而开第二个写者。非 Git 仍只改隔离副本；宿主应用走原件指纹校验和备份，不变成就地运行。对同一目录或 Git common-dir 的多条项目登记，要么共用对应互斥键，要么拒绝别名并行，不仅按 `project_id` 去重。取消/崩溃待回收的进程仍占相应资源。
- 生效上限 `min(bot 当前 cap ≤10, 机器可用 slots, 选中池可用位)`，并约束同项目隔离条件。当前 [Hub resolver](../../../apps/core/internal/hub/bot-chat.go#L56) 硬编码 `MaxParallel=1`，[bot tail](../../../apps/core/internal/supervisor/context.go#L890) 也钳到 1；P3 改为同一事实源，并只开放实际生效的 cap 设置。D6 上限不会由自适应复原、重启、多个并发 claim 或用户优先级绕过。只下调并发属于调度版本变更：不抢占已有效开始的工作，但停止新领取；不能机械复用 P2 `checkJob` 中的 `perm_version` 等值比较把它当撤权。收紧项目、目录、执行操作或可用池才使相应已运行能力失效并 fence；保留历史和证据，任何变更不扩大旧授权快照。

### 3.2 软范围与预警

- 复用 C 道 `scope.paths`，归一化为项目相对路径或按路径组件匹配的目录前缀；拒绝绝对/穿越、元数据目录和歧义路径，按实际卷保守处理大小写/Unicode。空范围表示未知，不表示已验证互斥；是否要求声明见 D4。它不是文件级 ACL；对象、操作、期限与目录 grant 仍硬校验。scope 重叠只记 `declared_overlap`，负责人可选择依赖排后、照跑或停掉未启动的委派并用有效根重派一个任务；已经开始的任务不靠改依赖强行挪出其副本。
- 运行检查点用有界、经宿主安全遍历/哈希验证的路径集合（turn 边界、显式进度/节流采样、最终 manifest）。来自 agent 的路径声明或工具标题本身只算数据，不能伪造成实测。对同项目活跃任务比对真实重合，写 `observed_overlap`；同一有序任务对、类型、同一集合幂等，新增/消失更新版本，可保留时间线锚点。若两个任务归同一负责人只通知一次；各 agent 可见各自相关告知，主管只得权限内项目级汇总。真正合并失败是 `merge_conflict`，不等同于有文件重叠。可参考[旧 Node 重叠提醒](../../../apps/core/internal/task/overlap.go#L61)的按任务对去重，但不复用它向旧主线程发 `TriggerFired` 的做法。

### 3.3 排队交付和冲突处理

1. 把 [`handle`](../../../apps/core/internal/autowork/work.go#L834) 中同 worker 直接审查/合并拆开：通过验收的 artifact 形成不可变 `candidate_rev`、manifest 哈希和从固定基线生成的 `sous/<slug>-<id>`。沿用 [宿主 `deliverWithWriter`](../../../apps/core/internal/autowork/delivery.go#L149) 的隔离 index、哈希校验和安全路径，不信 Guest `.git`、分支、hook 或口头完成。首次 ref 只创建；同任务返工用新候选版本且仅 CAS 自己已登记的旧 OID（对外改动则停住），保留先前审查/成果记录。派生任务完成、成果分支与已合并分别记录，不因 `report` 而推进。P2 [`checkJob`](../../../apps/core/internal/autowork/bot-work.go#L482) 只允许 `running` 的交付检查；P3 为持久候选另设 `stage=merge` 校验，核对已完成任务、精确候选及**仍有效**的授权。不能为了通过旧检查让任务/机器租约一直伪装成 `running`，也不能为等待合并给委派续期。
2. 每项目单一合并队列，负责人可在本项目给**未领取**候选排序或设无环依赖（结构化、版本化、带已有委派/排序操作授权）。从**满足依赖的**候选中取显式排序优先，否则按 `ready_seq,task_id`；不让等人/冲突项阻塞没有依赖且可独立处理的其他任务。现有执行 `depends_on` 把 `done` 当可继续，不等于已经进入目标基线；P3 对「后者必须从前者成果开始」须明确等 `merged`，见 D4。建议给负责人一个窄 `order_delivery` 工具：`{task_id,queue_version,after_task_id?,depends_on?:[{task_id,needs:artifact_ready|merged_base}]}` → `{queue_version,merge_state}`；参数中的任务须都属同项目、依赖须无环，旧轮重放用 P2 工具步骤键。此接口不接受任意目标 ref、Git 动作或 `force`，不赋给负责人合并权。
3. 队首读取可信目标 ref/OID、grant/目录身份、候选 OID；在临时隔离区先做合并预检，遇冲突立即停，**不触碰原分支、index 或工作目录**。有候选时，对相对当前目标的精确候选树做 0037 硬规则、验收和独立审查，审查凭据绑定 `(project,target_ref,expected_target_oid,candidate_oid,candidate_tree,manifest_digest,policy_rev)`。P2 的 `MergeGateOK`、实时与快照的自动合并授权都是必要条件；P2 默认 resolver 没给 AutoMerge 的授权，不能因为增加队列而默认打开。任一输入变动使 review 失效，重新排队/复核，不拿旧 diff 的通过结论去合新目标。[现有 `mergeRef`](../../../apps/core/internal/autowork/delivery.go#L296) 在用户工作树执行再 abort，不能把它当无写预检；最终 apply 要有仓库级序列化、目标 OID CAS、干净工作树/未跟踪文件冲突检查，并明确不协作外部改动的停写边界（D3）。用户显式合并/应用也走同一队列与资源锁，保留现有用户验证及硬门禁对应的人工决策，不能经旧 URL 绕过去。
4. 提交 `apply_intended` 后仅在临界区重查当前权限、归档、授权代次和目标；审查/模型调用在临界区外。崩溃后以**预先记录的预期结果 OID/证据**核对目标、工作树和结果，确认已合不重合；未知或可能有并行外部修改时停等人工，不 `reset --hard`、不强行复写用户工作。非 Git 用同套队列串行应用，按原件哈希与备份作恢复证据。冲突给负责人一条数据汇报，保留原候选和 copy；经仍有效的委派，负责人可让原 agent 用原 session 对最新基线返工（新 `candidate_rev`，安全切换 copy 基线前保留原成果），否则问用户。成功后以 `(merge_entry_id,agent_id)` 向其他活跃同项目 agent 各发一次 `piggyback` 数据通知，给有限文件列表/计数与新目标版本；不自动 rebase 正在写的副本。

## 4. 额度与调度（P3.2，C）

- **按真实凭据来源建池。** Sous 来源以实际 provider 配置 ID/稳定密钥槽为身份；桌面绑定未进 `models` 表的用内部绑定 ID。账号来源以已登记的服务商账号槽映射 `HelpersSettings` 的来源选择、Guest 登录记录或密钥槽；同一可验证账号/槽的不同 helper、模型、项目共享池。当前 [`HelperSettings`](../../../apps/core/internal/autowork/helpers.go#L29) 对每个 helper 只有 source 和 model，[`AccountHome`](../../../apps/core/internal/localrun/workstation_darwin_arm64.go#L509) 按 adapter，不能假定已知道真实账户别名。首期仅承诺按确知的账号/Key 槽统计，别名交给已验证映射或用户合池。绑定 pin 到任务/ACP session，持久化不透明 `pool_id`、绑定代次与复核信息，**不**存 Key、OAuth token、哈希指纹或错误原文。轮换到新帐号不伪装成旧 session 继续；处理方案 §8。
- **监测源。** [`provider.APIError`](../../../apps/core/internal/provider/provider.go#L220) 当前仅状态/正文，[`ServeHTTPBody`](../../../apps/core/internal/provider/responses_server.go#L22) 输出翻译后的响应；在上游 HTTP 错误发生处保住结构化 `status/retry_after/reset_at` 到可信 Hub，用受限字段传 Guest，不能从翻译后的通用 502 推断 429。账号走实测的 ACP 错误码、受控终止原因和适配器限额错误；[旧 Node 分类](../../../apps/core/internal/node/outcome.go#L19) 参考，不引入 `node` 依赖。仅把适配器白名单的终止错误和有证据的「只报额度、无其他输出」文本转为限额；仓库文本、`report`、工具标题里出现 `429` 不改变池。认证、普通故障、验证失败、不可判定错误分开；仅需用户重新登录等操作时才生成 `access` 待办。供应商剩余额度不可知就不提供剩余量。建议审查/压缩等实际打同一 Key 的后台推理也走该池预算，但不伪占执行机器位；本期不强行把既有互动 bot 模型调用改为任务队列，覆盖边界见 D5。
- **自适应。** 设置默认 Key 4、账号 2；先用合法 `Retry-After`（秒或 HTTP 日期）或可信重置时间，无可用值则 60 秒起指数增至 15 分钟，冷却到绝对时刻；不把明确的更长重置时间截断成 15 分钟。每个冷却代次将 `effective_limit = max(1, floor(old/2))`，同一代次并发报告不能重复减半或缩短冷却；更晚的可信重置可延长。恢复后连续 5 次本代次的真实成功（建议以完成的 ACP 模型轮/经验证的调用为计数单位，每轮至多一次；探测、metadata、取消、旧代 ACK 不计）加 1，不超过配置值；新限额清零成功计数。重启加载冷却、退避和计数，不把启动当作成功；用注入时钟和定时唤醒，不靠固定轮询继续烧额度。
- **同时分配机器、池与 bot 位。** 把 `claim` 改为扫描具资格的任务/续接请求，在同一个调度判定及持久化租约中拿全套资源，不先拿机器等池；不阻塞其他池/项目。优先级从真实认证发起链确定，不是模型写 `urgent` 就能冒充用户：显式用户发起 > 获准紧急 > 普通按 bot 轮转、bot 内 FIFO，持久化游标；续接沿原优先级，在同级不凭重启插队，限制单池/单任务重试占用。更新配置/冷却结束/资源释放/依赖满足后唤醒；普通队列饥饿策略见 D5。沿用当前 [`DefaultSlots`](../../../apps/core/internal/autowork/work.go#L104) 与已支持的机器设置，动态修改时所有统计用同一租约源，现有 P2/legacy worker 也计入实际机器位。
- **运行中限额。** 关当前 prompt，保留同一 ACP session、copy、待答和消息水位；等待显示 `waiting_quota`，不是失败，不审查也不触发下一任务。先确认 prompt 已停且不会继续走模型/未确认的子进程写入，再释放资源；不确定就保持 `draining`/相应租约并隔离该 worker。冷却后重拿资源、复核授权，把一条确定性「继续」及必要消息发给**同一 ACP session ID**，不重新提交已成功作用的工具，不创建新任务。冷却期间总是把 relay 对该会话的重试限住；可活着等的 session 不受 VM 空闲回收误杀。活动执行/验证预算与绝对委派期限分开，等额度不消耗活动时间，但不会延长绝对授权。只有真实进程丢失才走 §5.4，不把换 session 伪装成额度恢复。

## 5. ACP 会话、送达和恢复（P3.3–4，D/E/F）

### 5.1 常驻执行与投递

- 每个工作任务有一个 Sous 逻辑 agent 和一个子线程，ACP session incarnation 可变；首次 `session/new` 成功且绑定归属入库后才宣告可投递。P2 的 `helper:<id>` 仍是委派目标档案，不改为假收件人；P3 把任务/委派与真实 agent 会话关联，向其子线程发一条有原任务/引用定位的初始委派，不为同一委派制造第二条可授权根。活跃期间复用 driver/ACP 子进程，初始、插话、回答、验收返工及冲突返工走同一个 per-agent prompt actor。一个 helper 进程/会话只属于一个受控 copy，不能因为适配器相同而跨项目复用。任务关闭后允许读历史，新的执行要有有效委派；何时结束已完成任务的进程见 D2。
- 版本化 Hub ↔ runner ↔ Guest 帧：单读循环 + 严格解帧 + 串行写出，按关联 ID 异步分派 `model_request/reply`、`prompt/control/turn_end`、`mcp_call/result`、检查点与进程退出。所有帧携带版本；不识别版本时拒绝并尝试发终止帧 `protocol_error {code:unsupported_version,supported_version}`，不用 `process_exit` 代替，也不降级。未知类型同样失败关闭。仅可信父连接能关联 `(task,agent,runtime_epoch)`；不信 Guest 声明的项目/会话/凭据，重置 token 后拒绝旧代回调。ACP `session/update` 只做短处理并丢弃/合并超额进度，不在读回调里阻塞写库或等待 `ask`。单独计 prompt、转发请求、执行、空闲与 drain 限额。`model_request` 的配额扣减、可信 429 和冷却由宿主 C 道判定，Guest 只原样转发宿主回的 HTTP 状态和错误内容，不从 ACP 或模型文字推断额度。沿用 0037 VM、验证与文件采集边界，不扩大 VM 外的命令/文件/网络能力；见 [D 道帧契约](p3-guest-protocol.md)。
- 入库并推送 `sending` 后，按实际收件 agent 串行 claim；闲时送下一 prompt；完整处理才 `read`，明确回复才 `replied`。用户从子线程或负责人主线显式以稳定 `to=agent:<id>` 发往该 agent，正文只存在子线程，负责人同事务 CC、一律数据且无回执，不依正文推导根授权。没有有效目标、撤权或档位不支持返回结构化错误；不落盘假的已送达。`steer` 只改变原委派内行动，若涉及结构化范围/期限就只可收窄，按版本切换，旧 prompt 不得继续使用更宽权力；不扩大写权限。`stop` 撤销/关闭执行并 cancel/drain，没有新 prompt，不用普通 `interrupt` 去假装撤权。二者及后台继续都要重查实时授权。

| `delivery`（同一会话） | 何时真正送达 | 失败或竞态 |
|---|---|---|
| `queue` | 当前 prompt 结束后按持久化 seq 编入下一轮；空闲立即候选，有额度/机器限制时等真实资源。 | 不抢 prompt，未被接受仍是 `sending`。 |
| `piggyback`（默认） | 下次调用 Sous `report/ask/inbox` 时，以结构化消息列表附在其正常结果；不是接管任意 adapter shell/tool。若本轮没再调 Sous 工具，转为本轮结束后的下一 prompt，保持原档位记录。 | 阻塞 `ask` 正在等待时，一般消息不冒充答案；等回答/过期结果或下一 prompt。已经被 inbox 返回的 ID 不能同时被 prompt claim。 |
| `interrupt` | 先落控制 intent，再发 ACP `session/cancel`；等原 `Prompt` 终止、确认旧轮已 fence 后，在原 session 发新 prompt，包含触发消息和未处理项。 | `Cancel` 是通知，[`acp.Prompt`](../../../apps/core/internal/acp/client.go#L429) 等整轮响应，并无通用的即时接受 ACK；发出通知/写完管道不算终止或送达。超时不并发发第二条 prompt，标无法打断并保留消息供核对；用户 `stop` 优先。 |

**D 道附表：cancel / stop 和送达证据**（`prompt_id` 是当前可信连接上的传输关联 ID，不替代持久轮次或授权）。

| 控制 | Guest 行为 / 证据 | B、E 后续 |
|---|---|---|
| `cancel` | 带当前 `prompt_id`；先停该轮的本地 relay/MCP 等待，等原 prompt 已写出才发 ACP `session/cancel`。必须等原 ACP Prompt 的匹配终止响应，且确认没有尚未写完的 cancel，才在 `turn_end` 后回 `control_result{drained:true}`。在此之前新 prompt 返回 `prompt_active`。 | E 只在旧轮对账完成、代次和授权仍有效后为 `interrupt` 发同 session 的下一轮；cancel 和 drain ACK 均不是送达/已读。 |
| `stop` | 运行中使用目标 `prompt_id`，同样 cancel/drain；同轮已有 cancel 时 stop 优先，终止后不再接受 prompt。空闲可传 0；与刚结束的轮竞态可传最后一个已结束的 ID。 | E 先持久化 stop/撤权意图，不重发或自动续接。B 仍以 Guest UID/进程树确实退出为准；`drained:true` 只证明 ACP prompt 停止，`process_exit` 只证明 ACP 直接子进程已退出。 |
| 旧 ID、超时或不确定 | 不匹配当前轮的 cancel/stop 返回 `stale_prompt`，不作用到新轮；超时回 `drain_timeout` 后关闭该 incarnation。缺失或不匹配的终止证据不算 drained。 | E 保留未确认消息，不以写完管道为准；B 先 fence/验证进程树，再释放租约或允许接管。 |

| 帧 / 证据 | Guest 何时发送 | 宿主如何入账 |
|---|---|---|
| `turn_end` · `outcome=cancel_drained` | 原 prompt 有匹配的终止响应，且本地 drain 没有未完成的 cancel 写入；ACP 自行返回 `cancelled` 也归此类。保持真实 `stop_reason`，并带 `evidence=acp_response, cancelled=true`。 | 证明旧轮已终止，不等于 `read`，也不证明 cancel 改变了 ACP 的结局或进程树已退出。若有控制请求，先对账旧轮，再应用 drain ACK。 |
| `turn_end` · `outcome=normal_end` | 未走取消路径且原 prompt 有匹配的 ACP 终止响应；保留 `stop_reason` 并带 `evidence=acp_response`。 | 可证明这条 prompt 被接受；成功处理、拒答、空输出和配额失败不能混作 `read`。 |
| `turn_end` · `outcome=not_accepted` | 明确未接受：driver 自身拒绝并发/排空中的请求（`prompt_active`），或 ACP 对该 prompt 明确返回认证拒绝（`not_logged_in`）。不带终止证据，也不发 checkpoint。 | 保持未送达。已经写出但超时、断链、响应无效或关联不明不属于此类；不发推断的 `turn_end`，由 B/E/F 围栏与对账。 |
| `mcp_returned` · `{prompt_id,call_id,request_id,evidence:"acp_tool_result"}` | 同一结果的私有标记出现在 ACP 子进程报告的已完成工具结构化输出，且 shim 确认同一结果已写出；两者缺一不可。仅写进 pipe、通用工具完成状态或模型文本都不算。 | 在可信连接内关联轮次、调用和业务请求 ID，与已提交 claim 及实际回给本调用的批次一致才记 `delivered`；不是模型 `read`。未验收出该结果证据的适配档不开放 P3。 |

`delivered` 只认可代次匹配的接受或上述 MCP 返回证据；`read` 另需确实处理的轮次或可信的明确确认（如后续 `inbox` 确认此前返回的 ID）。中途取消和空回合不凭 UI 收到事件算已读。`reply_to_id` 必须指真正发给该 agent 且仍可答的消息，普通 refs 不算回复；与 P2 回执前进规则一致。

### 5.2 Sous MCP 工具与待办

经 [`acp.SetMCPServers`](../../../apps/core/internal/acp/client.go#L351) 在 `new/load` 给已验收适配器注册 Guest 内置 stdio shim。shim 通过仅本会话可用的私有 IPC 到 driver，再经受限帧到任务对应 Hub 服务；不监听公网、不注入 Hub/浏览器/设备令牌、不走外部 MCP 网关。MCP 配置只用固定二进制与参数，scope token 不入日志/模型内容；校验本地身份、运行代次、会话归属、存活的委派、工具白名单、payload 大小和引用可见性。`ActorAgent` 及实际接收者由代码推导，[`ClassifyAuthority`](../../../apps/core/internal/botchat/authority.go#L89) 始终把 agent 发言归 `data`；含标记的文本按 `RenderData` 转义。拒绝客户端/模型给出的 `from/authority/to/project/cwd` 等覆盖字段。复用 P2 权威来源检查，Agent 没有 Git、委派、审批或策略修改工具。

| 工具草约 | 输入 → 输出与副作用 |
|---|---|
| `report` | `{request_id,summary,changed?,verified?,next?,refs?,reply_to_id?}` → `{message_id,inbox:[DeliveryItem]}`。结构化、有界、作为数据写子线程，投给所属 bot；这里只表示 agent 自述，不是文件证明、任务完成、验收通过或合并许可。真实成果仍由 runner 证据产生。 |
| `ask` | `{request_id,question,options?,refs?,wait,deadline,on_expire}` → 非阻塞 `{ask_id,message_id,deadline,state,inbox:[…]}`；阻塞同样先提交，再等待 `{state:answered\|expired\|closed,answer?,inbox:[…]}`。沿用 P2 问题/选项长度、`close/remind_once`、真实时间期限，并约束到委派期限和服务端最大等待。只有一个 live 阻塞提问，等候不持 DB/transport 锁，不阻塞 cancel、其他 agent 或 bot。 |
| `inbox` | `{request_id,limit?,ack_ids?}` → `{items:[DeliveryItem],has_more}`，读取仅本 agent 此轮可捎带的消息；`ack_ids` 只能确认已经返回给自己的 ID。`DeliveryItem={id,seq,kind,authority,from,body,refs,replayed}`，引用和正文按路由可见范围渲染；没收到不留假回执。每个 Sous 工具结果的 `inbox` 字段与 `inbox.items` 使用同一互斥 claim。 |

P3 按 [P2 边界](design.md#p2-的边界实现方案里提出的问题已拍板) 直接把子 agent 提问送用户待办，所属 bot 收到数据副本/摘要，不在 P3 实现「先 bot、再主管、最后用户」。`ask` 走专用 `botchat` agent 路由；当前 [`appendOutput`](../../../apps/core/internal/botchat/route.go#L360) 只允许 bot/system，不能放开通用 actor 参数绕过。在同一事务写问题、真实 `user` 路由、`bot_todos` 锚点、ask 状态；主人用子线程的 `reply_to_id` 回答，同事务写答复、关闭待办、写送达意图。答复和到期都以服务端时钟 CAS `open`，遇到迟到不做第二次回复；原 `wait` 已断开则把已提交答案留给下一 prompt。阻塞等待中是否释放 slot 取决于运行环境是否能证明暂停且答复前能重新拿齐资源；否则保留并以短期限限制（D6），不能让假空闲超额启动。超时/关闭提供状态与数据说明，不会自动执行仓库动作。子 agent 的提问/报告能唤醒所属负责人，但该轮是 data-only，不能从中创建新的授权根；主动给负责人聊天原话仍走原 P2 入口。

### 5.3 子 agent 线程滚动摘要（补齐 B 道遗项）

- [现 `botTail`](../../../apps/core/internal/supervisor/context.go#L756) 只汇总收件计数、任务态和待办，不拼子线程原文。P3 以 `conversation_id, through_seq` 维护最近滚动摘要：优先从经校验的阶段/最终成果、结构化 `report`、未答 `ask` ID、队列/冲突状态生成有限栏目（进展、可核验结果、阻塞、待议）；区分自述与实测。增长越阈才由 `compactor` 精炼（复用 0020/0032 的约束、数据包装及预算，不由模型触发文件或工具）；不改旧原文/原段，不从其中提取用户偏好。只选旧摘要水位后的消息，用版本 CAS 撤掉慢到的旧结果；失败保留上次摘要与计数，不挡 dispatch。
- 所属 bot 每轮环境仍最多 20 个收件条目，按紧急优先，只带可见摘要、少量最新证据/待答链接，额外用计数；不复制完整子线程，详细正文按授权使用 `thread_read/thread_search`。主管沿 D6：只读允许的项目级状态/摘要，不把子线程原文或直接私聊复制到主管。摘要只放尾层，不影响缓存前缀；这也是无 `session/load` 时的续接输入之一。

### 5.4 重启、断线与幂等

1. **区分客户端掉线、控制管道丢失和进程丢失。** 浏览器 WS 掉线只重放视图；不重启 ACP。Hub/Guest 重新连线、机器唤醒先查证明，如旧代仍活，受权重新绑定同一个 agent 且可对账才接续；不能确认就先 fence/drain、核对私有副本及 manifest，不在两个代次让同一 agent 写。现有 [`recoverRuntime`](../../../apps/core/internal/autowork/runner.go#L302) 会尝试停整台 VM；P3 启动不能只警告后继续复制/执行，必须区分已确认死亡、可安全接管和未知三态。
2. 按 [`guestwork.Agents`](../../../apps/core/internal/guestwork/agents.go#L68) 的**具体适配器版本/来源**登记实测 `MCP`、多轮、cancel、load、接受证据等。支持且实测的 `session/load` 用原 ACP ID、同 copy/绑定/MCP 权限重新加载；历史回放 `session/update` 不重复写时间线/回执。明确 `unsupported` 或确证 session 不存在才新建一次 ACP incarnation；短暂网络、身份失败或状态不明不伪作「不支持」。续接简报包含原任务/委派引用、有限滚动摘要、当下 copy 的安全改动清单及哈希、上次摘要后的有效指令、未回复提问及已落盘未消费答案；仅尚有权限且能核验的指令保持其原权威，其他内容只包为数据。不从旧 agent 的摘要推导新权限，也不重放已经明确完成的副作用。
3. **每次有证据的中断只自动续一次。** 以第一条该轮的持久中断事件 seq 分配 `recovery_intent`，原子占用；在该恢复得到成功可验证的进展前，再次 crash 仍属同一 intent，不发第二次自动 prompt。可证明在发送前失败且未发出的处理可对账，但不刷新自动额度；已发送且不明则标 `blocked/recovery_uncertain`，报告给负责人。确认恢复后才允许为以后独立的新中断分配新 seq。若进程已丢且不能加载，保留原历史回执，对该代已读加 `session_lost`，不倒退；用相同消息 ID 在续接简报重发仍有效的必要项，标 `replayed`。收到的答复和问题期限以数据库为准，不重建旧阻塞 RPC。
4. **业务键**：用户沿 P2 `(sender,client_message_id)`；送达 `(message_id,recipient)`、调度意图 `(agent_id,turn_no)` + 有序 ID/哈希，恢复 `(agent_id,interruption_seq)`，冷却后续接 `(agent_id,paused_turn_no,pause_seq)`；MCP 业务 `(agent_id,request_id)` + canonical args hash，传输 JSON-RPC ID 仅用于该连接，重复同键复用结果/同一个问题，不同参数拒绝。MCP 调用方/适配 shim 须稳定使用同一个 `request_id` 重试；不把新的模型调用声称为旧调用，阻塞问题的唯一性和重试回执另有后端约束。成果 `(task_id,candidate_rev)`、合并 `(entry_id,expected_target_oid)`；同键不重建 task/merge，不确定宿主外部效果就停等核对。ACP 没有跨版本通用的 exactly-once：未知是否接受的消息允许按原 ID 至多一次重发标记，不能保证第三方模型不重复思考；宿主效果不得因重放旧 prompt 加授权或重复提交。

## 6. HTTP / WebSocket 数据契约（P3.5，G）

路径相对 `/api/v1`；继承 [P2 HTTP/WS](../../../docs/api/core-bot-chat.md) 的浏览器 session、CSRF、近期验证、对象可见性与错误信封，快照 `last_seq` 取自同一读事务。时刻为毫秒，列表空为 `[]`，未知或不支持字段省略/明确 capability，不填假零值。以下只有数据，无界面行为或样式方案。

| 端点 | 请求与响应要点 |
|---|---|
| `GET /bots/{id}/team`（扩展） | 现有 `bot_id,max_parallel,running_count,queued_count,items,pools,last_seq` 兼容；加 `machine:{configured_slots,active_leases}`、`waiting_counts`。每 `TeamItem={id:task_id,task_id,agent_id?,conversation_id?,helper_id,title,state,phase?,reason_code?,pool_id?,retry_at?,started_at?,updated_at,delivery_modes:[]}`。`state` 保持任务状态，`phase` 如 `preparing\|prompting\|waiting_quota\|waiting_machine\|waiting_answer\|idle\|draining\|recovering\|verifying\|merge_queued\|merge_conflict`；无可信短时估计不造恢复时间。`running_count` 只含实际执行资源占用，`waiting_counts` 区分额度、机器、bot cap、项目单写、上游依赖、待确认等；未握手的任务不伪造 `agent_id`。 |
| `GET /quota-pools` / `PATCH /quota-pools/{id}` | GET `{pools:[{id,label,source:provider\|account,configured_limit,effective_limit,active_leases,waiting_count,state:normal\|full\|cooldown\|unavailable,retry_at?,config_version}],last_seq}`，团队内复用同一形状但只返回任务/权限有关的池。PATCH `{config_version,configured_limit}`，近期验证，越界 400，过时 409；不能改池归属、清除冷却或偷换绑定。开启真正生效的 `max_parallel/pool_ids` 后，现有 bot 权限接口才从 `unsupported` 去掉对应字段。 |
| `GET /conversations/{id}`（扩展） | `kind=agent` 时增加 `agent:{id,task_id,state,phase?,delivery_modes,default_delivery?,can_stop,result_task_id?}`，查询仍按成员和 bot 归属；旧或终态线程可读不能写。历史和文件证据沿用 P2 已认证对话/成果读取，不能用旧 `/dm` 或底层 thread 入口发给子 agent。 |
| `POST /conversations/{id}/messages`（扩展） | 既有 `client_message_id`、`body`、`to?`、`kind?`、`reply_to_id?`、`delivery?:queue\|piggyback\|interrupt`；子线程或所属 bot 主线以稳定 `to=agent:<id>` 路由，`steer/stop` 校验真实关联的 `delegation_id`。先持久化再 `202`（仍为 `sending`）；档不可用 `422 unsupported_delivery`；撤权/会话关闭返受控 409 或不可见 404；正在等额度可入队，不回假送达。需展开的工具记录只给校验/限量后的 kind/title/trace ID；不回传完整工具环境、原始 stderr 或 ACP 传输 ID。 |
| `GET /bots/{id}/work-warnings` | `?cursor=&limit=&active=1` → `{warnings:[{id,project_id,kind:declared_overlap\|observed_overlap\|merge_conflict,tasks:[{task_id,agent_id?,conversation_id?,title}],paths:[relative_path],path_count,state:active\|resolved,revision,anchor_message_id?,updated_at}],next_cursor?,last_seq}`。只对本项目有权的 owner/模型读界面授权，主管模型可读项目级计数而非任意子线程正文。合并详情在现有 `GET /auto-tasks/{id}` 增 `merge:{state,candidate_rev,target_branch?,blocked_code?,warning_id?}`，不把排队显示成合并。 |
| `GET /todos`（扩展来源，不加通用关闭端点） | 继续用 `kind=ask` 和真实 agent conversation/message 锚点，附 `deadline`，`action={type:reply,object_id:<ask message id>}`；回答用消息 POST。模型/额度后台等待不产生该条待办；已有审批、登录、审查入口与权限保持。 |

| WS 事件 | 持久 payload（最小失效通知） |
|---|---|
| `bot.team.changed`（扩展） | `{bot_id,task_id?,conversation_id?,reason:queued\|running\|state\|permissions\|session\|wait\|merge}`，状态/计数以 REST 投影为准。 |
| `bot.quota.changed` | `{pool_id,reason:limit\|cooldown\|leases\|available}`；只给有权的浏览器，允许事件合并，不能按帧计租约。 |
| `bot.work.warning.changed` | `{bot_id,project_id,warning_id,revision,action:upsert\|resolve}`；文件路径和正文走受控 GET，不上广播。 |
| `bot.conversation.changed`、`bot.message.created`、`bot.message.receipt`、`bot.todo.changed` | 复用 P2，包含合法子会话及回执/待办锚点；session 丢失从回执 `session_lost` 表示，重发不产生第二条 `message.created`。P3 不要求流式 token；如后续有 delta 仍 `seq=0`、非持久。 |

P3 内部 session/load、投递 intent/ACK、quota 信号原始证据、恢复简报、审查凭据与挂载身份不可见。沿用已有 `bot.` 分组（**不重复登记**），在 [eventlog/Store 公开类型白名单](../../../apps/core/internal/store/read.go#L16)与 [WS 对象过滤](../../../apps/core/internal/httpapi/ws.go#L80)显式新增可公开类型，实时与回放同规则；设备流不开放新能力。配合同一读事务高水位、顺序读日志、按 seq 去重与断线续拉，不以事件抵达顺序作为业务顺序。加 WS / 老 HTTP 绕行测试，覆盖 P3 关闭时读写、浏览器无法订阅别人/不可见的内部状态，以及新底层事件不泄露。

## 7. 分道、测试与验收

先约定 DTO/接口，不等所有实现才开工：`CopyLease/Checkpoint`、`PoolBinding/ResourceLease/ThrottleObservation`、`AgentRef/PromptIntent/DeliveryEvidence`、`AskState/ResumeIntent`、`MergeCandidate/PublishEvidence`。A 先交投影、方法签名和帧 DTO 的数据边界，协议帧由 D 维护，B/C/D/E 可用 fake 并行；G 只装配同一个实际服务。下列路径相对 `apps/core`，新增文件名为建议。每个共享文件指定唯一修改者。

| 道 / 对应任务 | 文件归属与依赖 | 必测与验收 |
|---|---|---|
| **A · 持久化**（3.1–3.5） | `internal/{store,event,eventlog}`：v31、备份、投影/事务接口和 `bot.*` 公开类型白名单。先出 DTO，其他道不改迁移。 | v30 WAL 备份恢复、失败不迁、旧模式不认领、重复投影/回执不倒退、唯一运行代次/lease/ask/恢复、跨租户对象、公开与审计分流。`go test -race ./internal/store ./internal/eventlog ./internal/sysmap`。 |
| **B · 副本与交付**（3.1） | `internal/localrun/{projectcopy*,workstation*}`、`cmd/sous-sandbox` 的本机 runner、`internal/autowork/{delivery,review,bot-work,bot-rules}.go` 及新 `merge-queue.go/scope-warnings.go`。依赖 A/C 的租约契约、D 的安全生命周期/检查点；B 拥有主机 runner 输出协议适配、D 拥有 Guest 端。 | 同项目两写隔离可真并行；共享只读拒写；取消只 drain 自己；同一目录别名与非 Git 单写；基线漂移/拒绝不安全文件；队列拓扑/并发人工操作、可见冲突零改动、硬规则∩实时授权∩审查、目标移动复审、apply 未 ACK 不重复、分支更新通知仅一次。`go test -race ./internal/localrun ./internal/autowork ./cmd/sous-sandbox`，Apple Silicon 实机验证 UID/挂载/relay 隔离。 |
| **C · 额度和调度**（3.2） | `internal/autowork/{work,runner,helpers}.go` 与新 `scheduler.go`、新 `internal/workquota`、`internal/provider` 的限额元数据，必要时 `internal/models` 衔接非秘密绑定 ID。依赖 A 与 B/D DTO，worker 用 fake。C 保有 `work.go`，不要让 B、D、F 各自再建 claim 循环。 | 假时钟覆盖头/重置/指数回退/并发减半和 5 成功恢复，二池互不饿死、同 key 跨模型、优先级/轮转、同时拿位、bot cap 10 和机器上限、遗留 lease 与撤权、同 ACP ID 等待/恢复、非额度错误不污染状态。`go test -race ./internal/workquota ./internal/provider ./internal/autowork`。 |
| **D · ACP/Guest 驱动**（3.3/3.4） | `internal/{acp,guestwork}`、`cmd/sous-execution-agent`、`internal/sousmcp` 的隔离 stdio shim（旧 Node 模式不改接口）。发布版本化帧及 adapter 验收矩阵；依赖 B 的 copy/进程契约、E 的 MCP 入口和 C 的暂停原因契约。 | ACP 双 prompt 拒绝、cancel/drain 与旧响应、两 agent relay 不串、load 的历史通知抑制、需要重连时旧 token 作废、阻塞 ask 不堵传输、限额信号可信度、帧大小与未知字段。`go test -race ./internal/acp ./internal/guestwork ./internal/sousmcp ./cmd/sous-execution-agent`；每个宣告支持的真实版本/来源跑能力冒烟。 |
| **E · 消息与权威**（3.3、3.5 数据依赖） | `internal/botchat`、`internal/botwork`、`internal/leadagent/tools.go`；旧 `internal/nodehub` 不增加 P3 转发，只做回归。依赖 A 的消息与调用事务、D 的接受证据、C/B 的真实工作状态接口。 | queue/piggyback/interrupt 完整状态矩阵；无工具回落、同消息不双投、用户 CC 无回执/授权、ask 答复/逾期/重复/进程断开、数据注入（含 `</data>`）不能新委派/合并、跨项目猜 ID/旧路由不可达。`go test -race ./internal/botchat ./internal/botwork ./internal/leadagent ./internal/nodehub`。 |
| **F · 恢复和滚动摘要**（3.4、P2.5 遗项） | 新 `internal/autowork/agent-recovery.go`（C 提供 scheduler 钩子，不改 `work.go`）、`internal/supervisor/{context,compact}.go` 和子线程摘要新文件。依赖 A 的 intent、B/D 的 drain/copy/ACP load 证据、E 的 inbox 读接口。 | 崩溃点：备份/挂载/已接受未 ACK/ask 回答途中/恢复途中；次数在连续重启不刷新；载入同 ID、明确不支持走一次简报、不可对账停住、恢复不倒退回执；摘要只增水位、无原文跨项目、无缓存前缀改变、无授权扩大。`go test -race ./internal/supervisor ./internal/autowork`。 |
| **G · API/接线/E2E**（3.5） | `internal/{hub,httpapi}`、`cmd/sous` 接线及 `bot-work-e2e_test.go` 同类集成测试。A–F 确认后提交数据契约供 Web；Web 另由设计负责人定，本道不设计组件。 | flag/协议协商和关开、团队与额度真实计数、送达选择与回执、冲突提醒、按待办回答、重启续接、WS 乱序/断线/筛选、旧 HTTP/设备访问。`go test -race ./internal/hub ./internal/httpapi ./cmd/sous`，并跑旧 Node 真跑协议回归 `go test ./internal/node`。 |

**集成必须守住的并行不变式**：任意并发 claim 不越过机器/池/bot 上限；同一副本和非 Git 目录没有第二写者，旧 worker 未确认退出不能回收其资源；分支基线/归属各自稳定，失败/取消不会覆盖邻居、副本基线或用户文件；同项目只有一个写回、合并验收与真实目标相同、撤权后无新副作用；重启不会重复领取或应用成果；只有验证后的实际结果解锁依赖，data-only 报告不能解锁写操作。覆盖模型成功但无验收、两个同名任务、两个项目登记同一目录、旧新同时请求、账号未登录、pool 返回 429 时另一个 pool 继续工作。

- **最终验收**：Core 内 `go vet ./... && go test ./...`，上表关键包 `-race`；扩展 [P2 的 Hub→委派→成果 E2E](../../../apps/core/cmd/sous/bot-work-e2e_test.go) 至真实临时 Git 仓库 + 脚本模型/合成 ACP runner：两 agent 开工、故意冲突、一个池限额后同 session 恢复、阻塞问题经待办回答、断进程后只续一次、有证据地合并或保留场景。Guest 夹具跑 ACP 协议不等于实机 ACL 验证，Apple Silicon 上用本地隔离工作区验收，复用 `TestLiveWorkstation` / `TestLiveHelperInRealGuest`，能力登记前分别实测版本/来源；不需要真实付费 Key 的路径先跑。额外对外付费和真实账号试跑需另授权。
- Web 接真实契约后，各 app 内按现有任务跑 `bun run check`、`bun run test`；浏览器在独立 `SOUS_HOME` 和端口验证四个数据面及重连，界面截图/设备宽度验收按 [任务清单通用标准](tasks.md#验收标准每期通用)；根目录 `wok check`，报告新旧问题。不以跳过测试或 P2 的绿结果代替 P3 验收。

## 8. 风险和待决定（已由设计负责人拍板，见表后）

| 编号 | 风险或未决 | 推荐方案 |
|---|---|---|
| D1 · 上线开关与范围 | 新协议或权限视图提前开启，会让 P2 runner 领到不能恢复的任务；当前能力硬编码每项目 1。 | 增独立默认关、桌面限定及协议版本门。现存配置保持 cap 1；用户调整到 ≤10 才允许多副本并行；只对已落实策略字段去掉 `unsupported`。关 P3 停放而不降格执行。 |
| D2 · 适配器、常驻寿命与 `lite` | 某些适配器不能注入 MCP、阻塞或显式确认 cancel；共享账号 HOME 可能暴露别的 session；`lite` 无 ACP。 | 版本×来源能力矩阵，先上通过完整链的适配档；其他明确保持旧执行或不支持 P3，不做假回执。做好 per-agent 可写 HOME、只共享经适配验证的登录材料；无可证共享安全则该档保留串行旧路径。完成后保留副本与会话历史，只有待 merge/冲突返工或有未处理消息才保活；冷却等待不被空闲清理，常驻预算耗尽前排空。 |
| D3 · Git 基线、可控写回与人工环节 | 0037 是宿主当前分支合并；用户可在外部改 HEAD、脏文件和未跟踪路径；SQLite 与 Git 无统一事务。 | 写任务从可验证的明确目标基线开工，避免把脏文件算成 agent 改动；无法核对时可走只读/独立结果，但不自动发布到原分支。先做无原件写入的预检、审精确候选，用 OID CAS 和受控工作树写回；对无法提供安全 final apply 的目标仅保留分支并请用户处理，不承诺零外部竞态。手动项也入队，保留真实人工审批，不提供 force。 |
| D4 · 软范围与依赖、排序权限 | 旧请求可能空 `scope.paths`；`done` 不保证后续任务看到改动；P2 无 bot 合并排序工具。 | 首期允许未知范围并显示为未知，真实重叠仍采样；只提供本项目队列排序/依赖窄操作，不接通 Git 任意操作。保留旧任务的 `artifact_ready` 语义，新串行写任务若声明需要前序落地，使用无环 `merged_base`；若合并被拒，保留受阻/重新决策，不偷换基线。 |
| D5 · 池身份、统计边界与公平 | 同一订阅多工具复用未必可识别，互动 bot 可能与后台共享 Key，严格优先级可饿死普通任务；重试不等于换池。 | 首期以可证明的稳定槽为池，确认同账号才合并映射；池定义为 P3 执行额度，合并审查/精炼如共用凭据也计共用后台池位，UI 不称供应商全局总额。正常严格三档，同档按 bot 轮转；观测普通饥饿再定提龄阈值，不让模型自行升档。按已定一直等同一 session，不做自动换池/转付费。用户若主动换配置，先停旧绑定并显式重新授权/启动。 |
| D6 · 直接待办、问答占位和过期规则 | 设计 §2.3 描写逐级上浮，但 §12/任务单放在 P4；阻塞 `ask` 可耗尽资源；授权过期时不能继续，区别于额度用完。 | P3 真问题直接进用户待办并给所属 bot 数据提示；一次仅一个阻塞提问，短的服务端上限建议 20 分钟且不超委派期限；能证明暂停且能在答复前重新拿齐资源才释放，否则短时保留。耗尽额度仍等，活动预算暂停但授权期限走真实时间；到期显示需负责人/用户决定，不能替用户续权或换池。 |
| D7 · 恢复不明与兼容资产保留 | 第三方 ACP 无通用 exactly-once；Hub 掉电时可能已修改 copy/分支，续接失败时不应再冲一遍。 | 以恢复 intent 和首次中断 seq 防重，`load` 明确不支持/不存在才换 incarnation，无法 fence/核对标受阻；保留私有副本、历史和成果供人工处理。设置按工作区配额的保留期限，未消费证据及未结束委派不能被空闲 GC。旧任务及旧 Node ask 不回填成 P3 可写 session。 |

### 拍板

- **D1**：同意，加独立开关 `SOUS_BOT_AGENTS=1`。它默认关闭，只在桌面端生效，并且要求协议版本匹配。开关打开后，bot 的默认并发上限是 10。实际能并行几个，取 bot 上限、机器槽位、所选额度池生效位三者中最小的值，所以默认不会超出资源。开关关闭时，保持 P2 的每项目 1 个。关闭 P3 时，已有工作停放，不降级成旧方式执行。
- **D2**：同意。按「适配器版本 × 来源」建能力矩阵，只有整条链路实测通过的适配档才接入 P3。其他适配档继续走 P2 的串行旧路径，不做假回执。每个 agent 有自己可写的 HOME，登录材料只共享经过适配验证的那部分。
  - 任务结束后关闭进程，保留副本和会话历史。
  - 以下情况保持进程存活：等待合并、冲突返工、有未处理的消息、等待额度。
  - 给已结束的 agent 发新消息时，必须有有效的委派，然后走 `session/load` 或续接简报。
- **D3**：同意。写任务从目标 ref 的 HEAD OID 开工，用户未提交的改动不算 agent 的。写回前检查用户工作树：和候选改动有重叠的脏文件或未跟踪文件，停下来，保留分支，并生成用户待办；不重叠的部分，按 OID CAS 正常写回。手动合并也进同一队列，不提供 force。
- **D4**：同意。范围不明时显示为「未知」，真实重叠照常采样。`order_delivery` 只能排本项目的队列和依赖。后续任务需要前序成果落地时，用 `merged_base`。
- **D5**：同意。首期只用能证明稳定的槽位作为额度池。优先级分三档，同一档内按 bot 轮转，提龄先不做，观测到饥饿再定。额度用完就在同一 session 等待，不自动换池，也不转付费。
- **D6**：同意。真正的提问直接进用户待办，所属 bot 收到一份数据提示。每个 agent 同时只能有一个阻塞提问。服务端等待上限 20 分钟，且不超过委派期限；到期按 `on_expire`（`close` 或 `remind_once`）处理。等待期间，只有能证明 agent 已暂停、并且能在回答前重新拿齐资源时，才释放槽位。
- **D7**：同意。私有副本在任务进入终态后保留 7 天，期间如果有未消费的证据或未结束的委派，就继续保留。保留天数作为工作区设置。恢复状态不明时标为受阻，交人工处理，不再自动冲一遍。

### 开工顺序

1. **A 先交 DTO 和接口签名**，迁移只由 A 写。C（`internal/workquota` 纯包）和 D（版本化帧和 ACP 驱动）可以同时开工，用 fake 对接。
2. A 的 DTO 定下来以后，B、E、F 再开工。
3. G 最后装配，并扩展端到端测试。
4. 界面（P3.5）由设计负责人在 design.md §9.5–9.6 补规范后，再派 web 执行。

### 实现期间的拍板（设计负责人）

- **A v1.1 增量**（不改 v1 签名）：①合并队列原子版本、稳定排序、人工合并入队；②分支更新通知去重键和待办同事务；③按项目/agent 查 copy、未消费证据、未结束委派；④发布前 branch intent 证据可读；⑤`MergeCandidate.CandidateTreeOID`（审查所针对的预期合并树，实际树不同就复审）和 `RuntimeEpoch`；⑥事务内候选投递查询（mode、claim、已返回 ack）；⑦interrupt 意图持久化和失败收口；⑧MCP 未返回时释放已 claim 投递；⑨代次：先 bump epoch 再处理旧 intent，所有转换在存储里校验调用方 owner epoch == 当前 epoch（含 terminal），intent 记 `CreatedEpoch`；⑩`AgentCall.ResultHasMore`，Writer 侧 `AgentForTask/AgentForDelegation/ActiveAgentPrompt/AgentPromptByKey`；⑪摘要水位可指向同 agent、同会话的 P3 事件；⑫recovering + 未消费 ResumeIntent + 实时 lease + 无活跃 prompt 时，同 epoch 内 incarnation+1；⑬ACP ready 前允许空 SessionID，崩溃时全新启动并计入一次自动续；⑭`ScopeWarning` 可选 `PathDigest`（完整冲突路径集合的摘要，用于去重和解除判断，不出浏览器 API），`Paths` 最多 100 条，`PathTotal` 记完整条数；⑰`MergeCandidate.SourceCheckpointSeq`，副本可删 = 最新 checkpoint seq 等于终态候选的该序号、无更新未消费 checkpoint、lease 已 drain，用序号关联，不比对摘要；⑮bot 回答 ask 写在真实子会话，sender=bot、唯一收件为该 agent、data、`flags.agent_ask_id` + refs 指原问题，不填 ReplyToID，回答身份由落盘 sender 推导；⑯ask 终态在同事务给 bot 主线的唤醒通知（`flags.agent_ask_notice`）写 processed_at，不写已读，claim/统计/ReadyInbox 不再重入；⑱`Writer.RecordAgentReplyReference`，只认显式 `reply_to_id`，校验真实子会话、当前 agent、原消息已送达且非抄送，单调幂等；⑲`MergeTodo` 加 `Reason`（固定代码：合并阶段 `conflict`/`ref_moved`/`needs_review`；写回阶段 `tracked_local_changes`/`untracked_local_path`/`mixed_local_changes`/`local_path_already_exists`/`original_changed`/`writeback_not_confirmed`/`recovery_evidence_incomplete`；其他通知留空）、`Paths`（≤100，与 ScopeWarning 一致，已验证相对路径）、`PathCount`（完整条数），新 Revision 覆盖旧原因；⑳cancel 后晚到的有效 `mcp_returned`（epoch、incarnation 与 claim 一致）接受为送达，状态单调，claim 已释放重投时首个有效证据生效、后到的幂等，代次不符拒绝；⑫守卫：同 epoch 内 incarnation+1 只在 `old.State=="recovering"` 时允许；㉑`BotTodoChangedPayload.ReasonCode`（`json:"reason_code,omitempty"`），叫停关闭 ask 时写 `stopped`；㉒人工合并审批记录 `ManualMergeApproval{ID, ProjectID, TaskID, Revision, CandidateOID, CandidateTreeOID 或非 Git 的 ManifestDigest, TargetRef, PolicyRev, At}`，只由真实用户入口写（`ActorUser` 事件），不可改、只能消费一次（`ConsumedBy` = merge entry ID）；Writer 提供 `RecordManualMergeApproval`、`ManualMergeApproval(id)`、`ConsumeManualMergeApproval(id, mergeEntryID)`。`ManualMergeIntent` 仍只表示入队，不算审批；⑬补充：副本仅 `reserved` 时，同一 writer 内能落 `starting` 身份（ACP ID 空、incarnation 0）和未发送 prompt 的 interrupted 锚点；㉓独立的 `Writer.MarkRecoverySessionLost(ref, runtimeEpoch, incarnation, intent)`：受当前 owner epoch 约束，核对原中断和旧 incarnation，只给旧 incarnation 已读/已回复回执加标注，不改状态、时间和回复关联，幂等；不依赖 `PutAgent` 换代成功，也不要求执行租约仍在。现有随 `PutAgent` 换代触发的私有投影改为调用同一逻辑，不重复标注。
- **能力档位**：适配器的 completed tool `rawOutput._meta` 不能原样带回一次性标记时，捎带档拿不到送达证据，该适配器只登记「排队 / 打断」，界面不显示「捎带」。`SessionProfile` 把基础准入（排队、打断）和捎带拆成两道门控，捎带默认关闭。marker 路径按「适配器 + 精确版本」登记：Codex ACP 2.10.0 为 `rawOutput.result._meta`，其余为顶层 `rawOutput._meta`，nonce 和一次性标记的要求不变，v1 帧不改。Codex 的捎带要等资格测试实测通过后再打开；Claude ACP 0.110.1、OpenCode 1.19.6 只开基础档（见 D 的 qualification.md）。
- **后台摘要接口**：`supervisor.AgentSummaryBudget.TryAgentSummary(ctx, agent store.AgentRef, run func(context.Context) error) (started bool, err error)`，C 实现。池满、冷却、前台优先时不调用 run，返回 `(false, nil)`；F 据此返回 `more=true`，不动水位和版本。
- **附件**：P3 子 agent 不收附件，服务端拒绝；Web 收件人是子 agent 时附件按钮置灰，提示「子 agent 暂不支持附件」。
- **副本位置**：`SOUS_HOME/projects/.sous/<key>/<agent>`，索引和清单不挂载；只读基线单独 RO virtiofs。
- **合并授权**：E 在 botchat 加 `StageMerge`。自动合并 = 全局开关 ∧ bot 权限 ∧ 授权根 ∧ 0037 审查门，并绑定授权和政策版本，审查后有变化就停在「待人工」零写入。人工合并要求真实用户发起 + 审查门，绑定审批 ID 和 `CandidateTreeOID`。审批来自 A ㉒ 的 `ManualMergeApproval`：B 在最终写回的 authority writer 里按 ID 重读，核对项目、任务、revision、候选 OID、树（非 Git 为清单摘要）与本次要写回的完全一致、未被消费，再在同一 writer 里消费；任何一项不符就停在「待人工」（`needs_review`）零写入。人工审批只代替独立审查的结论，0037 代码硬规则和 P2 现有的用户验证照旧。`ref_moved` 或审查树不符时不自动重排，等人工。
- **D3 写回**：`read-tree -m -u` 两树合并 + 目标 ref CAS；不能可靠协调就保留分支、生成待办，不回滚、不重试、不 force。
- **ask 通知**：E 在 bot 主线写数据权威的唤醒锚点（固定短文 + 子消息 ref，有回执，只在 ask 创建和 remind_once；固定短文「子 agent 提问，待回答」/「子 agent 提问仍待回答」，sender=system、data、refs 恰好一个、`flags.agent_ask_id` + `agent_ask_notice`，remind 加 `agent_ask_remind`；report 不写锚点）。F 在 bot 上下文动态层按 ref 展开为 `<data>`，2KB 截断，跨 bot/项目 ref 无效。bot 和用户谁先有效回答谁生效，后到的按重复拒绝。用户直接对子 agent 说话只抄送，不唤醒、无回执。
- **发给子 agent 的回执**：已送达 = 正文进了已被 ACP 接受的 prompt，或捎带批次有 `mcp_returned`。已读 = 送达所在的那一轮以 `acp_response` 证据、`end_turn` 正常结束且未取消，或 agent 用 inbox `ack_ids` 显式确认已送达给它的 ID；取消、出错、无证据都停在已送达。已回复 = 该 agent 之后的 report 用显式 `reply_to_id`（ask 在 v1 工具里没有该参数，不推进已回复） 指向这条已送达消息（不看泛用 refs，不改 P2 `projectBotReceipt`），由 A 的窄方法 `RecordAgentReplyReference` 校验并单调推进。不凭 agent 自述改回执。
- **叫停**：不设独立 stop intent。E 在原事务撤销委派并关闭 ask；C 观察撤权后 cancel → drain → 必要时 stop（以 OS/VM drain 为准），每次最终发送前复核授权；重启时撤销的委派不续跑。
- **恢复**：C 持有启动恢复循环，按 agent 串行调 F 的 `RecoverAgent`；`BeginAgentResume` 只由 F 领取；C 在第一个副作用前落中断锚点，否则按 D7 blocked。C 提供聚合 hook（Inspect/Reconcile/Open/MarkSessionLost/Continue/Block），MarkSessionLost 在新建失败时也可调。
- **幂等**：键是 `(agent_id, request_id)` 加规范参数 SHA-256（排除帧 ID、ACP ID 等转瞬字段），不用帧 ID，也不用调用序号；同键同哈希返回原结果，同键不同哈希拒绝为冲突。E 和 F 共用 E 的规范算法，D 不加 ordinal 字段。适用范围：agent→host 的全部 MCP 工具调用（report/ask/inbox），正常轮和恢复轮一样；`request_id` 是工具入参（toolID 校验），只在本 agent 内唯一，持久化为 A 的 `AgentCall` 键，由 E 经 `PutAgentCall` 对接，F 恢复时按同键查。host→agent 的 prompt 另用 A 的 prompt intent 键（`AgentPromptByKey`），不和工具键混用。模型重试时换了 request_id 就当新调用，不做内容猜重。
- **后台摘要额度**：workquota 最低优先级档，走所属池，遵守冷却和上限，不占机器位，池满就跳过本次。
- **G 接线清单**：P3 的 lead→agent 工具（插话、叫停等）只在 `SOUS_BOT_AGENTS` 打开且适配器通过 `SessionProfile` 时登记；`supervisor.botSpecs`、调度过滤和 `cmd/sous/bot-wiring.go` 的 `resolveControl` 由 G 改成按能力集合（P2 集合 ∪ 有门控的 P3 集合），P2 下不露出；E 的 `botchat.Router.Agents`（`*AgentMessaging`）、F 的 `RecoverAgent` 和 `RefreshAgentSummary`、B 的 `NewMergeQueue`、C 的 scheduler 和 hook、D 的 `SessionPeer` 在 hub 装配；能力矩阵为空时 P3 路由不开。另接：`leadagent.BotToolOptions.AgentQuestions = router`；HTTP 把 `ErrAskAnswered` 映射为 409 `ask_already_answered`；B 的 `ResolveAgentCopyPin` 在持久 copy intent 前调用；E 的 `botwork.AgentMCP{Router,Binding}.Call/Confirm/ObserveTurn`，父连接在回帧前保存 `PendingAgentMCP` 并关联 turn/prompt/call/request；E 依赖 A 的 ⑥⑦⑧⑩⑮⑱⑳（候选与阻塞回答、历史 prompt/claim 查询、interrupt CAS/fence、未发出释放、has_more、bot 回答与回复回执投影、晚到证据），A 交付后由 G 在 writer 内接通；合并队列用 B 的 `DeliveryQueueFromStore` / `StoreMergeOrderStep` / `WriteDeliveryProjection` 桥接 A 的 `MergeQueueSnapshot` / `ApplyMergeQueueChange`，通知和待办走同一个 writer。
- **G 装配期间的拍板**：
  - 额度池来源：首期每个助手的一个凭据来源（订阅账号登录，或一把 provider key）就是一个池，ID 由 C 的 `QuotaPoolForSource` 按稳定来源生成。上限默认取 P2 该助手的槽位数，最小为 1。用户可在 1–64 之间修改，越界返回 400。claim 时在 lease writer 里把 HelperID、AdapterVersion、PoolID、BindingRevision 写进 AgentRef。
  - 目标 ref 和副本模式：不看模型的输出。首次 copy intent 时，宿主读取项目目录当前检出的分支和 HEAD OID。HEAD 处于 detached 状态时，写任务在开工前就转为 blocked（`detached_head`），并生成待办「项目当前没有检出分支，切到一个分支后重试」，不造目标 ref。第一期只读委派也同样阻塞。非 Git 项目用单写副本。委派没有写权限时用只读副本。恢复时沿用原来的 pin。
  - 默认送达档：请求不带 `delivery` 时，该子 agent 有捎带档就用 piggyback，否则用 queue。显式请求不支持的档位时返回 422，不降级。`default_delivery` 按同一规则给出。
  - 人工审批绑定的结果树：条目停在需要人工处理时，B 把预检算出的预期合并树写进 `CandidateTreeOID`。冲突状态没有结果树，不提供审批。没有结果树时，GET 省略 approval，POST 返回 409。
  - 排空证据：宿主侧有持久的 drain receipt，绑定 agent 和 physical pin，成功和异常清理后都能验证。fence 只凭持久的副本身份，不依赖当前 grant。Guest 的 process_exit 和 pipe EOF 不算排空证据。
  - 父侧接收顺序：同一个 session 的 turn_end、control_result 和 MCPReturned 必须按到达顺序观察，同一轮里先确认送达再标已读。
  - 首期来源范围：P3 只接可信的 Sous provider 槽（`SourceSous`，`Run.Env` 为空）。订阅账户档在宿主支持原有安全边界之前，继续走 P2 串行路径。桌面模型配置增加非秘密的 `slot_id`（首次保存时随机生成，之后不变）和 `slot_revision`（kind、base_url、key、model 任一项变化时加 1）。池的 `SourceRef` 是 `sous:<slot_id>`。revision 变化后，已 pin 的 agent 停下，reason 为 `binding_changed`，等用户重新启动。
  - 过期提问：`GET /todos` 默认只列未结的提问，`?include_expired=1` 时一并返回过期条目，带 `expired_outcome`（`reminded` 或 `closed`），不带 `action`。原提问消息也带同一字段。
  - P3 任务状态转换归 C，只提供带证据校验的窄函数，都用调用方 writer：`MarkAgentRunning`（授权走 B 的 `AuthorizeAgentJob`，不走 P2 StageStart）、`FinishAgentWork`（必须带 B 的候选 intent）、`BlockAgentWork`、`CancelAgentWork`（drain 证据匹配才释放 lease）。不导出通用的状态写入口。
  - 等额度暂停：只认宿主的同会话 quiesce 回执，ACK 和 `Drained` 都不能作为证据。回执落地之前，等额度的 agent 保留 lease，状态显示为等额度，不声称已暂停。quiesce 失败或结果不明时，改走终止式 drain。
  - 无改动完成：可写副本拿最终 checkpoint 和 baseline 对比，只读委派可以没有 checkpoint，两种都要有 drain 证据。实际有漂移时记为 blocked（`unreported_changes`），正常提交，不回滚。
  - 合并后验收：只有合并后的预期树和带验证回执的源树完全相同，才能复用原验收。树不同、且策略要求验证时，由 runner 的 `agent-verify` 在预期树上重跑验证：通过就写回；不通过就停在 `needs_user`（`verify_failed`），并通知负责人。`agent-verify` 落地之前一律 fail closed。验证命令用持久化的 `job.Verify`，超时沿用 10m，不新增可保存的规则；重启打断后只自动重跑一次，第二次仍没有回执就停在 `verify_unproven`。
  - 人工审批要绑定目标 OID：`ManualMergeApproval.TargetOID` 必须等于用户审批时看到的 `ExpectedTargetOID`；非 Git 项目留空。GET 返回 `target_oid`，POST 要原样回传，对不上就返回 409。消费审批时也要比对这个 OID。原因是目标分支只多一个空提交时，预期树可能完全不变。
  - scope 收窄之后的授权：实时 leaf scope 只要是初始 scope 的子集就接受，生效范围以当前 leaf 为准；扩大一律拒绝，包括收窄后再恢复回去。
  - 只读委派：第一期不新增只读权限位。只有可执行委派（OpExecute）接成可写副本，只读分支不投产。不从目标文案、paths 或缺少 auto_merge 推断只读。
