# core-desktop-auto-work：桌面助手任务

本机 Hub（`internal/autowork`）为 Apple Silicon 托管桌面提供的助手任务。只在 `sous hub --app-managed --desktop-native-auth --desktop-agent-switch --desktop-auto-work` 且运行在 darwin/arm64 时装配；`GET /api/v1/capabilities` 的 `local_auto_work: true` 表示已装配。浏览器独立 Hub、托管 Hub 和 Windows 没有这些接口。决策见 [0036](../decisions/0036-autopilot-desktop.md)。

所有 HTTP 接口走工作台的会话认证（`protect`），返回 JSON，带 `Cache-Control: no-store`。错误统一为 `{"error": {"code", "message"}}`，`message` 是给用户看的中文。

## 任务对象

```json
{
  "id": "01J…（26 位）", "project_id": "…", "thread_id": "…", "topic_id": "…", "plan_id": "…",
  "kind": "dev | review | research | repro | proto",
  "title": "…", "state": "…", "phase": "…", "summary": "…",
  "branch": "sous/fix-login-3f2a9c", "changes": 3, "verify_exit": 0,
  "helper": "codex | lite", "depends_on": ["…"],
  "created_at": 0, "updated_at": 0
}
```

- `state`：`awaiting_confirm`、`waiting_deps`、`queued`、`running`、`done`、`failed`、`blocked`、`interrupted`、`cancelled`、`merged`、`discarded`。前四个是未结束状态。
- `phase`（只在 `running` 时）：`prepare`、`baseline`、`execute`、`verify`、`retry`。
- `branch` 只在 git 项目交付后出现，满足 `^sous/[a-z0-9][a-z0-9-]{0,40}$`。`summary`、`branch` 和文件内容来自助手，是不可信数据。

## Web → Hub

| 方法和路径 | 说明 |
|---|---|
| `GET /api/v1/auto-tasks?project=<id>&active=1` | `{tasks: [任务]}`，最新的在前，最多 100 个。`project` 为空时列出全部；`active=1` 只列未结束的。`project` 超过 64 字节回 400 `invalid` |
| `GET /api/v1/auto-tasks/{id}` | 一个任务；不存在回 404 `not_found` |
| `POST /api/v1/auto-tasks/{id}/confirm` | 确认 `awaiting_confirm` 的任务（来自外部线索），之后进入排队或等依赖 |
| `POST /api/v1/auto-tasks/{id}/cancel` | 取消未结束的任务 |
| `POST /api/v1/auto-tasks/{id}/merge` | 只对 `done`：git 项目在工作树干净且 HEAD 在分支上时 `git merge --no-ff` 该分支；非 git 项目先备份到 `SOUS_HOME/backups/<id>/` 再写入。成功后为 `merged` |
| `POST /api/v1/auto-tasks/{id}/undo` | 只对已应用到非 git 文件夹的 `merged` 任务：从备份恢复 |
| `POST /api/v1/auto-tasks/{id}/discard` | 对 `done` 或 `failed`：删除 `sous/*` 分支，状态改为 `discarded`，隔离成果保留 |
| `GET /api/v1/projects/{id}/auto-work` | `{enabled, ready, problem?}`：`enabled` 表示项目已授权（与模型无关），`ready` 表示找到了运行时和助手镜像，`problem` 是未就绪的原因 |
| `GET /api/v1/tasks/{id}/auto-work` | `{work: null \| {state, reason, summary?, baseline_exit?, verify_exit?, changes?}}`；`changes` 只有相对路径和操作类型 |
| `GET /api/v1/tasks/{id}/auto-work/files/{index}` | `{path, before, after}`，每侧 `{text?, binary?, truncated?}`，文本最多 64 KiB |
| `GET /api/v1/tasks/{id}/auto-work/log` | `{text}`，最多 128 KiB |

动作接口成功时回 `{task: 任务}`。动作在当前状态下不允许时回 409 `state`；合并有冲突时回 409 `conflict`，Hub 已执行 `git merge --abort`，项目没有变化。

没有从浏览器授权目录、执行宿主命令或推送远程仓库的接口。任务由负责人的 `task_execute` 工具创建；`(thread, 来源消息 seq, 序号)` 相同的请求返回已有任务。

## 负责人和对话

- 任务进入 `done`、`failed`、`blocked`、`interrupted` 或 `cancelled` 时，Hub 在同一事务里写一条 `message.assistant`（`kind: report`、`task_id`）到发起的对话和话题，并追加 `trigger.fired`（`Kind: "task"`，`Key: "auto:<id>:<state>"`），唤醒负责人。负责人 20 秒内收到的多个结果合成一轮处理。
- 负责人的 `message.assistant` 另有 `kind`：`notice`（触发系统通知）、`ask`（提问卡片，payload 带 `options`）、`silent`（静默处理）。用户点提问卡片的选项，等同于发送一条内容为该选项的消息，`context.reply_to` 指向提问消息。

## Desktop → Hub（继承管道）

- 服务就绪行带 `auto_work: 1`。
- 外壳只接受工作台主文档的项目 ID。`auto-project` 读项目名称；用户在原生选择器选目录、确认并通过系统验证后，外壳提交 `auto-bind`（`project`、`directory`），Hub 记录目录身份、授权版本和当前事件游标。`auto-revoke` 删除授权；`auto-directory` 返回授权目录；`auto-result` 返回 `SOUS_HOME/auto-results/` 下的成果目录。这些动作不向 HTTP 开放。
- 授权不能是磁盘根、账户主目录、系统目录或 Sous 的私有数据目录。

## Hub ↔ sous-sandbox（每个任务一个进程）

Hub 运行 `sous-sandbox auto-agent --source <目录> --source-identity <身份> --output <结果文件> --runtime-home <目录> --msb <路径> --firmware <路径> --image-archive <路径>`，经 stdin/stdout 交换 JSON 行（`internal/guestwork`，每行最多 8 MiB，UTF-8）。

1. Hub 先写 `Start`：`{goal, verify, helper}`。`helper` 为 `codex`（默认）或 `lite`；`lite` 必须有 `verify`。
2. sous-sandbox 写 `Frame`：`{kind, phase?, request?, result?}`：
   - `phase`：`phase` 为 `prepare`、`baseline`、`execute`、`verify`、`retry` 之一。
   - `retry`：第一次验收失败，助手返工一次。
   - `http`（只有 `codex`）：`request = {kind: "http", path, body}`，`path` 只能是 `/v1/responses`、`/v1/chat/completions` 或 `/v1/models`，每次尝试最多 600 次（`retry` 后重新计数）。Hub 用 `provider.ServeHTTPBody` 以用户配置的服务商和模型回答（每次最多等 5 分钟、最多 16384 个输出 token），写回 `Reply {http: {status, type, body}}`。上游错误以 OpenAI 风格的错误体返回。
   - `model`（只有 `lite`）：`request = {kind: "model", messages}`，最多 12 轮，历史由 `guestwork.ValidateHistory` 校验（无 system、图片或伪造的工具调用，只有 `run` 工具）。Hub 写回 `Reply {message}`。
   - `result`：`{summary, directory, baseline_exit, verify_exit, changes}`，之后进程退出。
3. 帧的种类和顺序不符合约定时，Hub 停止任务并标为失败。终态由运行器退出码、验收退出码、成果完整性和 Guest 回收决定，不由模型文字决定。

## sous-sandbox ↔ Guest（虚拟机内的 sous-execution-agent）

sous-sandbox 在虚拟机里启动 `sous-execution-agent`，第一行写 `Reply {goal, helper}`。之后 Guest 写 `Request`，宿主写 `Reply`，帧格式同上：

- `codex`：Guest 在 `127.0.0.1:18080` 提供 HTTP 端点，Codex CLI 的配置为 `wire_api = "responses"`、`approval_policy = "never"`、`sandbox_mode = "danger-full-access"`。每个 HTTP 请求变成一条 `Request {kind: "http", path, body}`，宿主回 `Reply {http}`，Guest 把它原样作为 HTTP 回答。请求里没有模型地址或密钥；`SOUS_RELAY_TOKEN` 是固定的占位值。
- `lite`：`Request {kind: "model", messages}`，宿主回 `Reply {message}`。
- 结束：`Request {kind: "done", summary}`。

虚拟机网络为 Microsandbox `NetworkPolicy.FromProfiles(public)`：公网放行，宿主、私网和元数据地址封锁。资源 4 vCPU、4 GiB 内存（宿主内存小于 16 GiB 时 2 GiB）、20 GiB 任务盘，任务最长 60 分钟，单条验收命令 10 分钟。
