# Core · Bot 聊天 HTTP / WebSocket

Bot 聊天由独立桌面 Hub 提供；仅在 `SOUS_BOT_CHAT=1` 且启动绑定是 `lead` 或 `none` 时启用。其余装配（包括 hosted）保持[旧 Hub 契约](core-hub-http.md)，下文新端点返回 `404 not_found`。开关在启动时读取，不是浏览器设置。

## 共用约定

- 路径相对 `/api/v1`；`/ws` 位于同源根路径。浏览器使用当前工作区的登录会话；写请求按 Hub 的同源与 CSRF 规则验证。工作区数据库独立，`user` 表示该工作区的所有者，不是客户端可提供的用户名。会话读取还需有 `user` 成员；不可见的对象返回 404。
- JSON 字段用 snake_case，列表空时为 `[]`，可选标量可省略（下表以 `?` 标注）。时间为 Unix 毫秒。`seq` 是事件序号，不是数组索引；`last_seq` 用作 WS 订阅水位。`GET /conversations` 的列表与水位来自同一读事务。读取其他组合视图时水位可早于部分字段，订阅可收到重复的变更提示。
- `GET` 不更新读游标。消息正文逐字保存，空白只用来判空；消息最长 20,000 字符，纯附件允许。附件须先经 `/attachments` 上传，只传附件 ID。消息、资料与读游标请求拒绝未知字段和尾随 JSON；请求体受 Hub 的 4 MB 限制。
- 错误格式 `{error:{code,message}}`：`400 invalid`（格式、游标、字段不合法），`401` 未登录或 `reauth`，`403` CSRF / 权限拒绝，`404 not_found`，`409 archived | legacy_read_only | stale_version | idempotency_conflict | ambiguous_mention | scope_conflict`，`422 unsupported_phase`。同名收件人另外返回 `error.candidates:[{project_id,bot_id,conversation_id,name}]`。API 响应不缓存。

## 类型

| 类型 | JSON 字段 |
|---|---|
| `Bot` | `{id,kind:supervisor\|lead,project_id?,name,avatar,persona,perm_version,profile_version,created_at,updated_at,archived_at?}`。主管 ID 固定 `sup`；内置 `misc` 不另建负责人。`avatar={kind:initial\|pattern\|image,value}`，图片值为已验证的本工作区图片附件 ID。未设置时以名字首字作头像。`profile_version` 为上次资料变更事件序号。 |
| `Permissions` | `{version,requested:PermissionValues,effective:PermissionValues,unsupported:[field]}`，`PermissionValues={project_ids:[],max_parallel,helpers:[],pool_ids:[],tools:[],network:off\|configured,auto_merge,budget?:{limit,unit,window}}`。公开项目读范围及工具、助手的策略上限。接入桌面 AutoWork 的负责人按项目最多运行一个助手；否则 `max_parallel=0`。可见工具或助手不代表已安装或已授权；执行仍需有效的项目目录授权、实际用户指令或已批准的方案，以及工作站规则。不可编辑字段列于 `unsupported`。|
| `Conversation` | `{id,kind:main\|topic\|agent,bot_id,project_id?,parent_id?,subject_id?,title,archived,read_only,created_at,updated_at,archived_at?,last_message_seq,unread_count,needs_user_count,running_count,last_message?:{id,seq,kind,body_excerpt,at}}`。URL 使用会话 ID，不使用底层线程 ID、项目名或任务 ID。|
| `Message` | `{id,seq,conversation_id,from,to:[],copies:[],kind:chat\|info\|ask\|delegate\|report\|steer\|stop,authority:instruction\|data,body,attachments:[],refs:[],reply_to_id?,quote?:{message_id,body,attachments:[]},about:[{type,id}],urgent,wait,deadline?,on_expire?,delivery?,handoff?:{by?,original_message_id?,target_conversation_id?,target_message_id?},options?:[],presentation:bubble\|event\|todo,legacy,receipts:[Receipt],created_at,delegation_id?,client_message_id?}`。`Attachment={id,name,mime,size}`，不含磁盘位置。主要收件人的权威置于顶层；每个实际收件人的权威各看其回执。历史消息为 `data` 且无回执。引用不等于回复。|
| `Receipt` | `{recipient,authority,state:sending\|delivered\|read\|replied,delivered_at?,read_at?,replied_at?,reply_message_id?,session_lost?}`。参与者为 `user`、`bot:<id>`、`agent:<session_id>`，系统生成的消息可有 `from:system`；抄送不产生回执。|
| `Part` | `{id,kind:legacy\|meeting\|compacted,first_seq?,covers_up_to,created_at,read_only,summary?}`。时间线标记；旧段与旧会议只读，不计入新收件箱。|
| `TeamItem` | `{id,task_id,helper_id,conversation_id?,title,state,phase?,reason_code?,updated_at,file_count?}`。`id=task_id`，状态取真实 AutoWork：`awaiting_confirm`、`waiting_deps`、`queued`、`running`、`done`、`failed`、`blocked`、`interrupted`、`cancelled`、`merged`、`discarded`。没有确证时不填 session 或排队原因。有已记录的成果文件数时返回 `file_count`，包括 0；不存在成果记录时省略。|
| `Todo` | `{id,kind:plan\|ask\|blocked_change\|access,source_id,bot_id,conversation_id,message_id,title,created_at,deadline?,action:{type,object_id}}`。动作类型 `review_plan\|reply\|review_change\|open_access`，不含任意 URL。|

## HTTP

| 方法 / 路径 | 请求与成功响应 |
|---|---|
| `GET /conversations` | `?limit=&cursor=&q=&include_archived=1`。`200 {conversations:[Conversation],next_cursor?,last_seq}`。只列主线，默认不含归档；主管置顶，其余按 `last_message_seq` 降序、`id` 升序；`q` 搜名字，不搜消息原文。|
| `GET /conversations/{id}` | `200 {conversation:Conversation,bot:Bot,children:[Conversation],last_seq}`。children 只含当前所有者可见的讨论区及助手线程。|
| `GET /conversations/{id}/messages` | `?limit=&before=&around=&q=`，翻旧、按消息 ID 定位，或搜本会话正文；`around` 不与 `q` 或 `before` 合用。`200 {messages:[Message],parts:[Part],next_before?,last_seq}`，页内按展示顺序排列。`next_before` 只用于同会话、同查询，不能用 `last_seq` 代替。|
| `POST /conversations/{id}/messages` | `{client_message_id,kind?:chat\|info\|ask\|steer\|stop,body,attachment_ids?:[],refs?:[],reply_to_id?,to?,about?:[],urgent?,wait?,deadline?,on_expire?,delivery?,delegation_id?,note_ids?:[]}`。`202 {message_id,conversation_id,seq,topic_id?,receipt_state:"sending",replayed,marker_id?}`。`seq` 是实际投递处的公开创建事件号；同 key 同请求重试返回原确认，不同请求为 `409 idempotency_conflict`。消息无模型时也可持久化；接收不是模型已处理。|
| `POST /conversations/{id}/read` | `{through_seq}` 必须指本会话已存在的消息。`200 {conversation_id,read_seq,unread_count,last_seq}`。只标 `user` 实际收到的消息，游标不倒退，不能代 bot 发回执。|
| `GET /bots` / `GET /bots/{id}` | 列表支持 `include_archived=1`。`200 {bots:[Bot],last_seq}` / `200 {bot:Bot,last_seq}`。|
| `PATCH /bots/{id}` | `{profile_version,name?,avatar?,persona?}`，至少改一项；名字 1–100 字符（不能全空白），人格最多 2,000 字符。`200 {bot:Bot,last_seq}`。资料版本冲突为 `409 stale_version`，资料路由不能提交模型或权限。|
| `GET /bots/{id}/permissions` | `200 {permissions:Permissions,last_seq}`。不返回目录授权、底层策略存储或凭据。|
| `PATCH /bots/{id}/permissions` | `{version,changes:{max_parallel?,helpers?,pool_ids?,tools?,network?,auto_merge?,budget?}}`。另需近期身份验证；版本不符为 `409 stale_version`。不接受无法实际强制的配置，合法的新配置请求返回 `422 unsupported_phase`，不改变权限。|
| `GET /bots/{id}/team` | `?include_finished=1` 可包含已结束项。`200 {bot_id,max_parallel,running_count,queued_count,items:[TeamItem],pools:[],last_seq}`。主管无执行团队；未证实的机器/额度指标不填。|
| `GET /bots/{id}/memories` | `?limit=&cursor=`。`200 {memories:[{id,kind,content,scope?,created_at,updated_at}],next_cursor?,last_seq}`。按更新时间降序、ID 升序；游标绑定 bot 和权限版本。负责人仅见自己获准项目的记忆及全局 `profile` 偏好；主管只见全局记忆。全局记录省略 `scope`。已归档或无权读取时返回 404。只读。|
| `GET /notes`（Bot 模式） | `?status=&project_id=&q=`，筛选和笔记主体与旧笔记列表一致。`200 {notes:[Note],last_seq}`，其中 `sends:[{conversation_id,message_id,at}]` 只包含可定位到当前所有者可见的 Bot 会话和消息的发送记录，不含旧线程或话题 ID。使用 `GET /conversations/{id}/messages?around=<message_id>` 跳转；笔记增删改仍走既有路由。|
| `GET /todos` | `?kind=&bot_id=&limit=&cursor=`。`200 {todos:[Todo],counts:{plan,ask,blocked_change,access},counts_truncated?:[],next_cursor?,last_seq}`。只列当前可见的未结项，按时间降序、ID 升序；分组计数不受 `kind` 或页大小影响。每组读取最近 200 项，触及上限的类型列在 `counts_truncated` 中，该组计数是下界，游标只在此读取范围内翻页。Bot 问答用发消息的 `reply_to_id`；现有方案、交付、登录或真实旧 Run 的操作仍走对应业务接口，不提供任意关闭待办的入口。|

列表分页默认 `limit=50`，最大 200。会话和待办会在分页期间变化，收到 WS 提示时刷新首屏。

### 消息路由和兼容边界

- `to` 是稳定参与者 ID（例如 `bot:<id>`），不能传显示名。直接在负责人自己的会话发言只投给负责人。主管主线未给 `to` 时，只有正文开头的 `@` 才尝试按活跃项目名解析；匹配区分大小写，取最长完整名称，后接空白或句末。重名返回 409 候选，不选任一个，也不回退给主管。显式 `to` 优先，不改写正文。
- 回复须指向可回复的实际收件；`refs` 只指可访问的消息。`ask` 要求未来期限，`on_expire` 为 `close` 或 `remind_once`，过期动作不执行仓库操作。没有可用委派校验时，不接受 bot 控制动作；子 agent 送达和三档 `delivery` 返回 `422 unsupported_phase`，不会转调用旧取消接口。
- Bot 时间线依赖持久收件箱。`sending` 表示已提交，`delivered` 表示进入可投递收件箱，`read` 表示实际处理或所有者主动标读，`replied` 只由收件人真实回复产生。关闭页面不影响送达。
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
| `bot.todo.changed` | `{todo_id,kind,source_id,conversation_id,message_id,action:upsert\|remove}` |
| `bot.turn.state` | `{bot_id,conversation_id,turn_no,state:started\|done\|stopped\|blocked,reason_code?}` |

回放和实时都使用同一公开事件白名单与对象可见性检查。授权记录、内部轮次/步骤、私有投影参数和迁移事件不进入流。设备流不接收 `bot.*` 或受管线程的旧聊天事件；关闭开关也不回放新 Bot 事实或底层聊天。
