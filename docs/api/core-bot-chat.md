# Core · Bot 聊天 HTTP / WebSocket

Bot 聊天由独立本机 Hub 的桌面原生认证装配提供，默认开启；仅在启动时读到 `SOUS_BOT_CHAT=0` 时关闭开关。启用仍要求启动绑定是 `lead` 或 `none`。未启用时（包括托管 Hub 和非原生装配）保持[旧 Hub 契约](core-hub-http.md)，下文新端点返回 `404 not_found`。开关在启动时读取，不是浏览器设置。

## 共用约定

- 路径相对 `/api/v1`；`/ws` 位于同源根路径。浏览器使用当前工作区的登录会话；写请求按 Hub 的同源与 CSRF 规则验证。工作区数据库独立，`user` 表示该工作区的所有者，不是客户端可提供的用户名。会话读取还需有 `user` 成员；不可见的对象返回 404。
- JSON 字段用 snake_case，列表空时为 `[]`，可选标量可省略（下表以 `?` 标注）。时间为 Unix 毫秒。`seq` 是事件序号，不是数组索引；`last_seq` 用作 WS 订阅水位。`GET /conversations` 的列表与水位来自同一读事务。读取其他组合视图时水位可早于部分字段，订阅可收到重复的变更提示。
- `GET` 不更新读游标。消息正文逐字保存，空白只用来判空；消息最长 20,000 字符，纯附件允许。附件须先经 `/attachments` 上传，只传附件 ID。消息、资料与读游标请求拒绝未知字段和尾随 JSON；请求体受 Hub 的 4 MB 限制。
- 错误格式 `{error:{code,message}}`：`400 invalid`（格式、游标、字段不合法），`401` 未登录或 `reauth`，`403` CSRF / 权限拒绝，`404 not_found`，`409 archived | legacy_read_only | stale_version | idempotency_conflict | ambiguous_mention | scope_conflict`，`422 unsupported_phase`。同名收件人另外返回 `error.candidates:[{project_id,bot_id,conversation_id,name}]`。API 响应不缓存。

## 类型

| 类型 | JSON 字段 |
|---|---|
| `Bot` | `{id,kind:supervisor\|lead,project_id?,name,avatar,persona,perm_version,profile_version,created_at,updated_at,archived_at?}`。主管 ID 固定 `sup`；内置 `misc` 不另建负责人。`avatar={kind:initial\|pattern\|image,value}`，图片值为已验证的本工作区图片附件 ID。未设置时以名字首字作头像。`profile_version` 为上次资料变更事件序号。 |
| `Permissions` | `{version,requested:PermissionValues,effective:PermissionValues,unsupported:[field]}`，`PermissionValues={project_ids:[],max_parallel,helpers:[],pool_ids:[],tools:[],network:off\|configured,auto_merge,budget?:{limit,unit,window}}`。公开项目读范围及工具、助手的策略上限。接入桌面 AutoWork 的 P2 负责人按项目最多运行一个助手；P3 负责人最多同时运行 10 个子 agent，实际并发还受机器槽位和额度池限制。未接入执行能力时 `max_parallel=0`。可见工具或助手不代表已安装或已授权；执行仍需有效的项目目录授权、实际用户指令或已批准的方案，以及工作站规则。不可编辑字段列于 `unsupported`。|
| `Conversation` | `{id,kind:main\|topic\|agent,bot_id,project_id?,parent_id?,subject_id?,title,archived,read_only,created_at,updated_at,archived_at?,last_message_seq,unread_count,needs_user_count,running_count,last_message?:{id,seq,kind,body_excerpt,at}}`。URL 使用会话 ID，不使用底层线程 ID、项目名或任务 ID。|
| `Message` | `{id,seq,conversation_id,from,to:[],copies:[],kind:chat\|info\|ask\|delegate\|report\|steer\|stop,authority:instruction\|data,body,attachments:[],refs:[],reply_to_id?,quote?:{message_id,body,attachments:[]},about:[{type,id}],urgent,wait,deadline?,on_expire?,delivery?,handoff?:{by?,original_message_id?,target_conversation_id?,target_message_id?},options?:[],presentation:bubble\|event\|todo,legacy,receipts:[Receipt],created_at,delegation_id?,client_message_id?}`。`Attachment={id,name,mime,size}`，不含磁盘位置。主要收件人的权威置于顶层；每个实际收件人的权威各看其回执。历史消息为 `data` 且无回执。引用不等于回复。|
| `Receipt` | `{recipient,authority,state:sending\|delivered\|read\|replied\|undelivered,reason?:stopped\|expired\|session_lost,delivered_at?,read_at?,replied_at?,reply_message_id?,session_lost?}`。参与者为 `user`、`bot:<id>`、`agent:<agent_id>`，系统生成的消息可有 `from:system`。`agent_id` 是 Sous 的稳定参与者 ID，不是私有的 ACP session ID；抄送不产生回执。|
| `Part` | `{id,kind:legacy\|meeting\|compacted,first_seq?,covers_up_to,created_at,read_only,summary?}`。时间线标记；旧段与旧会议只读，不计入新收件箱。|
| `TeamItem` | `{id,task_id,helper_id,conversation_id?,title,state,phase?,reason_code?,updated_at,file_count?,lines_added?,lines_removed?}`。`id=task_id`，状态取真实 AutoWork：`awaiting_confirm`、`waiting_deps`、`queued`、`running`、`done`、`failed`、`blocked`、`interrupted`、`cancelled`、`merged`、`discarded`。没有确证时不填 session 或排队原因。有已记录的成果文件数时返回 `file_count`，包括 0；不存在成果记录时省略。P3 候选的 `lines_added` 和 `lines_removed` 由宿主从同一候选已校验的完整文件字节计算，二者一起返回，包括 0；历史无数据、非文本或超出精确计算预算时一起省略，不用预览估算。|
| `Todo` | `{id,kind:plan\|ask\|blocked_change\|access,source_id,bot_id,conversation_id,message_id,title,created_at,deadline?,action:{type,object_id}}`。动作类型 `review_plan\|reply\|review_change\|open_access`，不含任意 URL。|

## HTTP

| 方法 / 路径 | 请求与成功响应 |
|---|---|
| `GET /conversations` | `?limit=&cursor=&q=&include_archived=1`。`200 {conversations:[Conversation],next_cursor?,last_seq}`。只列主线，默认不含归档；主管置顶，其余按 `last_message_seq` 降序、`id` 升序；`q` 搜名字，不搜消息原文。|
| `GET /conversations/{id}` | `200 {conversation:Conversation,bot:Bot,children:[Conversation],last_seq}`。children 只含当前所有者可见的讨论区及助手线程。|
| `GET /conversations/{id}/messages` | `?limit=&before=&around=&q=`，翻旧、按消息 ID 定位，或搜本会话正文；`around` 不与 `q` 或 `before` 合用。`200 {messages:[Message],parts:[Part],next_before?,last_seq}`，页内按展示顺序排列。`next_before` 只用于同会话、同查询，不能用 `last_seq` 代替。|
| `POST /conversations/{id}/messages` | `{client_message_id,kind?:chat\|info\|ask\|steer\|stop,body,attachment_ids?:[],refs?:[],reply_to_id?,to?,about?:[],urgent?,wait?,deadline?,on_expire?,delivery?,delegation_id?,note_ids?:[]}`。`202 {message_id,conversation_id,seq,topic_id?,receipt_state:"sending",replayed,marker_id?}`。`seq` 是实际投递处的公开创建事件号；同 key 同请求重试返回原确认，不同请求为 `409 idempotency_conflict`。消息无模型时也可持久化；接收不是模型已处理。|
| `POST /conversations/{id}/read` | `{through_seq}` 必须指本会话已存在的消息。`200 {conversation_id,read_seq,unread_count,last_seq}`。只标 `user` 实际收到的消息，游标不倒退，不能代 bot 发回执。|
| `POST /conversations/{id}/messages/{message_id}/retry` | `{turn_no}`。只允许重试 Hub 标记为可安全重试的原消息失败回合。`202 {turn_no}` 仅表示重试请求已落盘；同一消息和失败回合只唤醒一次，不创建新消息。陈旧或有可能产生副作用的失败不可新发起重试。|
| `GET /bots` / `GET /bots/{id}` | 列表支持 `include_archived=1`。`200 {bots:[Bot],last_seq}` / `200 {bot:Bot,last_seq}`。|
| `PATCH /bots/{id}` | `{profile_version,name?,avatar?,persona?}`，至少改一项；名字 1–100 字符（不能全空白），人格最多 2,000 字符。`200 {bot:Bot,last_seq}`。资料版本冲突为 `409 stale_version`，资料路由不能提交模型或权限。|
| `GET /bots/{id}/permissions` | `200 {permissions:Permissions,last_seq}`。不返回目录授权、底层策略存储或凭据。|
| `PATCH /bots/{id}/permissions` | `{version,changes:{max_parallel?,helpers?,pool_ids?,tools?,network?,auto_merge?,budget?}}`。另需近期身份验证；版本不符为 `409 stale_version`。不接受无法实际强制的配置，合法但不受支持的请求返回 `422 unsupported_phase`，不改变权限。P3 的 `auto_merge` 例外见下文。|
| `GET /bots/{id}/team` | `?include_finished=1` 可包含已结束项。`200 {bot_id,max_parallel,running_count,queued_count,items:[TeamItem],pools:[],last_seq}`。主管无执行团队；未证实的机器/额度指标不填。|
| `GET /bots/{id}/memories` | `?limit=&cursor=`。`200 {memories:[{id,kind,content,scope?,created_at,updated_at}],next_cursor?,last_seq}`。按更新时间降序、ID 升序；游标绑定 bot 和权限版本。负责人仅见自己获准项目的记忆及全局 `profile` 偏好；主管只见全局记忆。全局记录省略 `scope`。已归档或无权读取时返回 404。只读。|
| `GET /notes`（Bot 模式） | `?status=&project_id=&q=`，筛选和笔记主体与旧笔记列表一致。`200 {notes:[Note],last_seq}`，其中 `sends:[{conversation_id,message_id,at}]` 只包含可定位到当前所有者可见的 Bot 会话和消息的发送记录，不含旧线程或话题 ID。使用 `GET /conversations/{id}/messages?around=<message_id>` 跳转；笔记增删改仍走既有路由。|
| `GET /todos` | `?kind=&bot_id=&limit=&cursor=`。`200 {todos:[Todo],counts:{plan,ask,blocked_change,access},counts_truncated?:[],next_cursor?,last_seq}`。只列当前可见的未结项，按时间降序、ID 升序；分组计数不受 `kind` 或页大小影响。每组读取最近 200 项，触及上限的类型列在 `counts_truncated` 中，该组计数是下界，游标只在此读取范围内翻页。Bot 问答用发消息的 `reply_to_id`；现有方案、交付、登录或真实旧 Run 的操作仍走对应业务接口，不提供任意关闭待办的入口。|

列表分页默认 `limit=50`，最大 200。会话和待办会在分页期间变化，收到 WS 提示时刷新首屏。

### 消息路由和兼容边界

- `to` 是稳定参与者 ID（例如 `bot:<id>`），不能传显示名。直接在负责人自己的会话发言只投给负责人。主管主线未给 `to` 时，只有正文开头的 `@` 才尝试按活跃项目名解析；匹配区分大小写，取最长完整名称，后接空白或句末。重名返回 409 候选，不选任一个，也不回退给主管。显式 `to` 优先，不改写正文。
- 回复须指向可回复的实际收件；`refs` 只指可访问的消息。`ask` 要求未来期限，`on_expire` 为 `close` 或 `remind_once`，过期动作不执行仓库操作。没有可用委派校验时，不接受 bot 控制动作；子 agent 送达和三档 `delivery` 返回 `422 unsupported_phase`，不会转调用旧取消接口。
- Bot 时间线依赖持久收件箱。`sending` 表示已提交；对 P2，`delivered` 表示进入可投递收件箱。P3 发给子 agent 的消息仅入箱不算送达，须有 ACP 接受提示或 MCP 返回该消息的证据。`read` 表示实际处理或所有者主动标读，`replied` 只由收件人真实回复产生。关闭页面不影响送达。负责人或主管的模型回合失败时，原用户消息带 `model_failure:{turn_no,retryable}`；同一工具连续三次在执行前因参数无效被拒绝而中止时，同一对象另带 `reason:"tool_arguments"`；达到每轮模型调用上限时带 `reason:"model_limit"`。模型调用失败时可附 `cause`（`rate_limited | quota_exhausted | auth_failed | model_unavailable | bad_request | context_too_long | upstream_error | timeout | network | stream_error`）和实际 `http_status`（100–599）；没有已知原因或状态时分别省略。网页只更新原回执，不另写回复、不自动重发；「详情」只使用固定文案和状态码，不显示上游正文、模型参数或内部诊断。仅当账本证明未发生或尝试副作用时才可显式重试；对工具参数失败，只把带可信标记且无执行意图记录的参数拒绝视为安全，不把其它拒绝或不确定的步骤视为安全。
- 主管主线的原用户消息可含 `relay:{conversation_id,message_id,recipient,state,reply_message_id?,reply?,replied_at?,model_failure?}`；前三项指向负责人会话、转交副本和实际收件人。转交本身不是回复。仅在负责人真实回复副本后，原消息的 `relay.state` 可为 `replied`，同时附回复摘要和跳转目标；主管的普通回执不会被当成回复。负责人的模型失败挂在 `relay.model_failure`，按相同的持久重试条件重试副本，而非再次转交。负责人会话的消息创建或回合状态事件可让客户端重读原消息的投影。
- 系统任务汇报可带 `report_kind: result | status | approval | delivery` 和 `report_state`，后者是该条汇报生成时的细分状态。P3 任务卡和跟进行的 `result_summary` 只取受验证的 Guest MCP `report.summary`，单行且至多 120 字；未明确汇报时省略，不回退到 `summary`、审批标题或对话尾段。当前任务状态仍读团队及待办投影。`transcript_tail` 不进入会话时间线，只在已授权的任务详情返回。
- 开启后，旧线程/话题/会议入口不能读取受管时间线或写入 Bot 底层线程与挂接历史；旧设备入口同样受限。历史从对应 Bot 会话的只读旧段获取。附件、项目、话题/方案及用户明确操作的助手任务继续用既有业务接口，不由聊天回执决定状态。

## WebSocket

浏览器以同源会话连接 `/ws?since=<seq>`。帧为 `{seq,id,ts,type,actor,thread_id?,task_id?,run_id?,payload}`。持久事件按 seq 回放，实时用已提交事件唤醒数据库扫描；客户端必须容忍序号空档和重复。`*.changed` 为失效信号，不是完整对象；按相关 ID 重新读取 HTTP。底层 `message.user` / `message.assistant` 不作为 Bot 消息再次展示。

| 类型 | `payload` |
|---|---|
| `bot.changed` | `{bot_id,project_id?,profile_version,perm_version,archived,reason:created\|profile\|permissions\|archived\|restored}` |
| `bot.conversation.changed` | `{conversation_id,bot_id,parent_id?,last_message_seq,reason}` |
| `bot.message.created` | `{conversation_id,bot_id,message_id,message_seq,kind,from,to:[],client_message_id?,presentation,about:[]}` |
| `bot.message.receipt` | `{conversation_id,message_id,message_seq,receipt:Receipt}` |
| `bot.conversation.read` | `{conversation_id,recipient:"user",read_seq,unread_count}` |
| `bot.message.delta` | `{conversation_id,bot_id,message_id,turn_no,delta_index,text}`，仅实时、`seq=0`，不推进游标；断线后由最终消息覆盖。|
| `bot.team.changed` | `{bot_id,task_id?,conversation_id?,reason}` |
| `bot.todo.changed` | `{todo_id,kind,source_id,conversation_id,message_id,action:upsert\|remove}`；P3 的 `kind=blocked_work` 另带 `revision`，仅 `upsert` 另带 `reason_code`。 |
| `bot.turn.state` | `{bot_id,conversation_id,turn_no,state:started\|done\|stopped\|blocked,reason_code?}` |

回放和实时都使用同一公开事件白名单与对象可见性检查。授权记录、内部轮次/步骤、私有投影参数和迁移事件不进入流。设备流不接收 `bot.*` 或受管线程的旧聊天事件；关闭开关也不回放新 Bot 事实或底层聊天。

## P3 · 子 agent、额度与交付

桌面原生认证装配的子 agent 开关默认开启，仅在启动时读到 `SOUS_BOT_AGENTS=0` 时关闭。以下扩展仍要求 Bot 聊天已启用、Apple Silicon 本机工作站、runner 协议匹配，以及通过验证的助手、精确版本和模型来源组合。不支持的字段省略，不用假值填充；新路径未启用时为 `404 not_found`。继承上述浏览器会话、CSRF、近期验证、对象可见性、错误信封和空数组约定。P3 新快照的 `last_seq` 和投影来自同一读事务。

| 方法 / 路径 | P3 请求与响应 |
|---|---|
| `GET` / `PATCH /bots/{id}/permissions` | 已装配 P3 交付的桌面项目负责人支持 `auto_merge`，默认关闭。所有者经近期身份验证提交 `{version,changes:{auto_merge:true\|false}}`；成功返回 `200 {permissions,last_seq}`。该更新不能与尚不受支持的字段混用。GET 从 `unsupported` 移除该字段，`requested` 为已保存的选择，`effective` 是本 bot 的策略上限，不代表全局开关、目录授权或具体候选已获准。开启只影响以新权限版本派出的合格工作，最终写回仍须通过全局开关、当前授权、硬门禁、验收及独立审查；关闭时可审阅的候选等待所有者批准。 |
| `GET /bots/{id}/team` | 保留 P2 字段，增加可选 `machine:{configured_slots,active_leases}`、`waiting_counts`（按已知等待原因计数）；`running_count` 只计实际占用执行资源的任务。`TeamItem` 加 `agent_id?`、`pool_id?`、`retry_at?`、`started_at?`、`idle_since?`、`machine_queue_pos?`、`merge_queue_pos?`、`delegation_id?`、`delivery_modes:[]`。位次从 1 起；已有可见子会话时，ACP 握手前也可返回 Sous 的 `agent_id`。`state` 来自 AutoWork 任务及当前候选的交付终态；运行中的子阶段另用 `phase`：`preparing`、`prompting`、`waiting_quota`、`waiting_answer`、`idle`、`recovering` 或 `draining`。没有可映射的子阶段则省略；会话自身的 `interrupted` 或 `blocked` 不改写任务状态，也不另设阶段。`idle` 的起点为 `idle_since`。`pools` 是当前工作区的额度池列表，与 `GET /quota-pools` 口径一致。 |
| `GET /quota-pools` | `200 {pools:[QuotaPool],last_seq}`；`QuotaPool={id,label,source:provider\|account,configured_limit,effective_limit,active_leases,waiting_count,state:normal\|full\|cooldown\|unavailable,retry_at?,config_version}`。只返回所有者可见的池；无可信的重试时间不填，凭据失效或池停用为 `unavailable`。 |
| `PATCH /quota-pools/{id}` | `{config_version,configured_limit}`，限额为 1–64（含两端），需要近期验证；`200 {pool:QuotaPool,last_seq}`。非法限额为 `400 invalid`，过时为 `409 stale_version`，不可见为 404。不修改池归属、冷却和账户绑定。只有在调度实际强制 bot 的 `max_parallel` 或 `pool_ids` 配置时，现有权限接口才会把相应字段从 `unsupported` 移除。 |
| `GET /conversations/{id}` | 有真实 P3 agent 的子会话包含 `conversation.agent:{id,task_id,state,phase?,has_todo?,idle_since?,delivery_modes,default_delivery?,can_stop,delegation_id?,result_task_id?}`。`state` 与 `phase` 的含义同 `TeamItem`。校验用户成员、bot 和项目归属；旧或终态线程只读。 |
| `GET /conversations/{id}/messages` | P3 agent 的原提问在已落盘「因叫停关闭」时带 `closed_reason:"stopped"`；仅有叫停请求、撤权关闭或尚未处置都不填。已落盘的过期处置仍用 `expired_outcome:reminded\|closed`。两个字段互斥：因叫停关闭的问题不会再记录过期处置。 |
| `POST /conversations/{id}/messages` | 同一 bot 的主线或子会话可显式 `to=agent:<id>`；子会话省略 `to` 时使用自身的 agent。`delivery` 为 `queue`、`piggyback` 或 `interrupt`；显式指定不支持的档、向 agent 发送附件或用 `interrupt` 回答 agent 的提问，均返回 `422 unsupported_delivery`，不降级。省略时服务端使用该 agent 的默认档：可用则 `piggyback`，否则 `queue`。`steer` 和 `stop` 必须提供当前真实关联的 `delegation_id`。不可见为 `404 not_found`，已撤权或关闭为受控 409（如 `agent_unavailable`、`archived` 或 `stale_version`）。先持久化再回 `202`；实际有收件人时为 `receipt_state:sending`，不把等待额度当作已送达。`stop` 是控制事件、不是送达给模型的消息，没有收件回执；重复答复已回复的问题为 `409 ask_already_answered`。 |
| `GET /bots/{id}/work-warnings` | `?cursor=&limit=&active=1` → `200 {warnings:[{id,project_id,kind:declared_overlap\|observed_overlap\|merge_conflict,tasks:[{task_id,agent_id?,conversation_id?,title}],paths:[relative_path],path_count,state:active\|resolved,revision,anchor_message_id?,updated_at}],next_cursor?,last_seq}`。仅限有权项目，按更新时间降序、ID 升序；`paths` 是受限的相对路径列表，`path_count` 是完整计数。派出 agent、声明范围或宿主验证的检查点更新、以及任务结束或叫停后，Hub 按项目重新对账，发布新增或消失的重叠。 |
| `GET /auto-tasks/{id}` | 有 P3 交付时增加 `merge:{state,candidate_rev,target_branch?,branch_ref?,continuation_task_id?,blocked_code?,warning_id?,review_reason?,approval?}`。解决冲突的跟进任务另外带 `follows`（原任务 ID）。排队不等于合并。可人工批准时，`approval` 为本次展示的 `MergeSelection`。Git 的 `candidate_tree_oid` 是预检计算的合并结果树，`target_oid` 是同一次预检记录的目标分支提交；两者都不是助手源码的基线。仅在当前候选、实际审查内容及策略匹配，且最新独立审查验证通过时才返回 `approval`。负判决返回 `blocked_code:review_failed` 和可选的纯文本 `review_reason`，不返回 `approval`。 |
| `GET /tasks/{id}/auto-work` | `200 {work:{state,reason,summary?,baseline_exit?,verify_exit?,changes?:[{path,operation}]}}`；无对应工作时 `work:null`。有改动的 P3 成果须与已提交的宿主证据一致，证据缺失或不匹配为 `409 evidence_incomplete`。改动路径为相对路径，不返回宿主目录或内部收据。 |
| `GET /tasks/{id}/auto-work/files/{index}` | 按 `changes` 的从 0 开始的索引读取经过校验的文件预览；`200 {path,before,after}`，每侧可包含 `text`、`binary` 或 `truncated`。没有可读成果、索引无效或证据不匹配时为 404。 |
| `POST /auto-tasks/{id}/merge` | P3 任务只允许近期完成身份验证的工作区所有者原样提交 `merge.approval`，即 `MergeSelection={approval_version,candidate_rev,candidate_oid?,candidate_tree_oid?,target_oid?,manifest_digest?}`。Git 必须提交候选提交、合并结果树和目标提交三个 OID；非 Git 提交 `approval_version`、`candidate_rev` 和 `manifest_digest`，出现 `target_oid`（即使为空或 null）返回 `422 unsupported_phase`。服务端在同一事务重读候选、最新独立审查、当前权限及策略：审批版本绑定该候选、审查和策略，不代替身份验证。版本缺失、不匹配、最新审查未通过或不再有可审批的预检，均不写入并返回 `409 stale_version`，须重开预览，不自动重试。`202 {approval_id,seq}` 只表示审批和排队已按顺序提交，不表示合并或写回成功；最终写回还须重验目标和结果并一次性消费该审批。旧任务沿用原接口。 |
| `POST /auto-tasks/{id}/delivery-action` | 近期验证的工作区所有者提交 `{action,candidate_rev}`，只作用于仍开放且与当前候选版本匹配的 P3 合并待办。`discard` 关闭待办并拒绝本次交付，不删除候选分支、不写回原件；`requeue` 只用于 Git 的 `ref_moved`，按最新目标重新预检、验收和审查，不沿用旧审批；若重放冲突则产生 `conflict` 待办。`resolve_conflict` 固定受理时的目标提交，以此目标与原候选生成独立跟进任务，返回 `202 {seq,task_id}`。任务说明同时保留原候选要求、可溯源的目标侧任务要求，以及原用户指令中适用于冲突的最终要求；不扩大原授权。跟进候选须对实际合并差异独立审查通过才出现人工批准项，测试通过不替代该审查。原任务不复活，原候选与分支留存，直到跟进任务合并才将原候选标为 `superseded`（分支仍留存）。其他受理动作返回 `202 {seq}`；受理表示已落盘，不表示合并。过时或不匹配返回 `409 stale_version`。 |
| `refresh_review`（普通目录） | `GET /auto-tasks/{id}` 在原人工审批因策略版本变化失效、且同一普通目录候选有可用证据时返回 `merge.review_refresh`：`{candidate_rev,manifest_digest,invalidation_generation}`，后二者为 64 位十六进制字符串。近期验证的所有者向同一 `delivery-action` 路由提交 `{action:"refresh_review", ...review_refresh}`；`202 {seq}` 只排队。`merge.review_refresh_pending` 的 `queued`／`reviewing` 是服务端状态。重审保留 task、rev、manifest，不写回；通过新的独立审查才出现新的人工审批，旧预览不能重用。有验收命令且无法证明当前策略下的验收时，不提供动作；强行提交返回 `409 verify_unproven`。 |
| `GET /todos` | 当前 P3 合并待办可带 `merge_todo:{task_id,revision,reason,review_reason?,paths?,path_count,approval?,approval_pin?}`。`paths` 是受限的相对路径列表；`approval` 是是否可确认的提示，直接确认须原样提交本次显示的 `approval_pin`（一个 `MergeSelection`），不能只按候选版本重新读取并批准另一个 pin。旧待办不带此字段。agent 的公开问题复用 `kind=ask` 和真实子会话、消息锚点，带 `deadline`、`action:{type:reply,object_id:<ask message id>}`；排队、等额度不产生待办。默认只列未结项；明确 `include_expired=1` 时才可列已过期 ask，带 `expired_outcome:reminded\|closed` 且不带可回复 action，计数仍只统计未结项。原问题消息也只在有已落盘处置时出现 `expired_outcome`。阻塞工作另用 `kind=blocked_work`，支持 `?kind=blocked_work`，`source_id` 为 task ID，并带系统锚点、`revision`、固定 `reason_code`（例如 `detached_head`、`binding_changed`、`unreported_changes`）和 `action:{type:open_task,object_id:<task id>}`；`counts.blocked` 单独统计未结项，不计为改动评审、权限或提问。 |

`GET /conversations` 的负责人主线行可带 `task_states:[{state,phase?,has_todo?}]`，在同一快照中去重返回名下任务的显示状态，不包含任务标识或非任务待办。`TeamItem` 与 `conversation.agent` 使用相同的状态投影：执行结束但候选未终结时保留 `state:done`，由 `phase` 表示 `preparing`、`merge_queued`、`verifying`、`merging`、`merge_conflict` 或 `delivery_blocked`；当前候选已合并或已拒绝时显示 `state:merged` 或 `state:discarded`。有未结的 `blocked_work` 或 `blocked_change` 时为 `has_todo:true`。这些字段只用于显示，不代表执行租约、可操作权限或审批凭据。

`GET /bots/{id}/team?include_finished=1` 同时返回已离队的终态任务。任务卡与跟进行按 `task_id` 回读该投影；只读活跃团队无法区分已完成与未知状态。冲突跟进任务的团队项带 `follows`，网页以该链首个任务为卡片身份，显示链上当前任务的状态。合并阶段仍须和任务 `state` 一起读（`done` 不等于已合并）。`blocked_change` 的 `reason_code: needs_review` 不表示候选曾经审查；当前待办 `title` 分别是「等待审查」「候选已更新，需要重新审查」「审查已通过，等你确认合并」，没有当前标题时显示「等待审查或确认」。独立审查未通过时显示「审查未通过」和可展开的审查原因。「修正」只打开负责人草稿，不提交消息、不派发任务。是否允许批准只由 `merge.approval` 决定。

移交副本仍是负责人会话里的用户指令，通过 `handoff.by` 和 `handoff.original_message_id` 与普通气泡区分。`note_id` 指向独立的数据消息，不是授权。副本上的 `replied` 回执用 `reply_message_id` 定位已存的负责人回复，而不是去主管会话或找相邻消息。

`undelivered` 是终态，且带 `reason`。叫停、过期或会话丢失时，服务端按已持久化的接收和处理证据结算，不降级既有 `delivered`、`read` 或 `replied` 回执；启动时修复历史上符合这些条件的残留 `sending`。REST 的 `receipts[]` 与 `bot.message.receipt.payload.receipt` 使用同一枚举。`reason:stopped` 的界面提示是「叫停时未确认送达」，不保证消息从未被执行。已叫停的会话不接受消息，不自动转发；「发给…」只把原正文带入新收件人的草稿，明确发送时使用新的 `client_message_id`。用原 ID 重试同一请求仍幂等。

子线程的消息页可附加 `kind:info`、`presentation:run_log`、`body:""`、`run_log` 为限长脱敏文本的合成行；只来源于助手回复或汇报中分离出的诊断，不路由、不抄送、不作为摘要。Guest ACP 传输 stderr 不进入浏览器 API（也不进入 WebSocket 或收件箱）；下面的旧成果日志接口只提供验收命令输出，两者不是同一种日志。

P3 Git 候选的独立审查针对实际目标到写回结果的差异；只有宿主确认对应命令在同一棵结果树上成功时，才向审查模型提供命令通过的证据。技术审查通过不等于获准合并：候选仍须通过当前授权，或在需人工确认时等待所有者批准。

### `merge.state` 枚举

| 值 | 含义 |
|---|---|
| `branch_intended` | 已记录发布候选 Git 分支的意图，但分支发布尚未确认。 |
| `queued` | 候选在等候队列、依赖或资源；人工确认入队后也在此状态，不表示已经写回。 |
| `reviewing` | 正在对当前目标做预检、验收和审查，尚未开始写回。 |
| `apply_intended` | 预检和验收已确认，精确的写回意图已落盘；等待最终授权及写回，或正在等待写回结果的证据，不是成功终态。 |
| `uncertain` | 无法确认写回是否已生效，暂停等待核对，不自动重放写回。 |
| `blocked` | 本轮受阻停止（例如待人工确认、目标已移动或安全条件未满足）；处理原因后，同一候选仍可重新排队。 |
| `conflict` | 本轮因合并冲突停止，未获准继续写回；解决冲突后才能继续。 |
| `merged` | 已凭证据确认写回成功；此候选的成功终态。 |
| `rejected` | 此候选已被拒绝、放弃写回；终态。 |
| `superseded` | 此候选已被新候选替代，不再写回；终态。 |

### P3 WebSocket

| 类型 | `payload` |
|---|---|
| `bot.team.changed` | `{bot_id,task_id?,conversation_id?,reason:queued\|running\|state\|permissions\|session\|wait\|merge\|artifact_ready}`；`artifact_ready` 表示该任务的成果已提交，可按任务读取；不表示已合并。以 HTTP 投影为准。 |
| `bot.quota.changed` | `{pool_id,reason:limit\|cooldown\|leases\|available}`；只给该池可见的浏览器，事件可合并，不按帧计租约。 |
| `bot.work.warning.changed` | `{bot_id,project_id,warning_id,revision,action:upsert\|resolve}`；路径和正文仅走受控 GET。 |
| `bot.conversation.changed`、`bot.message.created`、`bot.message.receipt`、`bot.todo.changed` | 复用 P2；可以引用可见的子会话。回执的 `session_lost` 不重置原有已读 / 已回复状态；同一 `client_message_id` 幂等重试不发第二个创建事件，用户明确发给新收件人时则创建新消息。停止关闭问题时待办失效帧可带 `reason_code:stopped`。`kind=blocked_work` 的新增或更新帧带 `revision` 和 `reason_code`；移除帧在通用字段之外只带 `revision`。 |

实时与回放都按对象检查可见性。持久帧按 `seq` 递增，重连从已处理的 `seq` 续拉并去重。内部 session/load、投递意图和内部 ACK、额度原始证据、恢复简报、审查凭据、挂载身份均不公开；设备流和旧 thread、`/dm` 入口不能绕过此边界。旧成果日志接口 `GET /tasks/{id}/auto-work/log` 可返回不超过 128 KiB 的验收命令输出，其中 stdout 和 stderr 混合；不返回 ACP 会话记录、工具环境、ACP 传输 ID 或未经校验的工具记录。
