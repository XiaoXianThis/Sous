# Apple Silicon 桌面：负责人派助手干活

Apple Silicon Mac 上的桌面发行包带有助手需要的全部部件：沙盒运行器 `sous-sandbox`、工作机里的执行代理、固定版本的 Microsandbox 运行时（`msb`、`libkrunfw`）和助手镜像。你不需要手工准备运行时、镜像或虚拟机。Windows、Intel Mac、浏览器里的 `sous hub` 和托管工作区没有这条路径，只能聊天。决策见 [0036](../decisions/0036-autopilot-desktop.md) 和 [0037](../decisions/0037-workstation-acp-helpers.md)。

## 第一次使用

1. 打开 Sous，在「设置 → 模型」选好模型并通过测试（见[选择模型](models.md)）。负责人和助手默认用同一个模型。
2. 点「添加项目」，在系统选择器里选中项目文件夹，确认后通过系统验证（Touch ID 或密码）。这是项目级授权，之后的任务不再逐个确认；可以在项目对话里点「撤销项目授权」。不能选磁盘根目录、用户主目录或 Sous 自己的数据目录。空文件夹也可以，助手会从零开始建项目。
3. 在主对话或项目对话里说要做什么，比如「把登录页的测试修好」。负责人自己决定派几个任务、派给哪个项目。聊天里出现一张任务卡片，原地更新进度；完成、失败或卡住时，负责人用一两句话汇报，并弹出系统通知。

默认助手是 Codex。第一次派活时如果它还没装，Sous 会先在工作机里装好（约 1 到 2 分钟），之后一直可用。

## 选助手：设置 → 模型 → 助手

| 助手 | 用 Sous 的模型 | 用它自己的账号 |
|---|---|---|
| Codex | 可以（Responses API） | ChatGPT 登录或 `OPENAI_API_KEY` |
| Claude Code | 可以（Anthropic Messages，由宿主转换） | Claude 登录或 `ANTHROPIC_API_KEY` / 长期令牌 |
| opencode | 可以（Chat Completions） | opencode 登录 |
| Kiro CLI | 不支持 | Kiro 登录或 `KIRO_API_KEY` |
| Cursor CLI | 不支持 | Cursor 登录或 `CURSOR_API_KEY` |
| Qoder CLI | 不支持 | Qoder 登录 |
| CodeBuddy Code | 不支持 | 腾讯账号登录 |
| lite | 内置，只用 Sous 的模型，需要验收命令 | — |

- **安装 / 卸载**：装在工作机里，装一次一直可用。
- **设为默认**：负责人派活时不指定助手就用它。
- **模型来源**：「用 Sous 的模型」时密钥只在你的 Mac 上，助手的请求经工作机里的 `127.0.0.1:18080` 转回宿主；可以给这个助手单独填一个模型名（同一个服务商）。「用它自己的账号」时点「登录账号」打开一个终端，按提示打开链接登录；也可以直接填 Key。
- 登录状态保存在工作机里，所有项目共用；项目里的恶意代码可能读到它。
- 只支持能用 ACP 驱动的助手。

## 助手在哪里干活：工作机

所有项目共用一台常驻的 Linux 虚拟机：

| 项 | 默认值 |
|---|---|
| 镜像 | Debian bookworm，带 git、Python 3、Node.js 22、gcc/make、ripgrep、jq；按清单摘要固定 |
| 网络 | 公网放行；宿主本机、局域网和云元数据地址封锁。「只允许访问包源、代码托管和助手的官方服务」开关可以收紧，下次启动工作机时生效 |
| 资源 | vCPU 为核数的一半（2 到 8），内存为物理内存的 1/4（4 到 12 GiB，按需占用），40 GiB 磁盘 |
| 生命周期 | 有任务时自动启动，空闲 30 分钟自动关机，磁盘保留 |
| 时间 | 每个任务最多 60 分钟，单条验收命令最多 10 分钟 |
| 并发 | 不同项目可以并行，槽位总数为 `min(4, CPU 核数/2, (内存 GB - 8)/4)`，至少 1 个 |

同一项目里，排队的任务按提交顺序一次跑一个。取消任务后，要等它退出才会开始这个项目的下一项；其他项目有空槽就能继续跑。

项目之间的隔离：每个项目一个 Linux 用户，目录权限 0700，看不到别的项目的文件和进程，没有 root 和 sudo。宿主的安全靠虚拟机边界。

项目副本在 `SOUS_HOME/projects/<项目>`，用 APFS 克隆，不额外占空间。每次任务开始时以你的项目为准同步一次；`node_modules`、`build` 这类目录留在副本里，下次不用重装依赖。同步规则：

- 单个文件最多 64 MiB，最多 50000 项，目录深度最多 32 层。不跟随符号链接。
- 不同步版本库和缓存：`.git`、`node_modules`、`vendor`、`dist`、`build`、`target`、`.venv` 等。
- 不同步密钥类文件：`.env` 和 `.env.*`（`.example`、`.sample`、`.template` 除外）、`*.pem`、`*.key`、`*.p12`、`.ssh`、`.aws`、`.npmrc`、`.netrc`、`id_rsa` 一类私钥、`credentials.json` 等。这是按名字排除，不是密钥扫描。

## 成果怎么回来

- **git 仓库**：宿主在任务开始时的提交上生成分支 `sous/<标题>-<编号>`，不碰你的工作树和当前分支，不运行仓库里的钩子。
- **普通文件夹**：成果留在 `SOUS_HOME/auto-results/`，可以一键应用（先备份到 `SOUS_HOME/backups/<任务>/`，可以撤销）。

**自动合并**（默认打开，可在助手设置里关）：任务完成后，Sous 用独立的审查只看目标和改动，高置信度通过就自动合并到当前分支（或应用到文件夹），卡片上写明审查意见。以下情况不自动合并，留在分支上并说明原因：改了脚本、构建、CI、编辑器任务、`.env`/`.envrc`、二进制或 `package.json` 的 scripts；审查不是高置信度通过；工作树有未提交的改动或有冲突。冲突时什么都不改。

卡片上仍然可以手动合并、撤销（普通文件夹）、丢弃和取消。负责人只能丢弃，不能合并。

## 失败和恢复

- 失败原因直接显示在卡片上，例如「Kiro CLI 需要登录」「模型请求被服务商拒绝」。
- 撤销项目授权、归档项目或取消任务后，进行中的任务会停下，不会交付。
- 应用重启时会关掉上次的工作机（结束遗留进程），运行中的任务标为中断，不会自动重跑。

## 真实环境测试

| 变量 | 值 |
|---|---|
| `SOUS_TEST_LIVE_GUEST` | 含 `msb`、`libkrunfw.dylib`、`image.tar` 的目录 |
| `SOUS_TEST_LIVE_CODEX` | Chat Completions 地址，或 `scripted`（用内置的脚本模型，不需要真实模型） |
| `SOUS_TEST_LIVE_MODEL` | 该服务上的模型 ID |
| `SOUS_TEST_GUEST_AGENT` | `build/core/sous-execution-agent-linux-arm64` |

```sh
go test ./internal/autowork -run TestLiveHelperInRealGuest -v -timeout 30m
SOUS_TEST_WORKSTATION=1 MSB_PATH=… MSB_LIBKRUNFW_PATH=… SOUS_TEST_HELPER_IMAGE=… SOUS_TEST_DRIVER=… go test ./internal/localrun -run TestLiveWorkstation -v
```

第一个测试跑完整链路：工作机、Codex 经 ACP、宿主转发、验收、分支交付、审查和自动合并，并检查访问不到宿主和局域网、`.env` 和 `.pem` 没有同步。第二个测试在工作机里同时跑两个项目，检查项目之间互相看不到文件和进程、缓存保留、空项目可用。
