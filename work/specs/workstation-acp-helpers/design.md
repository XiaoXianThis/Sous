# 设计

## 进程与数据流

```
Hub (autowork) ──每个任务一个──> sous-sandbox auto-agent ──连接──> 工作机（常驻、detached）
      ▲  帧：phase / http / model / result                     └─ 以项目用户运行 sous-execution-agent
      │                                                            └─ ACP ─> agent（codex-acp、claude-agent-acp …）
      └─ 设置页 ─> sous-sandbox ws status|install|uninstall|login|stop
```

- `sous-sandbox auto-agent` 仍是每个任务一个进程，Hub 侧的帧协议不变（加字段）。它不再创建虚拟机，而是连上工作机（`GetSandbox` + `ConnectOrStart`）。
- 运行时目录：`SOUS_HOME/vm`（不超过 48 字节时），否则 `/private/tmp/sous-vm-<uid>-<hash>`。旧的 `/private/tmp/sous-auto-*` 不再使用。
- 锁：运行时目录的 `flock`。创建、启动、导入镜像、修复用独占锁；拿到工作机后降为共享锁，持有到任务结束。`--recover`（Hub 启动时）只在拿到独占锁时重启工作机，清掉崩溃任务留下的进程。

## 工作机

- 名字 `sous-run-workstation`，镜像为固定摘要的助手镜像，标签记录镜像摘要和网络档位；不一致时重建（磁盘上的 agent 需要重新安装）。
- 资源：CPU `min(8, 核数/2)`，至少 2；内存 `clamp(物理内存/4, 4 GiB, 12 GiB)`；根盘 40 GiB；空闲 30 分钟自动关机。
- 挂载：宿主 `SOUS_HOME/projects` → `/sous/projects`（virtiofs，可写，`nosuid`、`nodev`，宿主文件显示为 root 所有，guest 的属主和权限存在 xattr 覆盖层里，宿主文件保持 0600/0700）。
- 每次连接后以 root 跑幂等的初始化：`/proc` 重新挂载为 `hidepid=invisible`；`/sous/projects` 设为 `0711`；建 `sousagent` 组和 `/opt/sous/agents`（root 755）、`/var/lib/sous/accounts/<agent>`（root:sousagent 2770）。

## 项目副本（宿主）

- `SOUS_HOME/projects/<key>/`：挂进工作机的常驻副本；`<key>` 是项目 id 的小写。
- `SOUS_HOME/project-base/<key>/` + `<key>.json`：宿主独有的基线（同步进去的文件的克隆）和清单（路径 → sha256、大小）。
- 同步：按现有的导入规则（`excluded`、`safeName`、大小与条目上限）遍历原项目；内容和清单一致的跳过，否则用 `fclonefileat` 克隆进基线和副本（非 APFS 时复制）；清单里有、原项目没有的路径从两边删除。所有写入经 `openat` 逐级打开、不跟随链接；路径上遇到链接或非目录就删掉它再建。
- 同步完成后 root 在工作机里把这些路径 `chown` 给项目用户（路径列表经 stdin，NUL 分隔）。
- 收集：任务结束后遍历副本（同样的规则，跳过链接；带 `user.msb.override_stat` 且类型不是普通文件或目录的跳过），与清单比较得到改动，基线内容从 `project-base` 读，写成现有格式的成果目录（`writeReportUnder`）。Hub 的交付和审阅不变。

## agent

`guestwork.Agents` 是宿主和 Guest 共用的登记表：

| id | 安装（root） | ACP 命令 | Sous 的模型 | 账号 |
|---|---|---|---|---|
| codex | 镜像自带 codex + `@agentclientprotocol/codex-acp` | `codex-acp` | Responses，`CODEX_HOME/config.toml` 指向本机转发 | ChatGPT 登录 / `OPENAI_API_KEY` |
| claude | `@anthropic-ai/claude-code` + `@agentclientprotocol/claude-agent-acp` | `claude-agent-acp` | Anthropic Messages，`ANTHROPIC_BASE_URL` | Claude 登录 / `ANTHROPIC_API_KEY` |
| opencode | `opencode-ai` | `opencode acp` | Chat Completions，`OPENCODE_CONFIG` | opencode 登录 |
| kiro | 官方 zip | `kiro-cli acp` | 不支持 | Kiro 登录 / `KIRO_API_KEY` |
| cursor | 官方安装脚本 | `agent acp` | 不支持 | Cursor 登录 / `CURSOR_API_KEY` |
| qoder | `@qoder-ai/qodercli` | `qodercli --acp` | 待实测 | Qoder 登录 |
| codebuddy | `@tencent-ai/codebuddy-code` | `codebuddy --acp` | 待实测 | 腾讯账号登录 |

- npm 包写死版本；装到 `/opt/sous/agents/<id>`（`npm --prefix`），可执行文件链接到 `/opt/sous/agents/bin`。
- Guest 驱动（`sous-execution-agent`，模式 `acp`）：起本机转发（`127.0.0.1:18080`，`/v1/responses`、`/v1/chat/completions`、`/v1/messages`、`/v1/models`），按模式准备环境，启动 ACP，`session/new`（cwd 是项目副本），能切模式时切到最宽松的模式，权限请求一律选允许（虚拟机是边界），发一轮提示，收集 `agent_message_chunk` 作为总结。未登录时以「需要登录」结束。
- 「用 Sous 的模型」：`HOME` 是项目用户自己的目录，配置写在那里。「用 agent 账号」：`HOME=/var/lib/sous/accounts/<id>`（组内共享），填过的 API Key 作为环境变量传入。
- 登录：`sous-sandbox ws login <id>` 在工作机里以登录用户（`sousagent` 组）运行 agent 的登录命令，带 TTY，输出经管道给 Hub，Hub 把输入写回。网页轮询输出、识别链接。

## Hub

- 设置存在 settings 表 `helpers.config`：默认助手、每个 agent 的模型来源和模型、联网限制。API Key 存在 `SOUS_HOME/agent-keys.json`（0600），接口只返回是否已填。
- 接口（只在 `--desktop-auto-work` 装配）：
  - `GET /api/v1/helpers`：登记表 + 安装状态 + 配置。
  - `POST /api/v1/helpers/{id}/install`、`/uninstall`：后台执行，状态在 `GET` 里。
  - `PUT /api/v1/helpers/{id}`：`{source: "sous"|"account", model?}`；`PUT /api/v1/helpers`：`{default, network}`。
  - `PUT /api/v1/helpers/{id}/key`：`{key}`，空字符串清除。
  - `POST /api/v1/helpers/{id}/login` → `{session}`；`GET /api/v1/helpers/login/{session}?after=<n>` → `{output, offset, done}`；`POST /api/v1/helpers/login/{session}/input`；`DELETE` 结束。
- `task_execute` 的 `helper` 是已安装的 agent 或 `lite`，不填用默认助手。
- 自动合并：任务 `done` 且建成分支（或非 git 有改动）后，`review` 用助手的模型、独立上下文判断；硬规则（`riskyPath`）不过或结论不是高置信度通过时不合并，汇报里写原因。设置项默认开启。负责人的 `task_merge` 去掉。

## 网页

设置新增「助手」页：agent 列表（安装 / 卸载、版本、模型来源、登录或填 Key、设为默认），`lite` 在最后；底部是联网限制开关和一行风险小字。
