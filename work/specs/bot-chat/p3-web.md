# P3 网页接入：真实接口的增量

P3.5 已按夹具画好团队格子、额度表、送达切换和冲突预警（67326ff）。这份只写接到 `docs/api/core-bot-chat.md`「P3」一节时还缺的部分。视觉一律照 `design.md` 第 8、9 节；本文给出的文案、图标、尺寸是定稿，执行方不改、不加。没写到的视觉问题停下来问，不自己设计。

## 1. 阻塞工作待办 `kind=blocked_work`

- 类型：`BotTodoKind` 加 `blocked_work`；`counts.blocked` 读进来。旧的 `blocked_change`（挡下的改动）保留不动。
- 待办列表分组顺序：方案拍板、提问、挡下的改动、**受阻的工作**、登录和授权。新组图标用词表的「失败」（圆圈感叹号），行样式照 9.7（56 高，36 圆，第二行「来自 官网 · 10:40」）。
- 行标题用接口 `title`；没有 `title` 时用下表文案。第二行在「来自 … · 时间」后面不再加原因。悬停 `data-tip` 写原因全文，未知代码写「需要处理（<原始代码>）」。

| `reason_code` | 文案 |
|---|---|
| `detached_head` | 项目不在任何分支上，没有派出去 |
| `binding_changed` | 项目目录或分支变了，工作已停下 |
| `unreported_changes` | 助手说没改，副本里却有改动 |
| `recovery_uncertain` | 重启后接不上，不确定做到哪了 |
| `recovery_evidence_incomplete` | 重启后证据不全，分支已保留 |
| `evidence_incomplete` | 收尾证据不全，没有合并 |
| 其他 | 需要处理 |

- 点一行：`action.type=open_task` 时，按 `anchor` 打开所在会话并定位高亮那条系统消息（同 9.7）；没有锚点时打开该任务的子 agent 线程；都没有就只关列表、不报错。
- 导航栏待办角标的数量把 `counts.blocked` 计进去。
- `bot.todo.changed` 到来时按现有方式重拉；未结项消失即从列表移除。

## 2. 合并原因补码

`mergeReasons` 增加：`verify_failed` →「合并后检查没通过，等你处理」；`verify_unproven` →「合并后检查没跑完，分支已保留」。其余沿用 9.6.2。

## 3. 成果弹窗的人工合并

`GET /auto-tasks/{id}` 的 `merge.approval` 存在时（P3 任务），成果弹窗底栏（9.9，52 高）：

- 左侧状态文字（注）：「等你确认 · 合并到 <target_branch>」；没有 `target_branch` 写「等你确认合并」。
- 右侧天蓝主按钮「合并」，左边次按钮「稍后」（只关弹窗）。
- 点「合并」：先走近期验证（复用现有敏感操作的验证流程），再 `POST /auto-tasks/{id}/merge`，请求体**原样**回传 `merge.approval` 对象，不增删字段、不改 `null`、不自己拼 `target_oid`。
- 结果：
  - `202`：按钮变为禁用的「已排队」，状态文字「已确认 · 排队合并」；之后以 `bot.team.changed` 和重拉为准，不自己宣称「已合并」。
  - `409 stale_version`：重拉任务；状态文字「主干刚变了，请重新确认」，用新的 `approval` 再次可点；新响应没有 `approval` 时隐藏按钮。
  - `409 needs_review`：隐藏按钮，状态文字「还没有可确认的结果」。
  - 其他错误：状态文字「没合上：<错误信封的 message>」，按钮恢复。
- `merge.approval` 不存在时不画这两个按钮；`merge.blocked_code` 存在时状态文字用第 2 节和 9.6.2 的原因文案。

## 4. 过期提问

- 消息带 `expired_outcome` 时，提问卡末行换成「已过期 · 已提醒负责人」（`reminded`）或「已过期 · 已关闭」（`closed`），不再有输入框。
- 只过了 `deadline`、还没有 `expired_outcome` 时：末行写「已过期」，输入框隐藏。不再用前端时间推断处置结果。
- 待办失效帧带 `reason_code:stopped` 时，对应提问卡末行写「已叫停 · 已关闭」。
- 待办列表默认不请求 `include_expired`。

## 4.1 验收后的补充

- 叫停关闭的提问在消息快照里用 `closed_reason:"stopped"` 表示（G2 补），和 `expired_outcome` 互斥；页面重开后也显示「已叫停 · 已关闭」。
- `merge.state` 的显示（成果弹窗底栏左侧状态文字，注；没有 `merge.approval` 时使用；有 approval 时仍按第 3 节）：

| `merge.state` | 文字 |
|---|---|
| `branch_intended`、`queued` | 排队合并 |
| `reviewing` | 合并前检查中 |
| `apply_intended` | 合并中 |
| `uncertain` | 写回结果未确认，分支已保留 |
| `blocked` | 有 `blocked_code` 时用第 2 节和 9.6.2 的原因文案；没有时写「受阻」 |
| `conflict` | 合并有冲突 |
| `merged` | 已合并到 <target_branch>；没有 `target_branch` 写「已合并」 |
| `rejected` | 已放弃合并 |
| `superseded` | 已被新的结果替代 |
| 其他 | 需要处理，`data-tip` 写原始代码 |

  重开弹窗时也照这张表显示，所以确认合并后再打开看到的是「排队合并」，前端不保存本地状态。
- 手机（≤ 760）成果 sheet：去掉 220 宽的左栏，改成上下排。上面是文件列表（每行 28 高，最多显示 3 行，超出在列表内滚动，下边 1px `--line`），下面是全宽 diff。内容区底色用 `--panel`，sheet 外框仍用玻璃样式。
- 成果卡的文件数：只有数字和 +/− 用等宽 12，「文件」用正文字体 12，中间一个普通空格。
- 手机从待办跳到会话，和点会话列表一样完整推入聊天；推入结束后再滚动到锚点并高亮。

## 4.2 自动合并开关

bot 资料弹窗「权限」页（design.md 第 312、313 行规则不变）：

- 行标签「自动合并」，控件是开关（关闭态 1px `--line-strong` 边框）。开关下面一行注（12/18，`--muted`）：「检查通过后直接合并到主干，不再等你确认」。
- 接口（`docs/api/core-bot-chat.md:76`）：开关值读 `permissions.requested.auto_merge`；`permissions.unsupported` 含 `auto_merge` 时按只读项画文字「开」或「关」，不画开关。
- `requested.auto_merge=true` 而 `effective.auto_merge=false` 时，注改为「已打开，但项目规则现在不允许自动合并」（`--muted`），开关仍显示开。
- 改动只让表单变脏，点页底「保存」才提交。保存前先走近期验证（复用现有敏感操作流程），再 `PATCH`，请求体 `{version, changes:{auto_merge}}`，`version` 取 `permissions.version`。
- `200`：用响应里的 `permissions` 替换本地状态。`409 stale_version`：重拉权限，页底注「权限刚被改过，已刷新，请重新确认」，开关回到服务端的值。其他错误：页底注「没保存上：<错误信封的 message>」。
- `bot.changed` 带 `reason=permissions` 时重拉；表单有未保存改动时不覆盖，页底注「权限在别处改过，保存时会重新确认」。
- 保存成功后不弹提示，页底「保存」回到禁用态。

## 5. 不做

- 工具调用记录：接口在没有可信投影前不给，线程里不画「▸ 读取 3 个文件」行，也不从别处拼。
- 不显示池或机器的原始证据、session ID、ACP 传输 ID。
- 不加新的设置页；额度上限仍在「设置 · 额度」。

## 6. 验收

- 单测：`blocked_work` 分组与文案（含未知码）、`verify_failed`、合并 POST 原样回传（Git 三个 OID 和非 Git 无 `target_oid` 两种）、409 两种分支、`expired_outcome` 两种和 `stopped`。
- 隔离浏览器 e2e（只用本地夹具或本地 Core，不碰真实账号）：待办列表出现「受阻的工作」组并能跳转；成果弹窗「合并」→ 已排队；stale 后重确认。截图放 `work/tmp/bot-chat-p3-web/`，验收后删除。
- `npm run build`、`npm test`、类型检查全过。
