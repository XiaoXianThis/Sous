# P3 适配器真实 Guest 验收

从 Core app 目录运行。要求 Apple Silicon macOS、开启 CGO 的 Go 工具链、可启动真实 Microsandbox VM，以及以下三个**绝对路径**：

| 变量 | 内容 |
|---|---|
| `MSB_PATH` | Sous 固定版本的 `msb` 可执行文件 |
| `MSB_LIBKRUNFW_PATH` | 对应的固定版本 `libkrunfw.dylib` |
| `SOUS_TEST_HELPER_IMAGE` | Sous 的 Linux arm64 helper/workstation `image.tar`，含该环境所需的用户、Node/npm 和系统工具；不是任意 Linux 镜像 |
| `SOUS_TEST_P3_PROFILES` | 逗号分隔的 `adapter/source`，例如 `synthetic/sous`；未选择的行会说明原因并跳过 |

使用项目现有 Apple Silicon 运行时构建产物，或按[桌面运行环境指南](../../../../docs/guides/desktop-auto-work.md)准备固定版本。测试自动交叉编译 Linux arm64 **测试专用**驱动，创建一次性的工作机和每 agent 私有副本。验收真实适配器时，Guest 优先复用镜像中版本和二进制大小记录匹配的预装 Codex；需要按固定 npm pin 安装时，才需要允许访问受限网络中的包仓库。不要求也不要挂载真实项目、常用工作机或宿主凭据目录。不要发布或部署测试驱动；正常生产驱动仍只允许已登记档位。

## 无账号、无付费调用

设置上面的三个路径后，运行：

```sh
SOUS_TEST_P3_PROFILES=synthetic/sous go test -count=1 -v ./cmd/sous-execution-agent -run '^TestLiveP3GuestQualification$'
```

该用例在真实 Guest 中启动合成 ACP 子进程。它通过实际 MCP stdio、私有 IPC 和父端帧处理 `report`、`ask`、`inbox`，并在 Guest 模型 relay 走一条宿主内存脚本响应，不找真实模型。合成链路结束后，测试换回普通发布构建，在同一个真实 Runner 上确认普通产物对合成和未验收 Codex 两条 `start` 都回复 `unsupported_profile`。合成用例通过不会建议登记任何适配器。

使用同一组三个路径，还可以对预装的 Codex ACP 2.10.0 / CLI 0.171.0 验收真实编辑能力，无需凭据或真实模型：

```sh
SOUS_TEST_P3_CODEX_WRITE_OFFLINE=1 go test -count=1 -v ./cmd/sous-execution-agent -run '^TestLiveP3CodexPrivateCopyWrite$'
```

正常发布版 Guest 驱动通过生产 Responses 转换链路连接宿主的本地脚本模型；脚本让 Codex 自带的 `exec_command` 写入，并检查命令回执。Guest 排空后，宿主独立采样，核对 Git 私有副本唯一改动为 `hello.txt`、内容字节一致，且原项目未改变。用例传入现场的 `gpt-6.2-sol` 标识，验证它只用于 Hub 上游路由：Codex 本地用 `sous` 选择直连工具，避免套用需要额外 Code Mode Host 的内置目录档位。审批和 VM 边界不变。Responses 自定义补丁的声明、回放和响应另由 `TestResponsesNativeCustomToolRoundTrip` 离线覆盖。

无需 VM 的 `TestProductionGuestArtifactExcludesQualification` 也会随普通 Go 测试运行，交叉构建两种 Linux arm64 ELF，确认只有测试产物包含 qualification 入口和合成 ACP。

额外的 UID 隔离用例使用**正常生产驱动**：先用 Core 的 `build-guest-agent` 任务构建，再将 `SOUS_TEST_DRIVER` 设为得到的 Linux arm64 驱动绝对路径；使用同一组三个运行时路径，运行：

```sh
SOUS_TEST_WORKSTATION=1 go test -count=1 -v ./internal/localrun -run '^TestLivePrivateAgentIsolation$'
```

## Codex 2.10.0 / `sous` 新会话续接

用上面的三个运行时路径运行：

```sh
SOUS_TEST_P3_CODEX_FRESH=offline go test -count=1 -v ./cmd/sous-execution-agent -run '^TestLiveP3CodexFreshRecovery$'
```

用生产 Guest 驱动和预装 Codex CLI 0.171.0；先让合成 Responses 模型在私有副本里追加一次 `hello`，确认排空后把该测试 UID 的 Codex 状态移开。用原 ID 执行 `session/load`，真实适配器返回 `load_uncertain`，未调用模型。之后仅在测试里显式新建会话，送同一任务的续接简报；新会话只读取副本。宿主独立核对会话 ID 不同、清单哈希和文件字节未变、原项目未改。离线共 4 个本地 Responses 请求，上游 0。

同任务与委派/副本不变、持久恢复键及单次自动续接由 `TestDesktopAgentAskAndStopE2E/recover_once`、`TestSealRecoveryPromptSQLite` 和 `TestRecoverAgentSecondCrashDoesNotRefreshAttempt` 覆盖。**不登记 `FreshRecovery`**：真实缺失会话目前被归为不确定，不是 `load_unsupported`；生产必须停住，不能因为新会话传输测试通过而回退。

如需验收真实模型能自行遵守简报，在明确授权并提供下表 Codex 环境后，把 `SOUS_TEST_P3_CODEX_FRESH` 改为 `upstream`。只有新会话的验证轮用真实模型；原写入仍是脚本。宿主最多发起 **10 个 HTTP 请求**（含重试），不跟随重定向；模型列表本地回答，测试结尾报告请求数、响应中返回的 input/output/cached token。未配置凭据时不借用其他工作区的账号。

## 真实适配器：须先获用户授权

优先选择 `codex/sous,claude/sous`，分别对应 Codex ACP **2.10.0** 和 Claude ACP **0.110.1**。`opencode/sous` 也是独立用例。所有适配器的 pin 和来源由 `guestwork.Agents` 展开；没有 pin 的旧适配器不参与。

只有用户授权上游调用及相应使用费用后，才从宿主进程临时设置 `SOUS_TEST_P3_ALLOW_UPSTREAM=1`。为每个选中的适配器配置下表中的一组变量；不要把密钥放进命令行、仓库、Guest 或验收日志。

| 行 | 宿主环境变量 | 上游接口 |
|---|---|---|
| `codex/sous` | `SOUS_TEST_P3_CODEX_BASE_URL`, `SOUS_TEST_P3_CODEX_API_KEY`, `SOUS_TEST_P3_CODEX_MODEL` | OpenAI Responses 兼容；Bearer key |
| `claude/sous` | `SOUS_TEST_P3_CLAUDE_BASE_URL`, `SOUS_TEST_P3_CLAUDE_API_KEY`, `SOUS_TEST_P3_CLAUDE_MODEL` | Anthropic Messages 兼容；API key |
| `opencode/sous` | `SOUS_TEST_P3_OPENCODE_BASE_URL`, `SOUS_TEST_P3_OPENCODE_API_KEY`, `SOUS_TEST_P3_OPENCODE_MODEL` | OpenAI Chat Completions 兼容；Bearer key |

URL 用明确授权的 HTTPS API base（可带末尾 `/v1`）；只允许 loopback IP 使用 HTTP。宿主验收 relay 不跟随重定向、不使用代理环境。`sous` 来源不需要在 Guest 内登录 Codex 或 Claude。授权并准备这些变量后，运行：

```sh
SOUS_TEST_P3_PROFILES=codex/sous,claude/sous go test -count=1 -v ./cmd/sous-execution-agent -run '^TestLiveP3GuestQualification$'
```

**授权的调用范围。** 每行测五个 ACP prompt：首次依次调用三个 MCP 工具、回忆上下文、进入阻塞 ask 并取消、取消后回忆、重启后 load 或 fresh 恢复。按首次工具序列需四次推理、其余每轮一次估算，顺利时约 **8 次生成/行**；适配器若合并工具调用会更少，若做探测、计数、内部重试会更多。代码硬限制每行最多 **40 个转发 HTTP 请求**，含生成、模型列表、token 计数和重试；两行一次最多 80 个。这不是费用上限：实际费用由获准模型的计费 token、费率和缓存决定，应给测试 key 配置供应商侧预算。安装会访问 npm 仓库，不计模型费用。fixture 是合成任务和结果，不发送真实项目数据。

**预计耗时（排期用，真实模型未计时）。** 三个 `sous` 行都走同一套步骤：每行先预留约 3–8 分钟，一次性 VM 启动和 npm 冷安装通常最不稳定，可能触及 12 分钟的整行执行期限。各子项估计如下，不能把各自的超时相加当作整行预算。

| 子项 | 预计耗时 | 测试限制或说明 |
|---|---|---|
| VM 启动、安装、ACP initialize / new | 1–4 分钟 | 受镜像和 npm 下载速度影响；ACP setup 最多 90 秒 |
| 首轮 MCP `report/ask/inbox` 与回执 | 30–120 秒 | 单 prompt 最多 3 分钟；回执额外等至多 3 秒 |
| 第二轮回忆 | 5–30 秒 | 单 prompt 最多 3 分钟 |
| 阻塞 `ask`、cancel/drain、排空后的回忆 | 15–75 秒 | ACP cancel drain 最多 10 秒，从收到控制后算 |
| 停止、重开、load 或 fresh、最后一轮 | 15–75 秒 | 停止等待最多 30 秒；最后一轮最多 3 分钟 |
| `account` 任一已 pin 行 | 启动前即报 `blocked` | 当前 0 次真实调用，不启动 VM |

另预留清理和一次交叉构建的时间。此前在 Apple Silicon 上，无模型的合成 Guest 用例实测约 13 秒，独立 UID 隔离约 14 秒；这两个数字不包含真实适配器安装或模型耗时。

`account` 行默认不选择，显式选择则以非零退出报告 `blocked`，不作为跳过：生产私有 Runner 目前只开放 `sous`，没有 per-agent UID 的账号登录或凭据配置。不要借用旧的共享 HOME、宿主账号或变通注入 token。后续要验收该来源，须先接通私有 Runner 并获得用户授权：Codex 对应 `codex login --device-auth`，Claude Code 对应交互式 `claude setup-token`，登录或供应只发生在该 agent 的有效私有环境。当前没有变量可以打开 `account` 网络调用。

## 如何读结果

每个选中的真实行检查：真实 relay 模型请求、三个 MCP 调用、连续两轮共享上下文、活跃 `ask` 期间发出的 cancel 与匹配终止、drain 后新一轮、直接子进程退出与 B 的 UID drain。随后重新打开同一受控副本：load 须恢复同一个 ACP session 且实际记得旧上下文；只有明确的 `load_unsupported` 才会验证新 session + 宿主提供的恢复提示。后者验证 D 的新会话链路，不替代 F 的持久化恢复验收。结果证据是单独的可选门：只有三个 MCP 结果都同时有 shim nonce 确认和匹配 ACP marker 时，才可建议打开 `piggyback`；缺少它不否定已通过的基础「排队 / 打断」验收。

基础行为通过后，harness 打印 `registration suggestion (manual review only)`。缺少任何一个结果证据，或该版本按下表只允许基础档时，建议里的 `MCPReceipt` 为 `false`，并另行标出 `piggyback remains closed`。建议不修改注册表。设计负责人或其指定审查人核对该次运行的适配器版本、实际底层 CLI 版本、来源和隔离验收证据，批准后由 D 把该精确组合登记进 [`verifiedSessionProfiles`](../../internal/guestwork/capabilities.go)，G 核对对外模式列表。不得用合成 fixture、单个源码字段、近似版本或另一来源的结果登记。

## Codex 主机故障与 Guest 验收的区别

macOS 本机 Seatbelt 预探测的 `spawn -88` 是 Darwin `EBADMACHO`：该次 npm 解包留下的 arm64 CLI 只有 2,042,512 字节，是完整且通过缓存完整性校验的 298,198,944 字节归档成员的逐字节前缀。`__TEXT` 与签名声明超出文件末尾，且平台包清单缺失。不是 CPU 架构不匹配，也无 quarantine；签名读不到是文件截断的结果。若要重试主机探测，在新的隔离目录完整解包同版本，不动全局安装或 pin。

P3 工作机执行 Linux arm64 ELF，不使用这份 Darwin 解包产物，也不会报 Darwin 的 `EBADMACHO`。这不排除 Linux 的平台包安装或加载失败：真实资格验收前核对 Guest 内实际解析的底层 CLI 版本、ELF 架构及完整性，之后才验证 ACP initialize 和完整结果。合成 ACP 在真实 Guest 通过不等于 Codex 已通过。

### 截断安装的非破坏性修复步骤（本次未执行）

解包和安装归 Core `guestwork` / `localrun` 的 B 工作范围：`internal/guestwork/agents.go` 的 `npmInstall` 负责 npm 的暂存安装脚本，`internal/localrun/workstation_darwin_arm64.go` 的 `Session.Install` 负责工作机安装状态和调用；D 本次不修改它们。用户本机那份截断文件和 npm cache 不要删除、覆盖或修复。

如用户决定重跑本机探测：

1. 分别准备新的空下载目录、解包暂存目录和隔离安装目录。若用 npm 重新安装，显式给 `--cache` 和 `--prefix` 指定新的空目录；不要让 `npx` 重用默认缓存，不运行缓存清理，也不覆盖旧缓存或全局安装。验证脚本留在下载与解包目录之外，通过参数传入路径。
2. 从可信 npm 发布元数据取得同一 pin 的 SRI，先验归档：`@agentclientprotocol/codex-acp@2.10.0` 和它解析到的 `@openai/codex@0.171.0-darwin-arm64`。对照已校验的平台归档，核对 CLI 的成员大小和 SHA-256（成员哈希从归档字节流计算，tar 头不另存成员哈希），确认平台包清单完整，且 CLI 是完整的 arm64 Mach-O。缺项或不符就停止，不试跑。
3. 若手工解包，先写暂存文件，验证后只向新的隔离安装发布；若用 npm 安装，则在新前缀下验证其实际产物。使用新前缀里的确切 launcher 重跑探测，确认它解析到新前缀的 CLI，不退回旧缓存或全局安装。保留原截断文件供用户决定。

工作机安装防护另由 B 在 P3.7 实现：在 staging 内先做 ACP 握手探测并记录二进制大小，通过后才发布；启动时核对记录大小，不符就报「需重装」。这与上述本机 npx 隔离重试是两件事。

## 源码审查：哪些档位可登记

当前 v1 只认 ACP `tool_call_update` 的 `status:"completed"` 上登记路径里的 `cc.wxian.sous/receipt`，并要求它与 shim 写出确认匹配；完成状态、正文、`structuredContent` 可见或模型复述不能替代证据。路径是适配器与精确版本的固定选择，不会在另一条路径上回退。

| 精确 pin | 完成事件的源码依据 | 对当前 v1 的结论 |
|---|---|---|
| Codex ACP 2.10.0 | [`McpToolReporter`](https://github.com/agentclientprotocol/codex-acp/blob/v2.10.0/src/tool-calls/reporters/McpToolReporter.ts#L26-L48) 将 `{result,error}` 交给 [`AcpToolCallRenderer`](https://github.com/agentclientprotocol/codex-acp/blob/v2.10.0/src/tool-calls/AcpToolCallRenderer.ts#L19-L52) 作为 `rawOutput`；[Codex CLI 0.171.0 app-server](https://github.com/openai/codex/blob/rust-v0.171.0/codex-rs/app-server-protocol/src/protocol/v2/mcp.rs#L249-L289) 在 `result` 下保留 `_meta`。 | 登记路径为 `rawOutput.result._meta`。仅该精确 ACP pin 可按此路径解析；捎带仍须真实 Guest 资格证据和人工登记。 |
| Claude ACP 0.110.1 | [`sdk-to-acp`](https://github.com/agentclientprotocol/claude-agent-acp/blob/v0.110.1/src/sdk-to-acp.ts#L626-L635) 传 Claude Code 的工具内容块给 [完成渲染器](https://github.com/agentclientprotocol/claude-agent-acp/blob/v0.110.1/src/tool-calls/renderer.ts#L505-L535)；标准 ACP 客户端的 `rawOutput` 来自 `result.content`，而非原 MCP envelope。更新外层 `_meta` 是适配器生成的。 | 保持顶层 `rawOutput._meta` 路径；当前只允许基础「排队 / 打断」登记。 |
| OpenCode 1.19.6 | [完成事件投影](https://github.com/anomalyco/opencode/blob/v1.19.6/packages/opencode/src/acp/tool.ts#L190-L198) 匹配 [`completedToolRawOutput`](https://github.com/anomalyco/opencode/blob/v1.19.6/packages/opencode/src/acp/tool.ts#L230-L235)，只生成 `{output, metadata?, attachments?}`。 | 保持顶层 `rawOutput._meta` 路径；当前只允许基础「排队 / 打断」登记。 |
| Qoder CLI 1.1.96 | 未找到该精确 pin 的 ACP 完成事件投影源码或相关协议保证。 | 保持默认顶层路径；未知，需资格测试确认；当前 `account` 阻断。 |
| CodeBuddy Code 2.185.0 | 未找到该精确 pin 的 ACP 完成事件投影源码或相关协议保证。 | 保持默认顶层路径；未知，需资格测试确认；当前 `account` 阻断。 |
| Kiro CLI、Cursor CLI（未 pin） | 无固定版本可据此给出结论；不在资格矩阵。 | 未知；先 pin 再资格测试，不登记。 |

## 生产登记状态

2026-11-26，Codex ACP **2.10.0 / `sous`** 在 Linux arm64 Guest 通过真实资格测试，使用预装的 `codex-cli 0.171.0`（ELF64 little-endian AArch64）及镜像 `sha256:e087699924ffcd897298842d7be672e4c3ce76a93488bdce6d06f80549c13256`。确认三项 MCP 回执和原会话 load；未实测 fresh recovery。经审查后已登记，开放「排队 / 捎带 / 打断」。其他版本、来源和适配器仍未登记。

同日镜像加装 Go 1.27.4，变为 `sha256:3a45cd13016deba083208f93c981d101ac1e57ad409b3d407ff8c19244183b32`，未改 Codex 及其依赖。该登记未在新镜像上重跑资格测试；下次换镜像时一并重跑。

上表的源码判断不能单独代替 Guest 实测。基础门要求 MCP、多轮、取消、接受响应和 load 或 fresh recovery；捎带还须单独验证 MCP 回执，不能由源码字段或推断开启。
