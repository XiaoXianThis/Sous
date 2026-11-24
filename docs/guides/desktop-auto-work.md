# Apple Silicon 桌面：负责人派助手干活

Apple Silicon Mac 上的桌面发行包带有助手需要的全部部件：沙盒运行器 `sous-sandbox`、Guest 里的执行代理、固定版本的 Microsandbox 运行时（`msb`、`libkrunfw`）和助手镜像。你不需要手工准备运行时、镜像或 Guest。Windows、Intel Mac、浏览器里的 `sous hub` 和托管工作区没有这条路径，只能聊天。决策见 [0036](../decisions/0036-autopilot-desktop.md)。

## 第一次使用

1. 打开 Sous，在「设置 → 模型」选好模型并通过测试（见[选择模型](models.md)）。负责人和助手默认用同一个模型。
2. 点「添加项目」，在系统选择器里选中项目文件夹，确认后通过系统验证（Touch ID 或密码）。这是项目级授权，之后的任务不再逐个确认；可以在项目对话里点「撤销项目授权」。已登记但未授权的项目，也可以在项目对话里点「开启本机自动工作」。换模型不影响授权。不能选磁盘根目录、用户主目录或 Sous 自己的数据目录。
3. 在主对话或项目对话里说要做什么，比如「把登录页的测试修好」。负责人自己决定派几个任务、派给哪个项目。聊天里出现一张任务卡片，原地更新进度；完成、失败或卡住时，负责人用一两句话汇报，并弹出系统通知。

发行包里的助手镜像在首次启动时后台下载（约 390 MB），下载完成并核对摘要前，任务会显示「安全环境还没准备好」。本地打包的完整包（`-image-mode bundle`）自带镜像。

## 助手在哪里干活

每个任务一台一次性的 Linux 虚拟机，任务结束就销毁：

| 项 | 默认值 |
|---|---|
| 镜像 | Debian bookworm，带 git、Python 3、Node.js 22、gcc/make、ripgrep、jq 和 Codex CLI；按清单摘要固定 |
| 网络 | 公网放行；宿主本机、局域网和云元数据地址封锁 |
| 资源 | 4 vCPU，4 GiB 内存（宿主内存小于 16 GiB 时 2 GiB），20 GiB 任务盘 |
| 时间 | 每个任务最多 60 分钟，单条验收命令最多 10 分钟 |
| 模型 | 每次尝试最多 600 次模型请求（返工时重新计数），每次请求最多等 5 分钟、回答最多 16384 个 token |
| 并发 | `min(4, CPU 核数/2, (内存 GB - 8)/4)`，至少 1 个；排队和运行中的任务合计最多 50 个 |

项目以快照的形式复制进虚拟机，不挂载原目录。导入有这些限制：

- 单个文件最多 8 MiB，总量最多 256 MiB，最多 20000 项，目录深度最多 32 层。不跟随符号链接。
- 跳过版本库和缓存：`.git`、`node_modules`、`vendor`、`dist`、`build`、`target`、`.venv`、`venv`、`__pycache__`、`coverage`、`.next`、`.gradle` 等。助手需要的依赖在虚拟机里重新安装。
- 跳过密钥类文件：`.env` 和 `.env.*`（`.example`、`.sample`、`.template` 除外）、`*.pem`、`*.key`、`*.p12`、`*.pfx`、`*.keystore`、`*.jks`、`.ssh`、`.aws`、`.gnupg`、`.docker`、`.kube`、`.config`、`.npmrc`、`.netrc`、`.pypirc`、`.git-credentials`、`id_rsa` 一类私钥、`credentials.json`、`secrets.json`、`service-account.json`。这是按名字排除，不是密钥扫描；别把密钥写进普通源文件。

**虚拟机能上公网**，所以助手可以把项目副本发到任意地址。模型密钥不进虚拟机：Codex CLI 连的是虚拟机内的 `127.0.0.1:18080`，请求经执行通道交给宿主，由宿主带着你的密钥调用模型服务。

## 助手

默认助手是 Codex CLI，在虚拟机里以非特权用户 `helper` 运行，关闭了它自己的沙盒和审批。另一个可选助手是自研的轻量循环 `lite`，只有一个 `run` 工具，最多 12 轮，必须有验收命令。负责人派活时可以指定。

任务的步骤是：准备安全环境 → 检查项目当前状态（有验收命令时先跑一遍）→ 助手干活 → 验收。验收命令失败时，助手在同一台虚拟机里返工一次，再验收一次。没有验收命令时，由 Codex 自己确定怎么检查并在总结里说明。是否完成由验收命令的退出码和成果的完整性决定，不由模型的文字决定。

## 成果怎么回来

- **git 仓库**：宿主在任务开始时的提交上生成一个新分支 `sous/<标题>-<编号>`。你的工作树、暂存区和当前分支都不会变，也不会运行仓库里的钩子。已有同名分支时不会覆盖。
- **普通文件夹**：不生成分支，成果留在 `SOUS_HOME/auto-results/` 等你决定。

在任务卡片上可以：

- **合并**：git 项目在当前分支上执行 `git merge --no-ff`。工作树有未提交的改动、或当前不在任何分支上时会拒绝，请先提交或暂存。有冲突时自动中止合并，什么都不改，卡片会说明冲突。普通文件夹则把成果写进去，先把要被替换的文件备份到 `SOUS_HOME/backups/<任务>/`。
- **撤销**：只对已应用到普通文件夹的任务有效，从备份恢复原来的文件。git 项目的合并请用 git 自己撤回。
- **丢弃**：删除 `sous/...` 分支，隔离的成果记录保留。
- **取消**：停止排队或运行中的任务。

也可以直接让负责人「合并」或「丢弃」，它用 `task_merge`、`task_discard` 操作。来自外部线索（收件箱）的任务先停在「待确认」，你确认后才开始，属于已通过方案的任务除外。

## 失败和恢复

- 任务状态：`awaiting_confirm`（待确认）、`waiting_deps`（等依赖）、`queued`、`running`、`done`、`failed`、`blocked`（授权或模型配置变了，没有启动）、`interrupted`（应用重启时停在中途）、`cancelled`、`merged`、`discarded`。
- 撤销项目授权、归档项目或取消任务后，进行中的任务会停下，不会交付。
- 应用重启时，运行中的任务标为中断，**不会自动重跑**；需要时让负责人重新派一次。
- 安全环境没准备好或模型不可用时，任务不会退回到宿主上执行。

## 真实环境测试

自动测试用假的运行器。要在真实虚拟机和真实模型上跑一遍，先构建完整包所需的部件（见 `apps/desktop/AGENTS.md`），然后在 `apps/core` 设置环境变量运行：

| 变量 | 值 |
|---|---|
| `SOUS_TEST_LIVE_GUEST` | 含 `msb`、`libkrunfw.dylib`、`image.tar` 的目录 |
| `SOUS_TEST_LIVE_CODEX` | 一个 Chat Completions 地址，例如本机 `llama-server` 的 `http://127.0.0.1:18181/v1` |
| `SOUS_TEST_LIVE_MODEL` | 该服务上的模型 ID |
| `SOUS_TEST_GUEST_AGENT` | `build/core/sous-execution-agent-linux-arm64` |

```sh
go test ./internal/autowork -run TestLiveHelperInRealGuest -v -timeout 30m
go test ./internal/leadagent -run TestLiveLeadDeliversFromOneMessage -v -timeout 30m
```

第一个测试跑一个完整的助手任务：Codex CLI 在虚拟机里经宿主转换调用模型，验收命令同时检查能访问公网、访问不到宿主和局域网、`.env` 和 `.pem` 没有导入，最后核对分支已生成、宿主工作树没变。第二个测试从主对话的一条消息开始，经真实的负责人模型派活、交付和汇报。
