# core-topics-plans

话题与方案（决策 0034）的 HTTP 接口。提供方是 core 的 `internal/plans`，在所有 Hub 上装配；使用方是 web。所有路由都要登录，写操作要 CSRF 令牌（`httpapi.Routes` 的 `protect`）。请求体是 JSON，未知字段返回 400。错误格式与 `core-hub-http.md` 相同：`{"error": {"code": "invalid" | "not_found" | "unknown", "message": "…"}}`，`invalid` 的 `message` 可以直接给用户看。

## 对象

- **线索 Signal**：`id`、`project_id`（可以为空，表示还没归属）、`source`（`manual`、`github`…）、`author`、`url`、`content`、`attachments`（附件 id）、`urgent`、`status`（`pending` 待分拣 / `ignored` 已忽略 / `topic` 已归入话题 / `needs_user` 待你判断）、`kind`、`urgency`、`reason`、`topic_id`、`received_seq`、`created_at`、`triaged_at`、`updated_at`（毫秒）。
- **项目话题 ProjectTopic**：`id`、`project_id`、`thread_id`（讨论区线程，`kind: topic`，用通用的线程和消息接口读写）、`title`、`kind`、`status`（`open` / `closed`）、`stage`（`discussing` / `planned` / `executing` / `resolved` / `ended`）、`close_reason`（`resolved` / `direct` / `rejected` / `no_conclusion` / `shelved` / `merged`）、`heat`（线索数）、`board`（`conclusion`、`open_questions[]`、`rejected[{idea, reason}]`）。列表里另带 `group`（`needs_you` / `discussing` / `executing` / `ended`）、`plans[]`（`id`、`title`、`version`、`status`）、`tasks[]`（`id`、`title`、`kind`、`state`、`plan_id`）。
- **方案 Plan**：`id`、`project_id`、`topic_id`（主话题）、`topic_ids`、`previous_id`（上一版）、`predecessor_id`（前序方案）、`version`、`title`、`status`（`draft` / `pending` / `approved` / `executing` / `done` / `rejected` / `superseded`）、`body`、`note`（这一版改了什么）、`approved_by`（只会是 `user`）、`approved_via`（`plan_page` / `main_chat`）、`approved_at`、`reject_reason`、`task_ids`。
- `body` 的固定栏目：`problem`、`approach`、`out_of_scope`、`acceptance[]`、`risks`、`tasks[{kind, title, goal, acceptance, depends_on[]}]`（`kind` 是 `dev` / `review` / `research` / `repro` / `proto`，`depends_on` 是排在前面的任务序号）、`delivery`（`branch` / `merge` / `pr`）。正文里的 `[#seq]` 必须是方案话题讨论区里的消息，`[signal:id]` 必须是同一项目的线索，否则起草和修订被拒绝。

## 路由

| 方法和路径 | 说明 |
|---|---|
| `GET /api/v1/signals?project=&status=&all=1` | 列出线索，最新的在前。`project` 为空是未归属的线索，`all=1` 是全部项目。`status=ignored` 只列 30 天内被忽略的 |
| `POST /api/v1/signals` | `{project_id, text, source?, author?, url?, attachments?}`。按指纹去重（渠道自己的 id，否则规范化后的正文和链接）：新建返回 201，重复返回 200 和已有的线索，`duplicate: true` |
| `POST /api/v1/signals/{id}/restore` | 把 30 天内被忽略的线索放回待分拣 |
| `GET /api/v1/projects/{id}/topics` | `{topics: ProjectTopic[]}`，带 `group` |
| `POST /api/v1/projects/{id}/topics` | `{title, kind?, signals?}`，用户手动建话题和它的讨论区 |
| `GET /api/v1/project-topics/{id}` | `{topic, signals}`，`topic` 另带 `links` |
| `POST /api/v1/project-topics/{id}/close` | `{reason, summary?}`；有执行中的方案时拒绝 |
| `GET /api/v1/projects/{id}/plans` | `{plans: Plan[]}` |
| `GET /api/v1/plans/{id}` | `PlanView`：`{plan, previous?, versions[], comments[], tasks[], topic?}` |
| `POST /api/v1/plans/{id}/approve` | `{via: "plan_page" \| "main_chat"}`。只有 `pending` 的方案能通过；通过后立即按顺序登记任务（见下）。任务没能全部登记时返回 400，方案保持 `approved`，可以用 `start` 重试 |
| `POST /api/v1/plans/{id}/start` | 已通过的方案重新登记任务；同一方案重复调用得到同一批任务 |
| `POST /api/v1/plans/{id}/reject` | `{reason?, close_topic?}`；话题回到讨论中，或者结束为“未通过” |
| `POST /api/v1/plans/{id}/comments` | `{section, index, text}`：对一个栏目的一段（列表栏目的第 `index` 条）写评论 |
| `POST /api/v1/plans/{id}/request-changes` | `{note?}`：把评论和说明作为用户消息发到话题讨论区，叫醒负责人修订 |

以上写操作都返回最新的 `PlanView`（`comments`、`request-changes` 同样）。

## 任务和确认

- 方案通过后，任务按 `body.tasks` 的顺序登记为本机助手任务（`core-desktop-auto-work.md`）：发起对话是主话题的讨论区，`topic_id` 是主话题，`plan_id` 是方案，`source_seq` 是 `plan.approved` 事件的序号，`index` 是任务序号，`depends_on` 换成前面任务的 id。用户的通过就是确认，任务不进 `awaiting_confirm`。
- 负责人在话题里派的任务（`task_execute` 带 `topic` / `plan`，或者在讨论区里不填）挂在那个话题下，结果贴回讨论区。话题有线索（外部来源）时任务先等用户确认，除非它属于已通过的方案。
- 方案的全部任务 `done` 或 `merged` 后，方案变成 `done`，主话题结束为“已解决”。

## 对话里的消息

助手消息的 `kind`：`triage_summary`（主对话：一次分拣的摘要，`source.counts`）、`plan_review`（主对话和讨论区：方案待确认，`source.plan_id`、`source.project_id`、`source.topic_ref`、`source.version`）、`plan_status`（讨论区：方案通过、开始、完成，话题被并入）、`topic_done`（主对话：话题或方案完成）、`signal`（讨论区：并入的新线索）。紧急的新话题另发一条 `notice`。

## 分拣

收件箱有待分拣的线索，满 20 条、最早的等了 30 分钟、或者有新的紧急线索（“线上”“崩溃”“支付失败”等字样）时，Hub 在隐藏的 `kind: triage` 线程里追加 `trigger.fired`（`kind: triage`）。负责人在这个线程里只有 `inbox_list` 和 `signal_triage` 两个工具；线索原文是数据。分拣线程、话题讨论区都不出现在 `GET /threads` 和项目对话列表里。
