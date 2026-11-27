# P4 Core：协作会话与 Hub 调度

本计划以已接受的 [0039](../../../docs/decisions/0039-bot-runtime-drivers.md) 为运行时边界；对照 [调研](p4-research.md)、[BaoCode 调研第 3 节](baocode-study.md#3-多会话协调状态排队等待汇报) 和 [待办](../backlog.md)。本分支的 0039 文本仍显示 Proposed，接受状态由设计负责人确认，G 道不代改 ADR。

## 权限、状态、会话

- 平级只发 `tell` 和 `ask`，均为 `data`。由 Hub 从认证调用和活跃会话成员身份确定发件人；不能声明 actor、authority 或扩权。主管收到每条平级往来的一句摘要，不收全文；全文只存在协作会话详情，不沿主管模型上下文回灌。
- 进度（完成、编译通过等）写共享团队状态、待办及 `bot.team.changed`，不入平级队列。测试、构建等长操作使用现有后台执行路径；bot 不等待其前台完成。等 X 完成使用一次性完成事件订阅，由 Hub 查验 X 的可见性并唤醒；已完成对象在建立订阅时即兑现，不等下一次事件。
- 每次协作建独立会话，有参与者、话题、开始/结束时间；结束后只读。先支持两个活跃负责人；会话外不允许随意投递。旧会议迁移成只读协作会话，保留原会议、消息、分钟稿和历史引用；迁移只加不删，迁移号为落地时当前最大值加一（分支起点最大 40；B/H 如有抢号报协调者）。

## 投递与防失控

- `normal` 在轮末处理；`low` 可合并；平级 `interrupt` 只表达叫停或缩小范围的请求，仍是 `data`。Hub 复用 P3 取消栅栏，只能让收方在同一协作中的自动轮让出执行，不能叫停普通工作、视平级发件人为合法 steer 发令方，或绕过上级授权。
- 有效期：`tell` 默认 30 分钟、`ask` 默认 2 小时。用同会话、发件人与收件人作用域验证 `supersedes`；同作用域同合并键只留最新的待处理项。相同内容哈希去重；不跨参与者或会话误合并，不撤回已领取内容。
- 每 bot 最多 50 个待处理项；新项超出时丢最老的 low 并记事件，没有可丢 low 则拒收并给明确回执。轮末只投一份摘要：共几条、哪些过期/被替代、当前有效的待做事项和引用；不逐条重放。Hub 负责编制摘要及 `InboxItem` 语义字段（ID、seq、ref、可信 actor/authority 等），B 道契约负责驱动输入和执行器。
- 同一会话的每对 bot 最多 12 轮。以可信状态写入、工具副作用和持久内容哈希判定进展，不接受模型自报；连续 3 轮没有新状态、没有工具副作用且内容重复（含空轮）则停止并通知上一级。每 bot 采用滚动一小时窗口，自动轮默认最多 30、可配置，不能靠重启重置；每轮最多 50 次工具调用由 B 道执行器计数。
- 写入和计数在 Hub/Store 原子持久化，领取、超时、唤醒和收口须幂等；迟到的结果不能重新打开会话。对用户的交互不消耗自动轮额度。

## 提问逐级上浮

- 子 agent→负责人（10 分钟）→主管（30 分钟）→用户（无期限、进入待办）。若子 agent 直接归主管，走实际管理链，不虚构负责人。能答就保持源问题引用回传，已答或关闭不再浮；超时原会话留下事件并恰好上浮一级。用户待办只在抵达用户层时建立一次，不再 P3 双投递。平级 ask 的消息有效期独立于管理链的答复期限。
- 提示词落地：给每个子 agent 互斥文件所有权；汇报附 `file:line` 和实际命令；主管每 5 轮检查卡点、闲置和长任务。一个行动只发一次，等待依赖用订阅。

## Web 接口草案

- `GET /api/v1/bot/collaborations?bot_id=`：按成员过滤，返回 `{items:[{id, participants, topic, started_at, ended_at, read_only, legacy_thread_id?, stop_reason?, paused_reason?, resume_at?}]}`。`GET /api/v1/bot/collaborations/{id}` 返回会话和按 seq 排序的 `{messages, events}`；结束与迁移记录只读。旧会议正文通过已有只读历史 API 获取。仅认证的 Hub 用户查询，机器人不经此接口获得他人全文。现有负责人直接控制 `stop` 在同一 writer 中结束该负责人的活跃协作（`user_stopped`）；已结束的不改原因。小时额度只暂停（`paused_reason=hourly_quota`、`resume_at` 为 Unix 毫秒），恢复后发事件并清空。
- `GET /api/v1/bot/collaborations/queue?bot_id=`：待处理计数和摘要/状态，不返回待办之外的内部运行时输入；`GET /api/v1/bot/collaborations/{id}/questions` 返回关联问题的当前持有层级、期限与状态（若没有关联，空列表）。继续用已有待办 API 答用户层问题。全局 `GET /api/v1/bot/questions?status=open` 为 `{items:[{id, conversation_id, collaboration_id?, from, to, holder_layer, deadline, status, summary?}]}`；原会话消息页 `question_events` 含 `question_id/from_layer/to_layer/waited_minutes/at`。`bot.collaboration.question.changed` 只通知重新拉取。
- WebSocket 使用现有认证/重连机制；`bot.collaboration.changed` 携带 `collaboration_id`、`bot_ids` 与 `reason`，`bot.collaboration.queue.changed` 携带 `bot_id`、`collaboration_id` 与 `reason`，均作重新拉取的信号，不含原文。进度走 `bot.team.changed`。不增加绕过 Hub 权限的 Web 发信接口。

## 验收

逐条规则的定向单测：权限、只读迁移、摘要隔离、状态与订阅、队列默认值及各终态、层级/期限/去重、滚动额度和重启、连续无进展与 12 轮硬停、工具额度 B 契约。脚本模型 Core E2E 覆盖两个负责人 tell/ask、替代、过期、interrupt、订阅、上浮、两种停止和队列 50 上限。整合树验收运行 `go vet ./... && go test -race -p 1 ./...` 与根目录 `wok check`；同一台机器一次只跑一个全量 race，由协调者排队。计划与实现分开提交。
