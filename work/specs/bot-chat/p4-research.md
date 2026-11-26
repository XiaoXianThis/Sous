# P4 调研报告：bot 之间消息、协作会话、逐级提问与防失控

调研基线：当前工作区 `main`，HEAD 为 `67326ff`，工作树包含 P3 大量已修改/未跟踪文件。本文只记录现状，不改产品代码。

## 1. 现在 bot 之间的消息走到哪一步

### 现状

- **没有 bot↔bot 专用会话类型。** 当前 `conversations.kind` 只有 `main`、`topic`、`agent`，没有 `peer`、`bot` 或 `collaboration`；表约束见 `apps/core/internal/store/migrate.go:656-665`，Go DTO 和主线/子会话读取见 `apps/core/internal/store/bot-chat.go:98-149`。因此当前不能表达“两个负责人之间的一条独立会话”或跨项目协作会话。
- **当前 bot 消息路由仍以主管/负责人层级为中心。** `resolveDestination` 只允许从主管主线解析 `bot:<id>` 或 `@项目名`；非主管或非主线不能解析任意目标，见 `apps/core/internal/botchat/route.go:277-329`。输出落盘时，非所属 bot 的输出只在目标为该 bot 的主管/直属关系且有活动委派时通过，见 `apps/core/internal/botchat/route.go:361-399`。这不是平级线程路由。
- **权威判定已经把平级消息视作 data。** `ClassifyAuthority` 只有认证用户、合法主管 handoff、直属上级的 direct `delegate/steer/stop` 才返回 `Instruction`；其余返回 `Data`，见 `apps/core/internal/botchat/authority.go:89-117`。因此设计 2.2 的“平级是 data”原则在当前纯函数层面已经满足，但当前没有平级消息的可达路由。
- **平级发 `delegate`、`steer`、`stop` 当前不会被接受。** `steer/stop` 的控制检查要求调用方是用户或委派的原发 bot，并且委派必须是主管→负责人、不能是其他关系，见 `apps/core/internal/botchat/policy.go:451-474`；`delegate` 的授权链也只允许主管给 bot、负责人给 helper，见 `apps/core/internal/botchat/policy.go:405-415`。换言之，没有“负责人 A 对负责人 B”这一委派关系，平级控制会拒绝。
- **负责人工具表面上有 `send`，但不是可用的平级通信能力。** `send` 的 schema 允许 `user` 或 `bot:<id>`，见 `apps/core/internal/botchat/tool-schema.go:205-215、250-257`；负责人 P2 registry 也会按 handler 注册 `send/ask/steer/stop`，见 `apps/core/internal/leadagent/tools.go:239-287`。但实际路由/输出只允许当前 bot 的收件人、主管关系或已有合法委派；没有 peer conversation、平级授权和摘要挂接。因此目前不能确认负责人能成功给另一个负责人发 `info/ask`；从现有约束看，该能力缺口应按“没有”处理，而不是把 schema 当成功能。

### 缺口与建议落点

- 在 `internal/store` 增加专门的 peer/collaboration conversation/member/摘要投影，或扩展 `conversations.kind`；不能复用 `main`，因为当前 `conv_main` 每 bot 唯一且消息归属是单 bot。
- 在 `internal/botchat/route.go` 增加平级目标解析和 `ask/info` 白名单；在 `authority.go` 保持平级恒为 `Data`；在 `policy.go` 明确拒绝平级 `delegate/steer/stop`。
- 在 `internal/leadagent/tools.go` 接入真正的 peer `send/ask` handler；不要仅扩大 `destination` schema。
- 在 `internal/supervisor/context.go` 接主管摘要；见第 5 节。

## 2. 旧会议线程在哪里，迁移后是什么状态

### 现状

- 旧会议仍是通用 `threads` 中 `kind='meeting'` 的线程；会议状态、主持人和分钟稿由事件投影到 `threads` 与 `minutes`，见 `apps/core/internal/store/meetings.go:20-56`。读取接口 `Meetings`、`Minutes`、`LinkedMeeting` 见 `apps/core/internal/store/meetings.go:58-83`。
- 旧 schema 明确保留 `threads.meeting_topic`、`meeting_status` 和 `minutes`，见 `apps/core/internal/store/migrate.go:502-507`。
- Bot 迁移会把旧 meeting 挂进 `conversation_legacy_parts`，并标为 `meeting`；迁移表只允许 `history|meeting|triage`，见 `apps/core/internal/store/migrate.go:678-684`。HTTP 的 `botParts` 将其返回为 `read_only=true`，见 `apps/core/internal/httpapi/bot-pages.go:35-67`。
- Web 已经有旧会议只读标识：`ChatPanel` 对 `part.kind === 'meeting'` 显示“历史会议 · 只读”，见 `apps/web/src/components/ChatPanel.tsx:304-315`；旧会议仍由 `Message`/`MeetingView` 处理，见 `apps/web/src/components/Message.tsx:332-388` 和 `apps/web/src/components/ChatPanel.tsx:304`。
- **没找到** bot↔bot 会议协议、协作会话主持人协商或会议专用 bot 工具。当前会议是旧 thread/minutes 体系，不是 P4 的协作会话。

### 缺口与建议落点

- P4.2 应在 `internal/store` 新增协作会话类型、成员和只协调的消息约束；不要把旧 `meeting` 重新变成可写 bot 会话。
- `internal/httpapi/bot-pages.go`/`bot-views.go` 继续以 `Part.read_only` 暴露旧会议；新协作会话应有独立的 conversation DTO 和权限检查。
- Web 入口建议挂在现有 `bot-api.ts`、`bot-session.ts`、`Shell.tsx`/`ChatPanel.tsx`，但当前没有现成组件可直接复用为多 bot 协作画布。

## 3. 提问路径、回复、deadline 和 expired_outcome

### 现状

#### P2 bot ask：直接进入用户待办

- P2 `ask` schema 强制 `to=user`、未来 `deadline`、`on_expire=close|remind_once`，见 `apps/core/internal/botchat/tool-schema.go:254-257`；解析器再次校验 deadline/options/refs，见 `apps/core/internal/botchat/tool-schema.go:338-343`。
- Bot 输出的 `ask` 也必须是 bot→user，并通过 `validExpiry`，见 `apps/core/internal/botchat/route.go:417-423`。因此 P2 bot ask 不会上浮到其他 bot，而是用户待办路径。
- 待办锚点由 bot message/ask 事件投影生成；P2 的 HTTP 待办接口在 `apps/core/internal/httpapi/bot-work.go:252-315`（当前工作树版本）处理 ask 过滤和列表，实际 bot message 展示字段在 `apps/core/internal/httpapi/bot-views.go:275-319`。

#### P3 子 agent ask：当前已接到所属 bot并抄送用户

- 子 agent ask 写入一条 ask，并建两个 route：agent→user 的 direct 收件，以及 agent→所属 bot 的 CC data 收件，见 `apps/core/internal/botchat/agent-ask.go:28-42`。
- 所属 bot 收到的是一个 urgent 的系统 info 唤醒锚点，正文只写“子 agent 提问，待回答”，真正问题通过 ref 解析，见 `apps/core/internal/botchat/agent-ask.go:50-70`。因此当前实现不是设计要求的“子 agent→bot 能答→再逐级上浮”，而是“同时进用户和所属 bot上下文”，bot 还没有把问题重新 ask 给主管的逐级链路。
- 负责人可用 `reply` 回答 agent ask 的 handler 已接入，见 `apps/core/internal/leadagent/tools.go:364-380`；但这是对 agent ask 的回答，不是 P4 的 bot→bot 上浮。

#### deadline / expired_outcome

- agent ask 的 deadline 取请求 deadline、授权截止时间和 `MaxAgentAskWait=20m` 三者最小值，见 `apps/core/internal/botchat/agent-ask.go:13-17`；open ask 还按 agent 去重，见 `apps/core/internal/botchat/agent-ask.go:18-26`。
- ask 状态持久化为 open/answered/expired/closed（类型定义见 `apps/core/internal/store/bot-agents.go:240-250`）。过期时关闭 todo；`remind_once` 追加一次提醒，否则终止，见 `apps/core/internal/botchat/agent-ask.go:73-91`。
- HTTP 根据已提交的提醒证据或 todo 关闭证据返回 `expired_outcome`/`closed_reason`，见 `apps/core/internal/httpapi/bot-agent-conversation.go:104-163`。当前已覆盖 `reminded|closed` 的 P3 展示，但没有 P4 逐级上浮中的每级 deadline、转交期限或“某一级已答”的状态链。

### 缺口与建议落点

- 在 `internal/botchat/route.go`/新 peer route 中加入 ask 的上浮状态和原 ask 引用链；每级必须带自己的判断后再向上问，不能复制同一用户待办。
- 在 `internal/store` 扩展 ask 状态/expiry outcome，使一条源问题能够记录当前层级、每级答复、上浮目标和最终用户 todo；HTTP 在 `bot-agent-conversation.go` 之外抽出通用 bot ask view。
- P2 现有“直接用户待办”要保留，避免把尚未启用 P4 的 ask 误路由成平级或上浮消息。

## 4. 防失控：轮次、调用上限和无进展

### 现状

- 单 bot 单轮模型调用上限是 `MaxSteps=50`；重复相同工具调用最多 2 次，`MaxAutoTurns=8` 是触发器连续自动轮上限，见 `apps/core/internal/supervisor/supervisor.go:30-46`。
- bot loop 按 bot 的 `AutoStreak` 判断自动轮是否达到上限并停止继续处理，见 `apps/core/internal/supervisor/bot-loop.go:499-503`；旧 supervisor 也在 `apps/core/internal/supervisor/supervisor.go:523-535` 处理停止和一次性用户通知。
- P3 的模型/ACP 调用有持久 turn/step/call 账本和幂等重放，但在当前检索范围内**没找到**独立的 `MaxAgentCalls` 或“每 bot 每轮 50 次”之外的 MCP 调用计数常量；P3 主要依赖 turn/step 状态、授权和 request id 幂等。调用持久化实现见 `apps/core/internal/botchat/agent-mcp.go:137-175`。
- **没找到** P4 所需“每对 bot 线程最多 12 轮”的计数器、线程级 turn limit、连续 3 轮无新进展判定或双方各写一句结论的自动收口。现有 `MaxAutoTurns=8` 是按当前 supervisor/bot 的自动轮 streak，不是按 bot 对之间的线程。
- 现有 P3 agent summary 会区分自述 progress、verified、phase、blocked、ask，并在超过 6 条或摘要预算时压缩，见 `apps/core/internal/supervisor/agent-summary.go:71-84、151-229`；这是事实摘要，不是“无进展”判定。

### 缺口与建议落点

- `internal/store` 增加 peer thread turn ledger：pair key、turn number、progress fingerprint/新事实水位、no-progress streak、结论消息 ID。
- `internal/supervisor/bot-loop.go` 继续保留每 bot 的 `MaxAutoTurns` 和 `MaxSteps`，但 peer 协作调度器另加 pair cap=12、no-progress=3；不要用全局自动 streak 代替 pair 计数。
- “进展”建议由已持久化结构化事实/任务状态/新引用决定，而不是只比较模型文本；收口动作必须是可幂等的系统/机器人结论消息。

## 5. 主管上下文：线程摘要、收件箱摘要，以及 P4 挂点

### 现状

- 当前 supervisor context 明确按固定层、段首摘要、本段消息、变化中的 tail 组织，见 `apps/core/internal/supervisor/context.go:22-52`；子 agent 原文不直接并入主管上下文。
- 收件箱摘要在 `apps/core/internal/supervisor/context.go:990-1018` 生成，最多按当前摘要逻辑压缩，并对负责人补充 agent groups/detail。
- 主管可读各项目负责人的段摘要：循环项目时读取负责人主线的 `LatestSegment`，并追加“负责人段摘要”，见 `apps/core/internal/supervisor/context.go:1021-1057`。该读取受 `ReadSegmentSummary` 权限检查保护。
- P3 子 agent 的结构化滚动摘要存储于 `AgentSummary`，来源按 bot/project/task/conversation 校验，且只读摘要/结构化事实，不读子线程全文，见 `apps/core/internal/supervisor/agent-summary.go:241-310`。

### 缺口与建议落点

- P4 的“每个 bot↔bot 线程滚动摘要”最自然挂在 `internal/store` 的 conversation summary/segment 投影，类似 `AgentSummary` 但 key 应为协作 conversation ID；由 `internal/supervisor/agent-summary.go` 或新增 `peer-summary.go` 做结构化事实和有界 compaction。
- 主管环境层可在 `context.go:1004-1018` 的 inbox enrichment 后增加 peer thread groups，或在 `context.go:1021-1057` 项目摘要区增加各线程一行；建议只注入 `{对方、主题、消息数、最新结论、状态/是否需主管}`，不注入平级线程全文。
- 需要单独区分“负责人主线段摘要”和“平级线程摘要”，否则 P4 摘要会错误地看起来像负责人主线授权/指令。

## 6. Web 是否已有 bot↔bot 线程或协作会话展示

### 现状

- Web 类型只声明 `main|topic|agent` 会话和 `children`，没有 peer/collaboration kind，见 `apps/web/src/lib/bot-api.ts:18-35、229-230`。
- 当前真实 UI 可以展示负责人主线、topic/agent 子会话、团队/额度/送达状态；`ChatPanel` 根据 `agent` detail 展示子 agent 线程，见 `apps/web/src/components/ChatPanel.tsx:97-105、304-317`；`Shell` 通过 `children` 和 parent 返回主会话，见 `apps/web/src/components/Shell.tsx:282-330`。
- `BotDialogs` 展示工具权限（包括委派、steer、stop），见 `apps/web/src/components/BotDialogs.tsx:147-154、200-235`；`BotParts` 展示 ask 卡片和回答/关闭状态，见 `apps/web/src/components/BotParts.tsx:132-160`。
- 旧会议仍有专用 `MeetingView`/`Message` 展示，但这是旧 meeting，不是 bot↔bot 协作，见 `apps/web/src/components/ChatPanel.tsx:304`、`apps/web/src/components/Message.tsx:332-388`。
- **没找到** bot↔bot 线程列表、协作会话画布、双 bot 头像协作条或 bot 线程摘要专用组件。当前协作展示组件只能复用/扩展 `ChatPanel`、`Shell`、`BotParts`、`bot-api.ts`、`bot-session.ts`。

### 缺口与建议落点

- P4 API 先扩展 `apps/core/internal/httpapi/bot-views.go`/`bot-chat.go` 与 `docs/api/core-bot-chat.md`，再扩展 `apps/web/src/lib/bot-api.ts` 的 conversation kind/detail/message 类型。
- UI 落点建议：会话列表和详情沿用 `Shell.tsx`/`ChatPanel.tsx`；双参与者头像和协作状态在新的小组件中实现；消息类型沿用 `BotParts.tsx`。不应把旧 `MeetingView` 改成可写协作会话。

## 7. 与 P3 的冲突面

### 当前工作树证据

- `git status --short` 显示 `internal/hub/*` 多个现有文件已修改：`apps/core/internal/hub/agent.go`、`bindings.go`、`bot-chat.go`、`cloud_link.go`、`hub.go`、`model-profile.go`；并有大量未跟踪 `bot-agent-*.go`，包括 assembly、authority、launch、merge、pool、quota、recovery、runner、session、stop、summary、team、tools、views、warnings 等。
- `internal/autowork/*` 现有文件已修改：`bot-rules.go`、`bot-work.go`、`delivery.go`、`helpers.go`、`review.go`、`routes.go`、`work.go`；同时有大量未跟踪 P3 文件，包括 `agent-recovery*.go`、`merge-*.go`、`scheduler*.go`、`scope-warnings*.go`、`bot-merge-authority_test.go` 等。
- `internal/botchat/*` 也正被 P3 改动：现有 `handoff.go`、`inbox.go`、`policy.go`、`route.go`、`todos.go`、`tool-schema.go` 修改，且有未跟踪 `agent-*.go`；`internal/supervisor/bot-loop.go`、`context.go`、`compact.go` 修改，且有未跟踪 `agent-summary.go`。

### P3 分工证据与 P4 影响

- P3 G 道明确由 Hub 装配 `Router.Agents`、生产 AgentLedger、授权/能力档位，见 `work/specs/bot-chat/p3-g-wiring.md:5-26`；并要求修改 `internal/supervisor/bot-loop.go`、`internal/leadagent/tools.go`、`cmd/sous/bot-wiring.go` 的 P3 工具接线，见 `work/specs/bot-chat/p3-g-wiring.md:21-24`。
- P3 G 还负责 agent summary source/接线，见 `work/specs/bot-chat/p3-g-wiring.md:56-64`；恢复、调度、叫停、额度和最终发送门禁均会经过 Hub/AutoWork，见 `work/specs/bot-chat/p3-g-wiring.md:75-106`。
- P3 B 的合并队列、写回、候选、agent 任务授权也在 `internal/autowork`，见 `work/specs/bot-chat/p3-g-wiring.md:126-167`。

### 结论与建议

- P4 不应直接重写当前 P3 正在接线的 `internal/hub/*`、`internal/autowork/*`、`internal/botchat/route.go`、`internal/botchat/policy.go`、`internal/supervisor/context.go`；应先提出接口，尤其是 peer conversation、summary source、ask escalation、pair turn budget 的窄接口。
- P4 首批容易冲突的文件：`internal/hub/bot-chat.go`/`hub.go`/`bot-agent-*.go`，`internal/autowork/scheduler*.go`/`bot-work.go`/`delivery.go`，`internal/botchat/route.go`/`policy.go`/`tool-schema.go`，`internal/supervisor/context.go`/`bot-loop.go`，以及 HTTP/Web 的 bot conversation 视图。
- 当前没有 Git index unmerged conflict，但工作树重叠很大；这是“共享工作区正在施工”的集成冲突风险，不应通过回滚或覆盖现有改动解决。

## 需要设计负责人拍板的问题

1. **平级线程的数据模型**
   - 选项 A：新增 `kind=peer` conversation，两个负责人作为 members。优点是能严格表达 pair、摘要和回执；缺点是迁移、API、Web 类型都要新增。
   - 选项 B：复用某一负责人主线，另一负责人作为收件人。改动小，但会污染主线上下文/权限，无法可靠实现每对 bot 12 轮，**不建议**。
   - 选项 C：新增统一 `kind=collaboration`，成员可多于两个，pair 线程作为一种协作会话。适合 P4.2，但需要额外限制 P4.1 两 bot 白名单。

2. **协作会话和旧 meeting 的关系**
   - 选项 A：协作会话完全新建，旧 meeting 永久只读。边界最清晰，推荐。
   - 选项 B：把 meeting 迁移成 collaboration。历史兼容和分钟稿关联复杂，且可能误把主持人/旧权限带进新模型。
   - 选项 C：只读 meeting 作为 collaboration 的 `legacy part`，但不能写入；能保留历史定位，同时不改变旧数据。

3. **逐级提问是否保留当前 P3 双投递**
   - 选项 A：P4 改为严格逐级：agent→所属 bot；bot 能答则 reply，不能答才 bot→上级；主管仍不能答才用户 todo。语义最符合设计，但要新增每级状态/期限。
   - 选项 B：保留 agent ask 同时直达用户和 bot，bot 只做旁路摘要。实现简单、不会阻塞用户，但不是真正逐级上浮。
   - 选项 C：仅 P4 的 bot↔bot ask 逐级，P3 agent ask 继续双投递。兼容性最好，但两套提问语义并存。

4. **“新进展”的可验证定义**
   - 选项 A：按结构化事实、任务状态、引用水位或新结论判断。可审计、抗模型改写，推荐。
   - 选项 B：按消息文本 hash/相似度判断。实现快，但模型换说法可能被当作进展，或重复事实被误判。
   - 选项 C：由 bot 工具显式提交 `progress` 标记。语义清楚，但模型可能误报，必须和持久事实交叉验证。

5. **12 轮和 MaxAutoTurns 的计数范围**
   - 选项 A：12 轮按协作 conversation，MaxAutoTurns 按每个 bot；两者独立，符合设计，推荐。
   - 选项 B：12 轮按 bot pair，不区分协作会话。能防跨线程绕过上限，但会把多个主题互相牵连。
   - 选项 C：统一全局 bot 自动轮预算。实现最简单，但不满足“每对线程 12 轮”和“按 bot”两个独立约束。

6. **主管看到平级摘要的触发方式**
   - 选项 A：每条平级消息更新结构化摘要，主管下一轮环境层只读一行。及时、可控，推荐。
   - 选项 B：达到消息数/时间阈值才 compactor。模型调用少，但主管可能暂时看不到关键变化。
   - 选项 C：仅在协作会话结束时生成摘要。最省资源，但不符合“滚动摘要”。

7. **P4 与正在施工的 P3 接线方式**
   - 选项 A：P4 先新增独立 `peer.go`/`collaboration.go` 和接口，最后由 Hub 单点装配。最少碰撞，推荐。
   - 选项 B：直接扩写 P3 当前 `route.go`、`context.go`、`hub/bot-agent-*`。短期快，但容易覆盖共享工作区改动。
   - 选项 C：等 P3 全部提交后再做 P4。冲突最小，但延后设计验证和接口反馈。
