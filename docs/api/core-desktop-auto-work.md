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
| `GET /api/v1/helpers?refresh=1` | `{agents: [助手], default, network: open\|limited, auto_merge, known, problem?}`。助手是 `{id, name, installed, busy?: install\|uninstall, error?, log?, sources, source, model?, has_key, key_env?, can_login}`；`known` 为 false 或带 `refresh=1` 时先问工作机，问不到时 `problem` 是原因 |
| `PUT /api/v1/helpers` | `{default?, network?, auto_merge?}`；`default` 是 `guestwork.Agents` 里的 id 或 `lite` |
| `PUT /api/v1/helpers/{id}` | `{source: sous\|account, model?}`；助手不支持的来源回 400。`model` 只在 `sous` 来源时替换转发的模型 id（同一服务商） |
| `PUT /api/v1/helpers/{id}/key` | `{key}`，空字符串清除。存在 `SOUS_HOME/agent-keys.json`（0600），任何回答里只有 `has_key` |
| `POST /api/v1/helpers/{id}/install`、`/uninstall` | 后台执行，回 202 和当前视图；同一助手同时只有一个，重复回 409 `busy` |
| `POST /api/v1/helpers/{id}/login` | `{session}`：在工作机里带终端运行助手的登录命令 |
| `GET /api/v1/helpers/login/{sid}?after=<n>` | `{data（base64）, offset, done, error?}`：从字节偏移 `n` 起的终端输出，最多保留 512 KiB |
| `POST /api/v1/helpers/login/{sid}/input`、`DELETE /api/v1/helpers/login/{sid}` | `{data（base64，最多 8 KiB）}` 写入终端；`DELETE` 结束登录 |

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

Hub 运行 `sous-sandbox auto-agent --source <目录> --source-identity <身份> --output <结果目录> --project <项目键> --runtime-home <目录> --msb <路径> --firmware <路径> --image-archive <路径> --sous-home <SOUS_HOME> --network open|limited`，经 stdin/stdout 交换 JSON 行（`internal/guestwork`，每行最多 8 MiB，UTF-8）。`ws status|install <id>|uninstall <id>|login <id>|stop` 用同样的工作机参数，供设置页使用；`ws stop` 在没有任务时关机（Hub 启动时调用，结束上次遗留的进程）。

1. Hub 先写 `Start`：`{goal, verify, helper, source?, model?, project?, key?}`。`helper` 是 `guestwork.Agents` 里的助手或 `lite`（`lite` 必须有 `verify`）；`source` 是 `sous`（经宿主转发用户配置的模型）或 `account`（助手自己的账号），`key` 只在 `account` 时出现。助手没装时 Hub 先执行 `ws install`。
2. sous-sandbox 写 `Frame`：`{kind, phase?, request?, result?}`：
   - `phase`：`prepare`、`baseline`、`execute`、`verify`、`retry` 之一。
   - `retry`：第一次验收失败，助手返工一次。
   - `http`（只有 `sous` 来源的助手）：`request = {kind: "http", path, body}`，`path` 只能是 `/v1/responses`、`/v1/chat/completions`、`/v1/messages`、`/v1/messages/count_tokens` 或 `/v1/models`，每次尝试最多 600 次。Hub 用 `provider.ServeHTTPBody` 以用户配置的服务商回答（每次最多等 5 分钟、最多 16384 个输出 token），写回 `Reply {http: {status, type, body}}`。
   - `model`（只有 `lite`）：`request = {kind: "model", messages}`，最多 12 轮，历史由 `guestwork.ValidateHistory` 校验。Hub 写回 `Reply {message}`。
   - `result`：`{summary, directory, baseline_exit, verify_exit, changes}`，之后进程退出。
3. 运行器在 stderr 写失败原因（中文），Hub 把它显示在任务卡片上。帧的种类和顺序不符合约定时，Hub 停止任务并标为失败。

## 工作机（决策 0037）

- 一台常驻的 Microsandbox 虚拟机 `sous-run-workstation`，运行时目录是 `SOUS_HOME/vm`（路径超过 48 字节时为 `/private/tmp/sous-vm-<uid>-<hash>`）。空闲 30 分钟自动关机，磁盘保留；任务到来时自动启动。镜像摘要、网络档位或项目目录变了，在没有任务占用时重建（已装的助手需要重装）。资源：vCPU `min(8, 核数/2)`、内存 `clamp(物理内存/4, 4, 12) GiB`、根盘 40 GiB。
- 网络：`open` 为 `NetworkPolicy.FromProfiles(public)`；`limited` 只放行 DNS 和常用包源、代码托管、助手官方服务的域名。宿主本机、局域网和元数据地址始终封锁。
- 每个项目一个 Linux 用户 `p<项目键>`，目录 `/sous/projects/<项目键>`（0700），`/sous/projects` 为 0711，`/proc` 为 `hidepid`，没有 sudo。助手装在 `/opt/sous/agents/<id>`（root 所有，项目只读）；账号登录状态在 `/var/lib/sous/accounts/<id>`（`sousagent` 组，2770），所有项目共用。
- 调度：同一项目的 `queued` 任务按提交顺序（`created_at,id`）一次运行一个。即使状态已是 `cancelled`，执行进程退出前仍占用项目和槽位；同项目的待运行任务不占槽位。不同项目可以并行，总数受槽位限制。
- 项目副本：`SOUS_HOME/projects/<项目键>` 可写地挂载为 `/sous/projects`（virtiofs，`nosuid`、`nodev`）；宿主私有的基线在 `SOUS_HOME/project-base/<项目键>`。任务开始同步前，工作机先清理该项目用户的遗留进程；宿主再按导入规则把原项目同步进副本和基线（APFS 克隆，非 APFS 时复制；排除的目录如 `node_modules` 留在副本里作为缓存），结束时清理任务进程并 `sync`，再对比副本与基线写成结果目录。宿主不跟随副本里的链接，跳过 Guest 建的链接和特殊文件，从不在副本上运行 git。

### P3 私有副本的工具链

项目可在 `.sous/toolchains` 中每行声明 `名称 版本`，支持空行和以 `#` 开头的注释。目前固定 Linux arm64 的 Go 1.27.4、Node 22.12.0、CPython 3.12.16；不支持猜测或回退到其他版本。该文件必须是普通文件，不引入 `.sous` 下的其他文件；执行期间的副本改动不能更换本次工具链。没有声明的项目沿用原工作机和镜像内的 Go。

宿主校验固定的上游归档 SHA-256，然后在无外部网络、无宿主挂载、无项目和账号数据的独立构建 Guest 内生成固定 ext4 镜像。宿主将镜像和摘要缓存为 `SOUS_HOME/toolchains/<名称>-<版本>-<归档 SHA 前 12 位>.img` 及其校验记录；缓存命中不下载，挂载前重验镜像 SHA-256。校验失败不换源、不挂载。

声明工具链的 P3 副本使用独立 Guest，只持有所需镜像及原本允许访问的那一份项目副本。工具链挂在 `/sous/toolchains/<名称>-<版本>`，`ro,nosuid,nodev`，不共享账号目录、不放宽出站网络。只在验收命令及 Sous 来源的助手执行环境中前置相应 `bin` 路径。恢复凭宿主记录核对原 Guest 身份、启动标识和配置摘要；找不到原实例或无法证明一致时阻塞，不启动替代实例。

## 工作机里的 sous-execution-agent

sous-sandbox 以项目用户运行 `/opt/sous/driver/sous-execution-agent`，第一行写 `Reply {goal, helper, agent: {source, model?, cwd, home, env?}}`。之后 Guest 写 `Request`，宿主写 `Reply`：

- 助手：Guest 启动 `guestwork.Agents` 里登记的 ACP 命令，`session/new` 的 cwd 是项目目录，切到最宽松的会话模式，权限请求一律允许（工作机是边界），发一轮提示，最后一段 `agent_message_chunk` 作为总结。`sous` 来源时 Guest 在 `127.0.0.1:18080` 提供转发端点并写好助手的配置（Codex 的 `config.toml`、Claude Code 的 `ANTHROPIC_BASE_URL`、opencode 的 `OPENCODE_CONFIG`），请求里没有模型地址或密钥；`account` 来源时只传助手的 Key 变量。
- `lite`：`Request {kind: "model", messages}`，宿主回 `Reply {message}`。
- 结束：`Request {kind: "done", summary}`；失败：`Request {kind: "fail", summary}`，例如「Kiro CLI 需要登录」。

P3 私有任务 Guest 的 Responses 转发保留普通工具声明，只展开精确匹配 `mcp__sous` 的函数成员。上游看到平铺别名（例如 `mcp__sous__ask`）；Hub 按本次声明还原 Guest 收到的命名空间，续轮历史再转成相同别名，工具回执的 `call_id` 不变。若 Guest 原本声明的是平铺函数，回包仍保持平铺。别名冲突在调用上游前拒绝，其他嵌套命名空间不转发。这里只转换协议；Guest MCP 目录、租约与调用授权不变，独立 Codex bot 和通用 Responses 路由不启用此模式。P3 的 Sous 来源 Codex 任务在本次 Guest 的私有 Codex 配置中登记必需的 `sous` stdio 服务，直接把该服务的调用交给私有 shim，不再为它向模型发起额外的 Codex 审批轮。Hub 仍逐次检查当前任务、轮次和调用授权；其他 MCP 服务与权限策略不变。

## 自动合并

任务 `done` 且建成了分支（或普通文件夹有改动）、设置里 `auto_merge` 打开（默认）时，Hub 先检查硬规则：改动涉及脚本目录（`scripts/`、`bin/`、`.github/`、`.husky/`、`.vscode/` 等）、构建和部署文件（`Makefile`、`Dockerfile*`、`pyproject.toml`、`.gitlab-ci.yml` 等）、`.env*` / `.envrc`、脚本扩展名、带 `#!` 的文件、二进制，或 `package.json` 的 `scripts` 变了，就不合并。否则用助手的模型做一次独立审查：只给目标、助手总结（标为数据）、验收退出码和 diff，回答 `{merge, confidence, reason}`，只有 `merge: true` 且 `confidence: high` 才合并（`git merge --no-ff`，或备份后写入普通文件夹），状态变为 `merged`。不合并时原因写进任务的说明，分支保留。负责人没有合并工具。
