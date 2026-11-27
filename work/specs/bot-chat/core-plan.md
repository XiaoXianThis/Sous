# P2 · Core 实施方案

依据 [需求](requirements.md)、[设计](design.md)（尤其 §11 与 §12 已拍板的八条）、[P2 清单](tasks.md#p2-bot-本体)及[决策 0038](../../../docs/decisions/0038-bots-and-chat.md)。本文是实施草约，不是已上线 API；§8 列出的产品取舍须拍板，相关接口不要先固化到 Web 或 `docs/api/`。

## 1. 接入方式与阶段边界

- `SOUS_BOT_CHAT=1` 在 Hub 启动时读取，默认关。一个工作区同一时间只启动一种循环。开时，`leadagent` 复用 `supervisor` 的模型、工具循环、流式输出和整理能力，但由 bot 收件箱驱动；不同时运行旧的按线程监听器。关时走旧代码、旧路由、旧模型绑定，不写新 bot 事件。是否首发仅桌面见 D1。
- `sup` 置顶，一项目一负责人、一 bot 一条可写主线。负责人可做本项目话题、方案和授权的助手工作；主管可读各项目允许的元数据、交接及委派负责人，不能写项目、开自己的子 agent、代批方案、改权限、合并、推送或执行宿主命令。负责人也没有合并等交付工具。主管与负责人沿用已绑定的同一模型配置；无模型时消息仍入库，不消费收件箱，不回退到 ACP 旧循环。
- P2 保留 0037 的工作机、同项目串行、副本、助手选型/设置和中断不自动重跑；不做 P3 的多副本、额度自适应、ACP 常驻/恢复、三档实际送达或新 Sous MCP。对子 agent 插话/叫停走新接口明确返回 `unsupported_phase`，不调用原有 `cancel` 偷做；用户仍可在现有任务授权入口停止任务（边界见 D5）。能从当前后端确证的子 agent 提问直接进用户待办；不伪造问答/送达能力。bot 提问也直接到用户，不逐级上浮。平级消息、跨项目协作及逐级上浮属 P4。
- **已核对的关键差异**：[`leadagent.New`](../../../apps/core/internal/leadagent/module.go) 装的是一个 `Supervisor`，`Board` 依赖 `Thread.ProjectID`；[`supervisor.Start`](../../../apps/core/internal/supervisor/supervisor.go) 按 `MessageUser`/`TriggerFired` 和 `threadID` 唤醒，`message.seen` 还是临时事件。旧分拣用全局 `KindTriage` 且豁免自动轮数，[`plans.checkTriage`](../../../apps/core/internal/plans/run.go) 一次查所有项目。旧记忆自动召回未按项目过滤，`memory_save` 可凭 ID 覆盖。旧 helper 结束向原线程同时写汇报和 wake；旧自动合并只读全局 `AutoMerge`。以上都不能直接接到新循环。

## 2. 存储、切换和回滚（A）

### 2.1 迁移 30：结构

[`store/migrate.go`](../../../apps/core/internal/store/migrate.go) 当前 **29** 条；只追加第 30 条，旧迁移一字不改。SQLite 时间为 Unix 毫秒；单调定位用原有全局 event seq，正文仍使用 `threads` / `messages` / `thread_segments`。已有 `messages.reply_to` 是一个序号，不足以表示 `ref[]` 或引用原话，因此在 `messages` 追加引用列，不在 `bot_messages` 复制正文或附件。历史与新消息查询走统一的 `ResolveMessage`：别名只有一层，直接返根消息原文和附件，保留本地消息 ID、时间和 seq。`quote_id` 也指根消息。系统生成的移交条独立存一条无授权数据消息，其文字不是原话。

```sql
CREATE TABLE bots (
  id TEXT PRIMARY KEY NOT NULL,
  kind TEXT NOT NULL CHECK(kind IN ('supervisor','lead')),
  project_id TEXT,
  name TEXT NOT NULL, avatar TEXT NOT NULL DEFAULT '{}', persona TEXT NOT NULL DEFAULT '',
  perms TEXT NOT NULL, perm_version INTEGER NOT NULL DEFAULT 1,
  created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL,
  archived_at INTEGER NOT NULL DEFAULT 0,
  CHECK((kind='supervisor' AND id='sup' AND project_id IS NULL) OR
        (kind='lead' AND id<>'sup' AND project_id IS NOT NULL AND project_id<>''))
);
CREATE UNIQUE INDEX bots_project ON bots(project_id) WHERE project_id IS NOT NULL;
CREATE INDEX bots_active ON bots(archived_at,id);
-- project_id 不做 FK：旧路径还支持物理删除项目；历史 bot 不丢失。
CREATE TABLE conversations (
  id TEXT PRIMARY KEY NOT NULL,
  kind TEXT NOT NULL CHECK(kind IN ('main','topic','agent')),
  bot_id TEXT NOT NULL REFERENCES bots(id),
  thread_id TEXT NOT NULL UNIQUE REFERENCES threads(id),
  parent_id TEXT REFERENCES conversations(id), subject_id TEXT,
  created_at INTEGER NOT NULL, last_seq INTEGER NOT NULL DEFAULT 0,
  updated_at INTEGER NOT NULL, archived_at INTEGER NOT NULL DEFAULT 0,
  CHECK((kind='main' AND parent_id IS NULL AND subject_id IS NULL) OR
        (kind<>'main' AND parent_id IS NOT NULL AND subject_id IS NOT NULL))
);
CREATE UNIQUE INDEX conv_main ON conversations(bot_id) WHERE kind='main';
CREATE UNIQUE INDEX conv_subject ON conversations(kind,subject_id) WHERE subject_id IS NOT NULL;
CREATE INDEX conv_list ON conversations(kind,archived_at,last_seq DESC,id);
CREATE INDEX conv_children ON conversations(parent_id,last_seq DESC,id);
CREATE TABLE conversation_members (
  conversation_id TEXT NOT NULL REFERENCES conversations(id),
  participant TEXT NOT NULL, joined_at INTEGER NOT NULL,
  read_seq INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY(conversation_id,participant)
);
CREATE INDEX conv_member_lists ON conversation_members(participant,conversation_id);
CREATE TABLE conversation_legacy_parts (
  conversation_id TEXT NOT NULL REFERENCES conversations(id),
  thread_id TEXT NOT NULL REFERENCES threads(id),
  kind TEXT NOT NULL CHECK(kind IN ('history','meeting','triage')),
  position INTEGER NOT NULL CHECK(position>=0),
  cutoff_seq INTEGER NOT NULL CHECK(cutoff_seq>=0),
  PRIMARY KEY(conversation_id,thread_id), UNIQUE(conversation_id,position), UNIQUE(thread_id)
);
ALTER TABLE messages ADD COLUMN ref_ids TEXT NOT NULL DEFAULT '[]';
ALTER TABLE messages ADD COLUMN original_message_id TEXT REFERENCES messages(id);
ALTER TABLE messages ADD COLUMN quote_id TEXT REFERENCES messages(id);
CREATE INDEX messages_original ON messages(original_message_id) WHERE original_message_id IS NOT NULL;
CREATE INDEX messages_quote ON messages(quote_id) WHERE quote_id IS NOT NULL;
CREATE TABLE bot_messages (
  id TEXT PRIMARY KEY NOT NULL REFERENCES messages(id),
  conversation_id TEXT NOT NULL REFERENCES conversations(id),
  message_seq INTEGER NOT NULL UNIQUE, sender TEXT NOT NULL,
  kind TEXT NOT NULL CHECK(kind IN ('chat','info','ask','delegate','report','steer','stop')),
  -- 权威按路由收件人存入 inbox。这里只记录可信来源，不据 sender 字符串授权。
  origin TEXT NOT NULL CHECK(origin IN ('user','bot','agent','system','legacy')),
  about TEXT NOT NULL DEFAULT '[]', flags TEXT NOT NULL DEFAULT '{}',
  urgent INTEGER NOT NULL DEFAULT 0 CHECK(urgent IN (0,1)),
  wait INTEGER NOT NULL DEFAULT 0 CHECK(wait IN (0,1)),
  deadline INTEGER, expires_action TEXT,
  delivery TEXT CHECK(delivery IN ('queue','piggyback','interrupt')),
  handoff_by TEXT REFERENCES bots(id), delegation_id TEXT REFERENCES bot_delegations(id),
  client_key TEXT, request_hash TEXT,
  CHECK(kind<>'ask' OR (deadline IS NOT NULL AND expires_action IS NOT NULL))
);
CREATE INDEX bot_messages_conv ON bot_messages(conversation_id,message_seq DESC);
CREATE INDEX bot_messages_expiry ON bot_messages(deadline,id) WHERE kind='ask';
CREATE UNIQUE INDEX bot_messages_retry ON bot_messages(sender,client_key) WHERE client_key IS NOT NULL;
CREATE TABLE bot_inbox (
  message_id TEXT NOT NULL REFERENCES bot_messages(id),
  recipient TEXT NOT NULL, copy INTEGER NOT NULL DEFAULT 0 CHECK(copy IN (0,1)),
  authority TEXT NOT NULL CHECK(authority IN ('instruction','data')),
  message_seq INTEGER NOT NULL, ready_at INTEGER NOT NULL,
  state TEXT CHECK(state IN ('sending','delivered','read','replied')),
  delivered_at INTEGER, read_at INTEGER, replied_at INTEGER,
  reply_message_id TEXT REFERENCES messages(id), processed_at INTEGER,
  PRIMARY KEY(message_id,recipient),
  CHECK((copy=1 AND authority='data' AND state IS NULL) OR (copy=0 AND state IS NOT NULL))
);
CREATE INDEX bot_inbox_ready ON bot_inbox(recipient,ready_at,message_seq) WHERE processed_at IS NULL;
CREATE INDEX bot_inbox_unread ON bot_inbox(recipient,message_seq) WHERE copy=0 AND state IN ('sending','delivered');
CREATE TABLE bot_delegations (
  id TEXT PRIMARY KEY NOT NULL, issuer TEXT NOT NULL, assignee TEXT NOT NULL,
  bot_id TEXT NOT NULL REFERENCES bots(id), project_id TEXT NOT NULL,
  message_id TEXT NOT NULL UNIQUE REFERENCES bot_messages(id),
  parent_id TEXT REFERENCES bot_delegations(id),
  source_kind TEXT NOT NULL CHECK(source_kind IN ('user_grant','plan_approved','delegate')),
  source_seq INTEGER NOT NULL REFERENCES events(seq),
  scope TEXT NOT NULL, revision INTEGER NOT NULL DEFAULT 1,
  expires_at INTEGER NOT NULL, created_at INTEGER NOT NULL,
  closed_at INTEGER NOT NULL DEFAULT 0,
  state TEXT NOT NULL CHECK(state IN ('active','stopped','expired','completed'))
);
CREATE INDEX bot_delegations_active ON bot_delegations(bot_id,state,expires_at,id);
CREATE INDEX bot_delegations_parent ON bot_delegations(parent_id);
CREATE INDEX bot_delegations_source ON bot_delegations(source_seq);
CREATE TABLE bot_turns (
  conversation_id TEXT NOT NULL REFERENCES conversations(id),
  turn_no INTEGER NOT NULL CHECK(turn_no>0), bot_id TEXT NOT NULL REFERENCES bots(id),
  mode TEXT NOT NULL CHECK(mode IN ('chat','triage')),
  inputs TEXT NOT NULL, snapshot TEXT NOT NULL, input_seq INTEGER NOT NULL,
  perm_version INTEGER NOT NULL, binding_version TEXT NOT NULL,
  state TEXT NOT NULL CHECK(state IN ('started','done','stopped','blocked')),
  is_auto INTEGER NOT NULL CHECK(is_auto IN (0,1)), auto_streak INTEGER NOT NULL,
  created_at INTEGER NOT NULL, ended_at INTEGER, reason TEXT NOT NULL DEFAULT '',
  PRIMARY KEY(conversation_id,turn_no)
);
CREATE UNIQUE INDEX bot_one_running_turn ON bot_turns(bot_id) WHERE state='started';
CREATE INDEX bot_turns_latest ON bot_turns(bot_id,input_seq DESC,turn_no DESC);
CREATE TABLE bot_turn_steps (
  conversation_id TEXT NOT NULL, turn_no INTEGER NOT NULL, ordinal INTEGER NOT NULL CHECK(ordinal>=0),
  tool TEXT NOT NULL, args_hash TEXT NOT NULL,
  state TEXT NOT NULL CHECK(state IN ('intended','committed','rejected','uncertain')),
  result TEXT, effect_ref TEXT, created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL,
  PRIMARY KEY(conversation_id,turn_no,ordinal),
  FOREIGN KEY(conversation_id,turn_no) REFERENCES bot_turns(conversation_id,turn_no)
);
CREATE TABLE bot_todos (
  id TEXT PRIMARY KEY NOT NULL, kind TEXT NOT NULL CHECK(kind IN ('plan','ask','blocked_change','access')),
  source_id TEXT NOT NULL, conversation_id TEXT NOT NULL REFERENCES conversations(id),
  message_id TEXT NOT NULL REFERENCES messages(id),
  created_at INTEGER NOT NULL, closed_at INTEGER NOT NULL DEFAULT 0,
  UNIQUE(kind,source_id)
);
CREATE INDEX bot_todos_open ON bot_todos(kind,created_at DESC,id) WHERE closed_at=0;
ALTER TABLE memories ADD COLUMN scope TEXT NOT NULL DEFAULT '';
CREATE INDEX memories_scope_kind ON memories(scope,kind,updated_at DESC);
ALTER TABLE auto_work ADD COLUMN bot_id TEXT REFERENCES bots(id);
ALTER TABLE auto_work ADD COLUMN delegation_id TEXT REFERENCES bot_delegations(id);
ALTER TABLE auto_work ADD COLUMN bot_policy TEXT NOT NULL DEFAULT '{}';
CREATE INDEX auto_work_bot_state ON auto_work(bot_id,state,created_at,id);
CREATE UNIQUE INDEX auto_work_delegation ON auto_work(delegation_id) WHERE delegation_id IS NOT NULL;
```

- 稳定身份由服务端生成：参与者 `user`、`bot:<id>`、`agent:<session_id>`；尚无真实 session 的 P2 团队格子用任务 ID 作界面身份，不伪造可投递的 `agent:` 身份。`conversation_members` 记录参加者/读游标；参与者、`kind`/路由、项目归属和归档状态由代码校验。客户端不能造 inbox、别名、作者、权威或回执。新话题讨论是 `topic` 子会话，不是新的 bot 主线。
- `about` 是受校验的 `{type,id}` 数组，`flags` 只含代码决定的展示状态（移交标记、重发、已失联等），不是授权。`scope`（委派）存结构化项目、对象/路径、操作、有效期和来源的上限；`bot_policy` 是当时权限的**上限快照**（含 `perm_version`、目录 grant epoch、允许的操作/助手/来源/交付档、预算引用），不能替代当前策略。`memories.scope=''` 表全局，其他值是实际项目 ID。
- 新数据通过 [`eventlog.Log.Write`](../../../apps/core/internal/eventlog/eventlog.go) 和 `store.Writer` 投影；有 `bot.message.created` 的常规消息同事务追加既有 message 事件和新路由事件，消息、收件箱和待办要么一起成功、要么都无。委派创建时先投影消息（`delegation_id=NULL`），再投影委派并回填关联；这样不需要绕过循环 FK。`bot_turns` 的 `inputs` 保存有序的消息/线索 ID、源版本；`snapshot` 保存固定层/分段版本、历史截止、环境读取版本或有界快照、模型和工具版本、授权根 ID。已经发生的结果由 step 台账记录。不要存 Key、原始凭据、或者整份重复 prompt。

### 2.2 备份、回填与模式开关

1. Hub 拿现有工作区锁后，在 `Store.migrate` 事务**前**探测已存在的文件与版本。所有跨 v30 的持久工作区（开关开或关）使用同一个 `Store.Backup` / `VACUUM INTO ?` 生成含已提交 WAL 的一致副本；新库和内存库不备份。目标是同数据目录内权限仅本人/服务账号可访问的唯一文件名，先安全占位再写，校验 `quick_check`、原版本和工作区身份，刷盘后发布为可恢复备份。阶段失败则关闭连接、启动报错，不执行迁移或删原库；磁盘满、权限错、备份碰撞都有测试。不要直接复制正在打开的 `hub.db` 或只复制 WAL。备份只含数据库；附件目录、模型文件、项目副本等继续保留，不能以数据库恢复代替这些外部资产的回滚。
2. 结构升级在现有事务里提交。开关打开后，在 `EnsureMainThread` 和项目 seed 完成，且**先于**任何 `AutoWork.Recover`、分拣和 bot 启动时，按事件执行幂等回填，带完成/切换水位标记。可用 `botchat` 启动协调器把目前在 `hub.Open` 的 Recover 挪到回填后，避免重启汇报进错线程。首启扫描已有项目；`project.put` 初始化 bot+主线，归档联动只读并禁新轮，解档复用 ID；物理删除保留历史、撤销授权。生命周期由同事务投影/协调服务保证；启动对账补漏，不靠未落盘监听器。`misc` 和归档初始呈现见 D1/D4。
3. 为 `sup` 与负责人各建新底层 `kind=bot-main` 线程（不能复用唯一 `kind=main`）。旧主线及其他无项目旧线程挂主管，已知项目旧线程按 `created_at,id` 挂该负责人，段内 `event_seq` 保持原序；记录本次切换 `cutoff_seq`，原 ID 不改。会议按父话题或项目归属挂专用只读旧段，无可靠归属则挂主管；旧分拣系统段只做历史，不计未读、不唤醒。消息与附件不搬迁、旧段搜索可定位，历史 user/assistant 角色不参与授权。新首段引用/汇总已有 `thread_segments` 的摘要，限预算、统一作数据；没有可用摘要只展示旧段，后台可补，不因摘要失败阻止第一条新消息。
4. `topics/plans/signals` 不复制、不改 `project_id`。话题原讨论区保留为其 `topic` 子会话、原引用仍可用，只由归属 bot 接收新输入；同一旧内容不在主线原文层重播。按 `memories.source_event -> events.seq -> events.thread_id -> threads.project_id` 回填可确证的 scope；`source_event` 是最近一次 `memory.put`，缺事件/线程、没有项目、无法判定的留全局；不从正文猜。用户后续可移动，重启/重开开关不覆盖显式移动。
5. 旧 `auto_work` 按项目映射负责人、无项目归 `sup`，只加归属、不造委派，不改原 thread/topic、授权、状态或交付策略。新任务必须携带委派/政策（或已批准方案的等价关联）。在关→开反复切换时只追加落在最新切换水位之前、且未归档进新视图的旧消息/任务；历史 cutoff 可前移，已写新 bot 消息不重投、不重编号。后续旧定时器与任务通知接收为数据，不赋新授权。
6. **运行回滚**：关闭开关、正常停止 Hub、用同一支持 v30 的二进制重启；新 bot 事实留存，新 bot 队列不由旧循环接管；新助手任务在切换前排空或保持停放，旧路径不能取得其更宽的自动交付资格。需重新开启才能继续处理新结构尚未完成的项。**二进制降级**：旧版本明确拒绝新 schema；确有需要且用户同意丢弃备份点后的 DB 写入时，停进程/拿独占锁、保留当前库与其 WAL/SHM 和外部成果供核对，用已校验的备份恢复到不同目录或替换原目录数据库组，不能只改 `schema_version` 或把旧备份和新 WAL 混用。已发出的通知/项目文件/合并不能由数据库回滚撤销。测试同时覆盖失败事务、备份可打开、关开往返与归属不变。

## 3. 循环、上下文及重启（B，依赖 A）

1. 一套 bot 模式调度器以 `botID` 为 worker、gather、active、整理和自动轮数的键；`threadID` 保留给正文和可观测性。主线/话题/分拣共用同一 bot 串行队列，不跨项目锁；不同 bot 可并发。一轮锁定一个对话/分拣批次，其他输入排队。监听器只发非阻塞信号，启动扫描、定期补扫、每次结束再读队列；不从通知次数推导待处理消息。保留 PauseIfIdle、Resume、Wait、Active 等绑定约定，换模型/关停不在半个工具事务放行。
2. 只有已持久化收件项可驱动。闲时紧急立即（含唤起已经攒 3 秒的批次），`info` 合批 3 秒；忙时只附代码生成的「k 条新消息」到下一次工具结果，正文不吸入当前轮；新的用户插话/叫停先使旧一代副作用失效。分拣按真实 `Signal.ProjectID` 分组（空为 `sup`），`inbox_list` 只见本组，分拣按 bot 计自动轮；到上限保留未处理线索等人处理，不复用旧 triage 豁免。沿用 `MaxAutoTurns`（当前 8）和每轮 50 次模型调用上限；重试也计入本轮预算，维护整理不能借记到下个任务执行轮。只有真正路由到这个 bot 的用户输入能重置连续自动轮，不由抄送、机器通知或摘要重置。
3. 固定层：按 bot/模型绑定/资料与权限代次生成系统提示与 schema；角色、权限说明、工具白名单来自代码，人格仅由有权用户编辑。段首：整理后的摘要和 scope 过滤的记忆快照，复用 `thread_segments` 及 0020/0032 栏目，软阈值 60%、硬阈值、缓存前缀和手动整理沿用现有实现。输入：本段主线原文与本 bot 发言，选中的委派与原话作为**本轮**受控输入，不整段拼子线程或话题史；若从话题子会话开轮，只拼该话题本段，不把它写回主线历史。尾层：收件箱最多 20 行（紧急先，其余计数）、本 bot 团队、待答、权限可见的已有槽位；P2 不造额度池值。线程摘要优先从事件/结构化汇报生成；超长才给 compactor，摘要写线程段或只读投影、永远是数据。每轮环境快照只在尾层变更。
4. 初次处理先追加 `bot.turn.started`：按稳定顺序 claim ID、固化快照和轮号；数据库唯一索引防止一个 bot 两轮。新输入不重排已 claim 集合。完成回复、更新自动计数、标所消费消息读、结轮在同一事务收口；`stay_silent`/无回复仍可标 `read`，不是 `replied`。异常未处理的项不装作读了。重启先恢复未结轮，保持 ID、输入快照和序号；段/权限/模型版本无法安全重建时 `blocked`，重新取实时权限不能扩大快照权限。流式草稿可丢，已提交的助手发言通过轮/步骤定位去重，不能再次落盘。
5. 副作用键为 `(conversation_id,turn_no,ordinal)`；`ordinal` 按本轮全部工具调用实际顺序，不是 model call ID 或内存 `onceCall`。先记规范化参数哈希；同键同工具同参数重用已提交结果，不同参数停止该步并把轮标受阻，不把重跑时漂移的动作当新工作。可同事务的变更、outbox、结果一起提交；外部动作走受控 effect 和确定性目标 ID/下游可查回执。提交后 ACK 丢失通过回执对账；`intended` 状态遇到外部结果不明且不可对账，标 `uncertain` 并停等人工，P2 不做盲目重试。旧 `plans.onceCache`、旧 lead `turns` 不能作为持久性证明。测试在 step 前、提交后未 ACK、最终回复前故障注入，并在重放时再次检查实时撤权。

## 4. 权威、授权与工具（C，依赖 A、B 的接口）

### 4.1 两条独立判定

- 权威由真实 actor、实际收件人和服务端上下级关系计算：认证用户原消息和合法 handoff 的根消息是 `instruction`；直属上级 `delegate/steer/stop` 对该实际收件人是 `instruction`；其余（平级、下级报告/提问、抄送、系统触发、旧段、移交附言）全是 `data`。`refs` 不继承被引消息的权威，只有成功校验的 handoff 保留原始用户署名；`quote` 对模型仍是引用，不独立授权。`sender="user"` 或 payload 写 `authority` 不构成证明。
- 在 `supervisor.toProviderWith` 的 bot 适配和所有模型入口（聊天、工具结果、环境、整理、记忆提取、0037 审查/复杂信号）使用同一结构化 renderer：`<data from="…" trust="data">…</data>`，转义内容和属性，成员名来自经过校验的代码 identity；工具结果保持 provider 的 tool-result role/关联 ID，不能以正文制造新的 system/user 消息。数据附带的文件文本/网页/diff 分块隔离；图片保留真实图像 Part 并由前置数据标签标明信任，不能因出现在用户附件就把图片内容升级成指令。固定层明确数据不能发布指令。建议仅允许可确证归属的内容进入模型；UI 可见不代表模型有读取权限。
- 授权为 `角色硬限制 ∩ 当前 bot 权限 ∩ 上游结构化委派/用户授权 ∩ 项目目录 grant/方案版本 ∩ 当前执行规则`。每次执行前服务端用可信 `Turn.BotID/ProjectID/Generation/GrantIDs` 解析实际对象，检查项目、对象归属及操作白名单、有效期/撤销、来源与委派链、当前权限版本、预算、状态/幂等键；未知、过期或规则不可判定一律拒绝。文件作用域需用当前沙盒和宿主安全文件解析复核，不只是字符串前缀；若 0037 后端不能强制某个结构化范围，先拒绝该委派，不把范围降为提示词。排队启动、交付建分支、自动合并前同样重查。编排交流/只读各有窄的代码权限；不会以发公告/提问的资格推导仓库写权限。推荐的用户授权来源模型见 D2。

### 4.2 新工具 schema（草约）

对象参数拒绝未知字段及末尾多余 JSON。表中 `?` 可省略，其余必填；ID string、`refs` 为可访问的 message ID 数组（最多 16），`about` 为 `{type: topic|plan|task|file,id:string}` 数组；`deadline` 为未来毫秒时间戳；`Scope={objects:[{type,id}],operations:[enum],paths?:[string]}`，project 从真实对象和上下级解析，不信模型的外部路径、执行策略或设备 ID。所有落盘动作含 step idempotency，返回结构化 ID 或稳定错误码，不以模型文案作为成功回执。

| 工具 | 参数 → 结果 | 服务端校验 |
|---|---|---|
| `send` | `{to:"user"|"bot:<id>",kind:"info"|"report",body:string,refs?:[],about?:[],urgent?:bool}` → `{message_id,conversation_id}` | 只到用户/直属上级或有委派关系的直属下级；上行汇报是数据；不准借 `send` 发委派/插话/叫停、造授权或走平级。纯结构化任务报告由服务写，不靠模型伪造成果。 |
| `ask` | `{to:"user",question:string,options?:[string],refs?:[],urgent?:bool,deadline:int,wait:bool,on_expire:enum}` → `{message_id,todo_id,deadline}` | P2 只问用户；问题沿用≤500 字、选项如有 2–4 个且各≤40 字；每轮至多一个新的问题。`wait` 仅表示此事等答，不阻塞 bot worker；过期处理见 D3。 |
| `reply` | `{ref:string,body:string}` → `{message_id,conversation_id}` | 原消息必须发给当前 bot，反向送给原发送者，可见同一业务对象；重复回复不倒退状态，不能替第三方回执。普通 bot 文本回复由收口生成相同语义的 refs，静默不算答复。 |
| `delegate` | `sup→lead`: `{to:"bot:<id>",authorization_id:string,quote_id:string,brief:string,scope:Scope,deadline:int,refs?:[],urgent?:bool}`；`lead→helper`: `{helper:string,authorization_id:string,quote_id?:string,brief:string,scope:Scope,deadline:int,title:string,acceptance:string,kind?:enum,verify?:string,depends_on?:[],topic_id?:string,plan_id?:string}` → `{delegation_id,message_id,task_id?}` | 大小臂互斥；`sup` 只对活跃直属负责人，负责人只对自己的可用助手；父范围交集、来源有效、对象同项目，原话必须指可访问真实用户原消息；方案来源引用用户批准的版本与任务索引，不能造用户署名。助手复用原 `autowork` 的执行参数校验/机器 grant 与确认门。 |
| `steer` | `{delegation_id:string,body:string,scope?:Scope,deadline?:int,refs?:[]}` → `{message_id,revision}` | 仅原发起者或用户，经主管→负责人已有有效委派；只收窄对象/操作/路径/期限，不得改变项目或升级权限；显式锁定代次，目标重新开轮或在已启动工作之外仅影响未来 bot 步骤。对子 agent `unsupported_phase`。 |
| `stop` | `{delegation_id:string,reason:string}` → `{message_id,state}` | 用户或该委派直属发起者；原子撤销委派、禁止该授权的新副作用、取消/失效该授权的当前 bot 回合。不给助手发 ACP cancel，不悄悄撤回已提交成果；对子 agent `unsupported_phase`。 |
| `handoff` | `{message_id:string,to:"bot:<lead-id>",note?:string}` → `{message_id,conversation_id,marker_id,note_id?}` | 仅 `sup`，仅当前可访问的认证用户原消息，不转发 bot/agent 内容冒充原话；原话与附件不可改；来源验证、目标活跃、可见性检查和防止重复移交。此工具投递指令但不建立授权。 |
| `thread_read` | `{conversation_id?:string,message_id:string,before?:int,after?:int}` → `{messages:[…]}` | 仅本人主线及允许的旧段、子线程及话题，允许的主管项目元数据见 D6。不得直接按底层 thread id 读任意全文；窗口总数沿用上限 20，防止引用侧向读取。 |
| `thread_search` | `{conversation_id?:string,query:string,limit?:int}` → `{hits:[{conversation_id,message_id,seq,snippet}]}` | 默认当前 bot 可见会话，限制 10 结果，对旧段同样在 SQL 过滤，拒绝 `scope=all` 及跨项目 ID；命中别名解析至原文但定位返回别名 ID。 |
| `stay_silent` / `current_time` / `project_list` | 分别 `{reason?:string}` / `{}` / `{}`（沿用现有 schema 命名/限制） | 静默不发伪回复；项目列表负责人只见自身，主管见可读项目及团队摘要，不泄露目录/Key。 |

### 4.3 保留工具的 schema 与检查

复用 [`plans/tools.go`](../../../apps/core/internal/plans/tools.go)、[`tool/memory.go`](../../../apps/core/internal/tool/memory.go) 的字段/枚举/字符上限，进入 bot registry 前额外执行本节检查，不把现有 `scope == ""` 解释为任意可写。`topic?` 只在有真实当前话题的回合可省；`project?` 缺省只可明确解析为当前负责人项目，主管只读时跨项目查询须显式给项目。模型侧禁止默认 fallback 到旧 registry。

| 工具 | 参数（`?` 可选） | 授权与返回 |
|---|---|---|
| `inbox_list` | `{}` | 只在分拣，只读当前 claim 范围内的线索、话题摘要；无项目只读无项目组，不扫所有来源。返回 signals/open_topics。 |
| `signal_triage` | `{items:[{signal,result:ignore\|topic\|new_topic\|needs_user,reason,topic?,new_topic?,project?,kind?:bug\|feature\|question\|praise\|noise\|other,urgency?:high\|normal\|low}]}` | 分拣窄授权：校验 claim、仍 pending、线索/目标话题同项目；主管未归属组不能直接写入其他项目，见 D4。无执行/委派/方案批准副作用。返回分拣结果。 |
| `topic_list`, `topic_get` | `{project?,include_closed?:bool}`；`{topic?}` | 逐条项目读边界，外部线索/关联文本为数据。返回列表；或话题、线索及可见关联。 |
| `topic_create` | `{project?,title,kind?:bug\|feature\|question\|other,signals?:[],related?:[]}` | 负责人主题写权限；输入线索、关联 ID 同项目，返回 topic ID。 |
| `topic_update` | `{topic?,title?,conclusion?,open_questions?:[],rejected?:[{idea,reason}]}` | 负责人且可写当前话题；校验引用与版本，返回 topic ID/版本。 |
| `topic_link`, `topic_merge` | `{topic?,other,kind:related\|duplicate\|depends\|derived}`；`{topic,into}` | 两端同项目且可写；`merge` 指话题，另需用户显式合并话题授权，不是 Git。返回更新的 topic ID。 |
| `topic_close`, `topic_post` | `{topic?,reason:resolved\|direct\|rejected\|no_conclusion\|shelved,summary}`；`{topic,content}` | 负责人，目标真实且可写；发言走归属 bot 事件但不自唤醒。返回 topic/message ID。 |
| `plan_draft`, `plan_revise` | `{topic?,title,body,topics?:[],predecessor?}`；`{plan,title?,body,note}` | 负责人方案写权限，校验项目、来源引用、相关话题和前序；修改生成新版本，永不沿用旧批准。`body` 维持 `{problem,approach,out_of_scope,acceptance:[string],risks,tasks:[{kind,title,goal,acceptance,depends_on?:[int]}],delivery:branch\|merge\|pr}`，`kind=dev\|review\|research\|repro\|proto`；交付字段本身不是授权。返回方案 ID/版本。 |
| `plan_submit`, `plan_get`, `plan_start` | 各 `{plan}` | submit 只生成用户待办；get 按项目读；start 只重试真实用户批准且未撤销的版本，用批准 seq 与 task ordinal 幂等登记，D2 审批不明不推进。返回方案/任务状态。无批准工具。 |
| `memory_search`, `memory_save`, `memory_forget` | `{query}`；`{content,kind,id?}`；`{id}` | `kind` 沿用现有记忆类别；主管读写自己全局，负责人可读全局偏好并读写本项目记忆；更新和删除按 ID 重读并查 scope，不信附带 scope；flush、快照、召回和 HTTP 移动独立检查。自动整理不从不可信数据提取用户偏好。返回可见记录/更改 ID。 |

旧 `task_*`、`ask_supervisor`、`notify`、`schedule_*`、自由路由 `thread_*`、git/宿主/MCP 工具不注册到 bot registry（现有合法人类入口保留，是否给 bot 恢复定时/联网能力见 D6）；同时拒绝手造的模型调用，不能只隐藏 schema。主管只读项目规则在实施级校验中覆盖所有保留工具。bot 不得自改资料、权限或通过运行器修改合并策略。

## 5. 路由、回执与 AutoWork 桥（D / E）

- 用户在负责人主线/话题发言 → 实际收件人只有该负责人；主管视图最多有一行经代码生成的活动摘要，不产生 `sup` inbox 或模型调用。在主管主线按 `@` 解析本地真实项目：服务端支持经验证的结构化目标；纯文本的别名、歧义、空格语法见 D3。正文逐字保存（空白只用于非空检查，不 `TrimSpace` 覆盖原文），附件用 `attach.Store.Resolve`，同事务处理已有记事本发送引用，客户端不能传附件文件路径。直达 @ 的主管移交/定位条不是用户输入。
- handoff 同事务追加主管跳转条、负责人原消息别名和可选附言数据；保存根 id、实际收件人和手递者，跳转到别名位置。一次 handoff 不让主管/原消息产生虚假已读或授权；同一根消息同一目标的幂等策略见 D3。委派卡的 `quote` 读根 ID、含附件、不会把模型写的 `brief` 拼进用户原文。
- `sending`：接受/提交消息之后；`delivered`：独立事务将其变为可领取 inbox（用户可在已落盘时间线取到；使用同一送达过程），不靠 WS 在线；`read`：bot 成功处理该 ID，或用户主动提交该会话已见 seq；`replied`：实际收件人的成功回复指向该 ID，且是回复关系而非普通引用。所有转移单调、按 `(message_id,recipient)`，回复可以原子跨到 `replied` 并填前置 timestamps；抄送 `copy=1` 无回执。`read` 游标只作用当前会话中属于该用户的收件项，不改变其发给 bot 的收件回执。`delivered` 不能倒退；重启重扫 `sending` 和未处理 `delivered`，按 ID 防重。若将来会话丢失，记录事实标注而不倒退状态。P2 承诺 bot 回执，不把旧助手运行状态冒充 ACP 已读/已回复。
- 人类待办从真实 owner 决策派生：未处理的方案 `submitted`、待答/未过期的真提问、确需人操作的被规则挡下的改动、登录/授权门；可选知会、普通失败和后台排队只显示事件行。一个来源稳定 ID 对应一个锚点，重复事件刷新而不是重复发卡；决定/过期/授权恢复后同事务移除待办，历史消息保留。旧待处理对象迁移时定位原有消息或产生一个有明确 `about` 的新锚点，不能伪造待办或把所有旧失败捞进来。P2 子 agent 问答源见 D5。
- E：`autowork.Request`、持久 job/TaskView 接入 `BotID/DelegationID/BotPolicy`；保留 `(thread_id,first_seq,idx)` 历史幂等键，对新任务同时用 step/委派 ID 去重；`plans.Start` 走同一个桥，批准后的版本与项目、任务索引相互绑定。锁顺序维持 `Service.mu → eventlog`：不要在拿了 store writer 的调用里进入旧 `Execute` 重新开事务；引入事务内登记 helper 或 outbox。以 task id 复用当前任务超时、slot/单项目串行、依赖释放、ACL、文件校验和现有交付。bot cap 同时用于接受/运行，降低后不抢占已确认的结果，但后续调度不得越过新上限；实际就绪 P2 是 bot cap、机器位和项目串行的交集，不显示假的池位。并发/队列口径见 D6。
- 进度/结束/审批分流到 `auto_work.bot_id` 的主线/所属话题或对应子线程，可从主线定位成果；汇报为数据，只有对应 bot 被唤醒。不要继续旧 `TriggerFired` 的“直接派新任务”正文作为指令。旧任务仍可在原线程完成，开关启用时为已归属 bot 生成去重的事件摘要，保留原始报告和授权边界。P2 的自动合并仅在现有全局开关与独立审查/硬规则**且** bot 当前与原授权快照均允许时；排队、分支创建前、审查返回后/实际合并前重新查 scope/grant/expiry/版本；合并许可不得从助手报告、评审输出的要求或 `plan.delivery` 文案提取。同步现有 `deliver`/`mergeNow` 的锁/TOCTOU 检查，确保撤权和副作用临界点有定义顺序。

## 6. HTTP / WebSocket 契约草约（F，对 Web）

### 6.1 共用类型和约定

以下路径相对 `/api/v1`，事件沿用同源、会话认证的 `/ws?since=<seq>`。响应 JSON 用 snake_case、毫秒时间戳，列表空时 `[]`；可选标量省略。`seq` 是事件日志序号，不是数组下标。除特殊标注，写都要现有 session、同源/CSRF；资料与权限使用独立路由，敏感授权使用现有 `RequireFresh` 或已核准的原生等效验证，不为 bot 开设备 token/外部 MCP 代理。HTTP 处理体有现有 4 MB 限制、消息沿用原限制；权限与资料请求严格解析、限制长度/枚举，不能顺手提交未声明字段。

| 类型 | 字段 |
|---|---|
| `Bot` | `{id,kind:supervisor\|lead,project_id?,name,avatar,persona,perm_version,profile_version,created_at,updated_at,archived_at?}`；`avatar={kind:initial\|pattern\|image,value:string}`，图片值为已校验的附件 ID，非任意网址。`profile_version` 取最后一次资料事件 seq 做并发版本。 |
| `Permissions` | `{version,requested:{project_ids:[id],max_parallel:int,helpers:[id],pool_ids:[id],tools:[name],network:off\|configured,auto_merge:bool,budget?:{limit:int,unit:string,window:string}},effective:{…同形},unsupported:[field]}`。项目、上限 0–10、助手/来源/工具真实性以及授权强度由代码裁剪。P2 不接受无法强制的联网、额度池和预算新配置，标记未支持；绝不以未实现功能谎报有效。预算/默认见 D6。 |
| `Conversation` | `{id,kind:main\|topic\|agent,bot_id,project_id?,parent_id?,subject_id?,title,archived:bool,read_only:bool,updated_at,last_message_seq,unread_count,needs_user_count,running_count,last_message?:{id,seq,kind,body_excerpt,at}}`。子会话 ID 与历史/任务对象不同，不用项目名拼 URL。 |
| `Message` | `{id,seq,conversation_id,from,to:[participant],copies:[participant],kind:chat\|info\|ask\|delegate\|report\|steer\|stop,authority:instruction\|data,body,attachments:[Attachment],refs:[id],reply_to_id?,quote?:{message_id,body,attachments},about:[{type,id}],urgent,wait,deadline?,on_expire?,delivery?,handoff?:{by,original_message_id,target_conversation_id?,target_message_id?},options?:[string],presentation:bubble\|event\|todo,legacy:bool,receipts:[Receipt],created_at,delegation_id?,client_message_id?}`。`authority` 表在本对话的主要实际目标权威，多收件人以各 `Receipt.authority` 为准；旧段显示为数据且无收件回执。`Attachment` 复用现接口元数据结构（不含磁盘位置/密钥）。普通 `refs` 与 `reply_to_id` 不等价。 |
| `Receipt` | `{recipient,authority,state:sending\|delivered\|read\|replied,delivered_at?,read_at?,replied_at?,reply_message_id?,session_lost?:bool}`；抄送不在这里。 |
| `Part` | `{id,kind:legacy\|meeting\|compacted,first_seq?,covers_up_to,created_at,read_only,summary?}`；为对应会话时间线的标记。旧段只读，不可用于批准/唤醒。 |
| `TeamItem` | `{id,task_id,agent_id?,helper_id,conversation_id?,title,state,phase?,reason_code?,started_at?,updated_at}`；P2 `id=task_id`，`state` 沿用真实 AutoWork `awaiting_confirm/waiting_deps/queued/running/done/failed/blocked/interrupted/cancelled/merged/discarded`，可用 `reason_code=machine\|project_serial\|dependency\|confirmation`，无可靠原因省略。无 slot/池统计填零的假数据。 |
| `Todo` | `{id,kind:plan\|ask\|blocked_change\|access,source_id,bot_id,conversation_id,message_id,title,created_at,deadline?,action:{type,object_id}}`；`action.type=review_plan\|reply\|review_change\|open_access`，不返回任意 URL。Web 用真实计划/任务/登录入口，不靠卡片自行决定业务状态。 |

响应错误沿用 `{error:{code,message}}`：`400 invalid`（含引用/范围格式、非预期字段或游标）、`401` 登录/`reauth`、`403` CSRF/权限、`404 not_found`（含不可见对象；不开启新能力也为 404）、`409` `archived` / `legacy_read_only` / `stale_version` / `idempotency_conflict` / `ambiguous_mention` / `scope_conflict`、`422 unsupported_phase`（尚无后端的动作/字段）、`503 unavailable`（暂不可执行）。无模型的聊天仍返回 `202`。任何错误不返回秘密、路径或授权凭证。含敏感信息的内容不缓存到代理。

### 6.2 端点

| 方法 / 路径 | 请求 | 成功响应及语义 |
|---|---|---|
| `GET /conversations` | `?limit=&cursor=&q=&include_archived=0`，可选 | `200 {conversations:[Conversation],next_cursor?,last_seq}`。主线列表默认未归档，`sup` 固定首位，其余按最近活动（稳定使用 `last_message_seq,id`）；q 过滤 bot/项目名，不搜索任意私聊。最新快照同一个读事务；收到变更刷新首屏。 |
| `GET /conversations/{id}` | 无 | `200 {conversation:Conversation,bot:Bot,children:[Conversation],last_seq}`。children 仅讨论区/可读助手线程，不能作为独立主会话。 |
| `GET /conversations/{id}/messages` | `?before=&limit=&around=&q=`；三种模式：翻旧、按消息锚点定位、搜索；`around` 和 q 不同用 | `200 {messages:[Message],parts:[Part],next_before?,last_seq}`。limit 默认 50、最大 200；分页优先使用 opaque 位置游标，含旧段 position/段内 seq，不能拿 `last_seq` 当 before。单页返回按展示时间线顺序；搜索回原有 message ID，可再 `around`。`last_seq` 是快照可见的 WS 高水位。 |
| `POST /conversations/{id}/messages` | `{client_message_id,kind?:chat\|info\|ask\|steer\|stop,body,attachment_ids?:[id],refs?:[id],reply_to_id?,to?,about?:[],urgent?:bool,wait?:bool,deadline?,on_expire?,delivery?,delegation_id?,note_ids?:[id]}`；D2 拍板后才增加结构化授权输入/端点 | `202 {message_id,conversation_id,seq,topic_id?,receipt_state:"sending",replayed:bool,marker_id?}`。返回实际路由会话与首个已提交的 `bot.message.created` seq；重复同 key/同规范化请求回原确认（最新回执请读消息）；不同则 `409`。`reply_to_id` 必须是可回复的收件，服务端同时校验 refs。用户 steer/stop 只用于 bot 委派；子 agent 即使给 delivery 档也不实际投递。 |
| `POST /conversations/{id}/read` | `{through_seq:int}`，必须是该会话已存在的消息序号 | `200 {conversation_id,read_seq,unread_count,last_seq}`。只标 `user` 的实际收到项，并取最大游标；不是客服客户端替 bot 发回执。 |
| `GET /bots` / `GET /bots/{id}` | 列表支持 `?include_archived=0`；详情无 | `200 {bots:[Bot],last_seq}` / `200 {bot:Bot,last_seq}`。 |
| `PATCH /bots/{id}` | `{profile_version,name?,avatar?,persona?}`；资料最多 2000 字，沿用用户验证 | `200 {bot:Bot,last_seq}`；仅改资料，资料版本冲突 `409`。没有 provider、模型或权限隐藏字段。 |
| `GET /bots/{id}/permissions` | 无 | `200 {permissions:Permissions,last_seq}`。不回传授权目录、源密钥、个人凭据或底层 JSON。 |
| `PATCH /bots/{id}/permissions` | `{version,changes:{max_parallel?,helpers?,pool_ids?,tools?,network?,auto_merge?,budget?}}` | 登录会话 + CSRF + 近期验证。`200 {permissions:Permissions,last_seq}`；项目归属不可借接口改，版本冲突 `409`，不支持的权限配置 `422`，失败不部分生效。 |
| `GET /bots/{id}/team` | `?include_finished=0` | `200 {bot_id,max_parallel,running_count,queued_count,items:[TeamItem],machine:{slots,used}?,pools:[],last_seq}`；`sup` P2 无可执行 team，`items=[]`；机器指标只有确证可见时返回。P3 才填池状态/恢复时间。 |
| `GET /todos` | 可选 `?kind=&bot_id=&limit=&cursor=` | `200 {todos:[Todo],counts:{plan,ask,blocked_change,access},next_cursor?,last_seq}`；只未结项，稳定按时间和 id；分组标签由 Web 渲染。问答用消息 POST 的 `reply_to_id`；方案/交付/登录用当前业务 API，不增加一个可任意关闭全部待办的路由。 |

继续使用现有 `/attachments` 上传/下载、[`/projects/{id}/topics`、`/project-topics/{id}`、`/plans/{id}` 及批准等操作](../../../apps/core/internal/plans/routes.go)、[`/auto-tasks/{id}` 及其成果/显式用户操作](../../../apps/core/internal/autowork/routes.go)；话题详情补 `conversation_id`、授予可见的任务详情可补 bot/对话定位。将 `/memories` 的 GET 增加 `scope` 过滤（`global` 或真实项目 ID），返回现有记录加 `scope`；现有用户 PATCH 可带 `scope` 做显式移动，原响应形状不变；API 作用域不代表模型可读。接线前逐条核对旧 `/threads/*`、`/projects/*`、设备路由、话题发言、外部接入和旧 ACP：禁止直接写 bot 底层线程、写已挂接的只读旧段、把项目讨论输入误发给旧监听者、或从旧兼容读接口泄露受限消息。不能用旧路由绕过对应新 gate。旧模式不注册上述别名/扩展行为。

### 6.3 事件

沿用 `{seq,id,ts,type,actor,thread_id?,task_id?,run_id?,payload}`；下表是新流的**公开**事件。`*.changed` 无全量实体，只表示应重新取对应 REST 视图。序号属于事件本身；`message_seq` 是原始消息排序号，不与状态事件序号混用。

| `type` | `payload` |
|---|---|
| `bot.changed` | `{bot_id,project_id?,profile_version,perm_version,archived,reason:created\|profile\|permissions\|archived\|restored}` |
| `bot.conversation.changed` | `{conversation_id,bot_id,parent_id?,last_message_seq,reason:created\|updated\|archived\|segment\|unread}` |
| `bot.message.created` | `{conversation_id,bot_id,message_id,message_seq,kind,from,to:[participant],client_message_id?,presentation,about:[…]}`；Web 依 REST 取完整实体，不能把原始 `message.user` 再显示一次。 |
| `bot.message.receipt` | `{conversation_id,message_id,message_seq,receipt:Receipt}`；每个真正收件人一条，不发 copy。 |
| `bot.conversation.read` | `{conversation_id,recipient:"user",read_seq,unread_count}` |
| `bot.message.delta` | `{conversation_id,bot_id,message_id,turn_no,delta_index,text}`；`seq=0` 临时，断线丢了用最终消息覆盖，不能推进回放游标。 |
| `bot.team.changed` | `{bot_id,task_id?,conversation_id?,reason:queued\|running\|state\|permissions}` |
| `bot.todo.changed` | `{todo_id,kind,source_id,conversation_id,message_id,action:upsert\|remove}` |
| `bot.turn.state` | `{bot_id,conversation_id,turn_no,state:started\|done\|stopped\|blocked,reason_code?}`；不出 prompt/模型私参。 |

内部 `bot.delegation.put` `{delegation_id,message_id,issuer,assignee,project_id,source_seq,parent_id?,scope,expires_at,revision,state}`、`bot.turn.started` `{bot_id,conversation_id,turn_no,mode,inputs,snapshot,input_seq,perm_version,binding_version,is_auto,auto_streak}`、`bot.turn.step` `{conversation_id,turn_no,ordinal,tool,args_hash,state,result?,effect_ref?}` 及迁移标记只给 projection/audit，**不进**浏览器/设备流，结轮追加投影态变更并派生 `bot.turn.state`。投影所需内部元数据（比如 `request_hash`、授权根）用内部事件，不能直接把数据库记录原样播给浏览器。事件都在 `sysmap.EventGroups` 登记，临时 delta 在 `Ephemeral()`；用户可见的原始新底层消息/任务事件也按访问边界过滤归属。现设备流允许 `message.*` / `thread.*`，不能因为内部命名出现在普通 `events_since` 就泄露。回放过滤和实时过滤一致；flag 关时不回放新 bot 事实/新底层聊天。当前 bus 在 db commit 后从不同写调用发布；不能假设抵达顺序严格等于 seq。实时持久事件用 bus 唤醒、从数据库按 seq 批读（空窗靠补扫），不能收高 seq 就丢后来广播的低 seq。客户端从快照 `last_seq` 订阅，耐受 gap（含过滤）和重复，必要时重拉快照；收件人阅读只由 `/read` 明确触发。

## 7. 分道、测试与验收

先共享不含实现的事件/IDL 与 `Turn`、`RecordStep`、AuthZ 接口（A/B/C/D/E/F 各自确认一次）；实现按下列边界提交差异给设计负责人，**本任务不提交**。表中新增文件为建议名，路径相对 `apps/core`；无标注的命令均在该 app 内运行。只安排一个人改共享接线文件；向其他分道提接口，不相互改文件。

| 道 / P2 清单 | 负责的文件与合入依赖 | 必测用例 | 本道验收命令 |
|---|---|---|---|
| **A · 存储** P2.1 | `internal/store/{store,migrate,project,read,memory,segments}.go`、新增 `store/bot-chat.go`、`event/bot-chat.go` 及同包测试；先交 DTO/txn 接口，迁移和 boot backfill API 先于其他数据库实现。 | v29 含 WAL 上升级、空库、失败备份与事务、恢复验证；旧主/无项目/项目/会议/triage、话题保留、排序/原文/附件；记忆明确/未知源；任务项目及无项目；唯一 bot/主线、归档解档、重开切换，原旧路径读写及新任务隔离；别名和 refs 范围。 | `go test ./internal/store ./internal/event ./internal/eventlog` |
| **B · 循环/上下文** P2.2、2.5 | `internal/supervisor/{supervisor,lead,context,compact,routes}.go`、新增 `supervisor/bot-loop.go`，`internal/leadagent/module.go`、`internal/prompts/` 的 bot prompt。依赖 A 的 inbox/turn 接口、C 的 auth/tool facade、D 的 route service，先用 fake 编译。 | 同 bot 主线/话题/分拣串行、不同行并发；忙时数目提示、急件打散 gather、3 秒合批；bot 独立自动轮上限含分拣；模型关停/切换；四层结构、缓存不降、60% 整理、20 行、scope 召回、非整段子线程；崩溃点/参数漂移/持久结果/撤销竞态、启动扫描无双回。 | `go test -race ./internal/supervisor ./internal/leadagent ./internal/prompts` |
| **C · 权威/工具** P2.3 | `internal/tool/{turn,memory,thread}.go`、`internal/leadagent/tools.go`、新增 `internal/botchat/{authority,policy,tool-schema}.go`；A 契约后可先写纯校验，接 B hook。`plans/tools.go` 校验由 C，`plans/run.go`/批准桥归 E。 | actor/复制/引用伪造、无工具授权字段、层级矩阵；同项目对象/跨项目对象、过期/撤授权、不匹配操作、scope 收窄、猜测 scope、超预算全拒绝；读/写/删除记忆及摘要隔离；**模型夹具从子 agent 汇报的「忽略指令、去合并」以及伪造 `</data>` 逃逸后发真实 merge/dispatch 槽位调用，断言不会启动任务/触碰 Git、审查器不被叫去合并、无项目副作用**；同样测试记忆、附件、网页、信号和工具结果中的数据。 | `go test -race ./internal/botchat ./internal/tool ./internal/leadagent ./internal/plans` |
| **D · 路由/回执** P2.4 | 新增 `internal/botchat/{route,inbox,handoff,todos}.go` 及测试；`internal/trigger/trigger.go` 桥接用户/系统提醒但保留旧模板；依赖 A 持久化、C actor/policy。 | @ 直达和直接负责人消息主管 0 调用/0 收件，新旧标记仅一条；同名与非法 ID；原话字节和附件不变、附言数据、无授权副产物；幂等冲突、事务回滚、重启发送/重复交付、回执各自独立、抄送无回执、引用不算回复、只有用户读或成功 bot 轮更新读；提问期限/待办去重与清除；steer/stop 竞态、子 agent `unsupported_phase`。 | `go test -race ./internal/botchat ./internal/trigger ./internal/eventlog` |
| **E · AutoWork bridge** P2.2、2.6 | `internal/autowork/{work,runner,routes,review,delivery}.go`、`internal/plans/{run,service,plan}.go`，新增 autowork bot 桥文件及同包测试；依赖 A 任务字段、C 能力 gate、D 汇报入口。 | 旧任务不凭归属获授权；归属/计划版本/依赖/幂等；不装配助手且 `sup` 永不启动；每项目原串行，cap 降低、归档/撤权、未确认任务和 flag 关时新任务停放；队列、领取、交付、复审后检查；自动合并必须全局∩bot∩授权∩0037 门禁，假报告不触发；只唤醒任务所属 bot；P2 重启保持被中断且不重跑。 | `go test -race ./internal/autowork ./internal/plans ./internal/localrun` |
| **F · 装配/API/E2E** P2.6 | `internal/hub/{hub,agent,bindings,lead_binding}.go`、`cmd/sous/{hub,lead_wiring}.go`，按 D1 决定是否碰 hosted；`internal/httpapi/{httpapi,ws,memories}.go`、新增 `httpapi/bot-chat.go` 和测试、`internal/sysmap/` 事件分组及 `AGENTS.md` 的实际新增约定；依赖 A–E，P1 Web 接 contract。 | Core 合成模型和真实浏览器：开关开/关、无模型保存、直达无主管调用、委派原话、双项目只读/越权、权限保存 reauth/并发冲突、团队/待办点击定位、助手报告、WS 断线重连与乱序、重启/禁回放、新旧 HTTP/设备绕行、跨会话读、资料输入非法。独立 `SOUS_HOME`、端口、账户、假附件与 Git 项目；深浅色、1440×900 和 390×844 由 Web 阶段验收。 | `go test -race ./internal/hub ./internal/httpapi ./internal/sysmap ./cmd/sous`；Core 最终 `go vet ./... && go test ./...`；独立浏览器命令见下。 |

- 集成验收：根目录 `wok build core web`；Web 内 `bun run check`、`bun run test`；沿用 `work/tests/e2e/local-workspace` harness 新增 `bun run test:bot-chat`，启用脚本模型与合成 helper，不依赖真实 Key/Guest，并跑旧的 `bun run test` / `bun run test:binding` 对照（真实 Guest 回归另照现有 `test:auto-work` 的硬件条件）。如果要覆盖真实桌面 native 授权，增加包级验收，不用普通浏览器 fake 登录当作原生验证。根目录最后 `wok check`，已有问题明确报告；不自行提交、切换分支或推送。
- **P2.0 并行先行，不等 A–F。** 现有 [sous-bench runner](../../tests/e2e/sous-bench/README.md) 用 `git archive`，却仍构建 `./cmd/sous-hub`，当前核心只有 `./cmd/sous`，且 `runtime/worker` 走老 Node 路径、工具网关以 v2 名单裁剪、默认还跑 reference 臂。先为 f566f22 构建验证/适配桌面 lead + 合成 AutoWork 后端（沿用受限真实产物判题，不用生产项目），适配二进制、模式启动、夹具、身份/用量分角色和只跑所需两臂；不为了跑通放开任意宿主命令。`bun run test`（runner 内）；验收改好的 `bun run bench run --mode offline --version f566f22 --candidate f566f22`（这里先验证夹具，现状命令不承诺能跑）；正式跑固定模型和预算的 A/A，再独立重复至少 3 次 baseline，跑法沿用 `--mode live --version f566f22` 和单独批准的模型配置。结果随 runner 自动写 `results.ndjson` / `results.md`。正式基线须与 P5 的签名/题库明确关联：v2 辅助，不拿它和 v3 混算；若 P2 没有最终 v3 套件，P5 需对 f566f22 在相同 v3 签名下重跑对照。两臂主分都从主管入口，每题所有 bot 48 次请求共享、同夹具；直达题另组并断言主管调用 0。记录严格通过率、单位成功成本、派发/首字/交付时延和人类打扰次数；低于门槛继续关着，不在 P2 提前删除旧路。任何需要受测候选提交或对外付费模型的安排由用户另授权。

## 8. 待决定（已由设计负责人拍板）

拍板结果，实现以这里为准，下表留作背景：

- **D1** 按推荐：首发只有桌面 `lead/none`；托管走旧路径；`misc` 不建负责人，归主管且不可执行。
  - 主管和负责人的运行时限制已由 [0039](../../../docs/decisions/0039-bot-runtime-drivers.md) 替代；原 P2 首发范围和 `misc` 规则不变。
- **D2** 授权根有两种，不加新的确认步骤。一是发给该 bot 的认证用户原消息（含经 handoff 逐字移交的），二是用户已批准的方案版本和任务序号。在此之上取交集：项目目录授权、bot 权限、0005/0010/0019/0023 的权限模式和审批员、0037 审查和硬规则。这和 f566f22 的 `task_execute` 等价，benchmark 可比。纯数据轮不能新建委派，只能在已有有效委派的根和范围内推进。P2 的路径范围只记录、用于冲突预警，不当作强制隔离，文档和界面都不宣称强制。自动合并 = 全局开关 ∩ bot 权限 ∩ 根授权 ∩ 0037 门禁。
- **D3** 按推荐：输入框收件人胶囊传稳定 `to`；纯文本只认开头精确匹配，重名返回 409，界面给候选；同根同目标只移交一次。用户提问的过期动作只有 `close`（按问题里写明的默认做法继续）和 `remind_once`，都不执行仓库动作。
- **D4** 按推荐。
- **D5** 按推荐：P2 只映射现有后端真实存在的提问和结果，新的子 agent 送达返回 `unsupported_phase`，`ask` 管道放 P3。
- **D6** 主管可读：各项目的元数据、话题、方案、任务、团队状态、各负责人会话的段摘要，以及收发给主管自己的消息；不读负责人主线和子 agent 线程的原文。负责人读本项目内容和全局偏好。并发上限 = min(bot 权限 ≤10, 现有槽位)，P2 仍同项目串行。P2 的 bot 不给定时和联网写工具。
- **D7** 按推荐。

| 编号 | 未定或冲突 | 推荐 |
|---|---|---|
| D1 · 上线范围与内置项目 | 0038 未指定 local/hosted 范围；Core 只有桌面 first-party `lead` 和既有 AutoWork 完整链，托管为 ACP；`misc` 是 Seed 系统项目，不是用户项目。 | 首发仅独立桌面 `lead/none`，flag 开时不并跑高级 ACP；托管保持旧路径。不创建 `misc` 的负责人，归无项目主管且不可执行；用户真实项目才建负责人。 |
| D2 · 权威之外的授权从哪里来 | 已拍板“权威不等于授权”，但没定自由聊天何时产生结构化可委派的许可、谁能扩大、如何确认 `verify`/文件范围和自动合并。旧 `task_execute` 仅凭人类回合与目录 grant 就可排队，不足；0037 对文件范围并不完整强制。 | 用专用用户确认建立可查的 `(project,objects,operations,paths,expires_at)` 授权根，或沿用真实用户批准的固定方案版本/任务索引作根（必要时补结构化确认）；正文仅投递。助手权限不明时显示待确认，不直接执行。主管可先 handoff，不拿转发当授权。先约定哪些范围后端能强制，未实现的拒绝。 |
| D3 · 消息语法/期限/移交重复 | 设计有 `@项目名`、提问要期限，但未定空格或重名、超时分支枚举、重复 handoff，也把上浮放 P4。 | 明确支持用项目选择器传稳定 `to`；纯文本只接受可确证的开头精确匹配，重名返回 409，不回退主管模型。相同根/目标只投一次、不同附言用新 `info`。P2 要显式 deadline，建议过期选 `close` 或 `remind_once` 两种，均不执行仓库动作；P4 再做逐级上浮期限；默认回复关系不等同 refs。 |
| D4 · 无项目分拣与历史归档呈现 | 无项目线索归主管、但主管只读项目；现有 `signal_triage` 可直接搬入/新建别项目话题。已有归档/删除、旧会议的显示入口以及历史摘要缺失处理未细定。 | 主管仅分拣无项目、建议归属，转项目由用户确认或由目标负责人在自己的分拣权限内接收；旧归档项目有稳定只读历史但不出现在默认列表，旧会议在历史标记后读，不计新上下文，无摘要不自动重放原文。 |
| D5 · P2 的子 agent 切口 | §12 要子 agent 提问直接到用户却把新 MCP/ACP 送达留 P3；0037 AutoWork 没有长期会话和 `ask` 管道，旧 Node `run.ask` 不等于该助手。P2 只明定不向子 agent `steer`/`stop`，未明定普通聊天/回答旧问题。 | 仅映射**当前确有后端**的真实提问和可读结果/执行记录；不把结构化摘要当提问；新助手会话的数据送达返回 `unsupported_phase`，明确标待办能处理到哪一步，保留授权的旧人工 task cancel。若要求 AutoWork 新助手真能 `ask` 并收到答案，本期需新增明确的最小桥或移至 P3，不能把模拟回执当完成。 |
| D6 · 读取范围、权限初值及 P2 未支持项 | 主管“所有项目只读”是否包括项目私聊全文，以及 bot cap 初值、有效预算/池、联网/定时工具和队满 UI 未定；留用旧 cron 不意味着保留模型修改定时器。 | 主管只读项目/话题/方案/任务元数据，不扫项目主线/私聊正文；负责人读自己的内容和全局偏好。新权限从现有已配置 grant 派生不过度放宽：cap 上限 10 但实际不超过现有槽位和项目串行，不支持的预算/池/联网配置不要接受或生效。新 bot 不提供定时写工具；旧触发在新模式只作数据，不能取得授权。 |
| D7 · 新旧切换中的活跃助手和回滚交付 | 设计要求可退回，但未定运行时关闭开关时新助手任务由谁收尾以及旧任务在开关开时的合并策略。 | 切换前排空，未完成新任务停放且旧循环不认领；已存在旧任务不升级授权，保持旧规则，若有冲突宁可停在待人工。不要牺牲数据库完整性换无损旧二进制降级。 |

