# Bot 驱动验证（ADR 0039）

本入口与 P3 执行助手的 [资格测试](qualification.md) 分开。P3 资格不是主管或负责人的资格。通过本页的离线检查不会登记任何外部组合。

## 离线检查

从 Core app 目录运行：

```sh
go test -race ./internal/botdriver ./internal/provider ./internal/guestwork ./internal/supervisor
```

- Codex ACP pin **2.10.0**；Codex CLI pin **0.171.0**。新安装明确安装两个精确版本；旧镜像的嵌套 launcher 只有版本匹配才可用。Guest 启动时分别检查 `codex --version` 和 ACP `initialize.agentInfo.version`。
- 双向私有 sideband 只接收带请求 ID 的方法；MCP `tools/list` 按本轮角色目录映射，`tools/call` 交回 Hub 侧作用域。不允许未列出的工具；空闲、取消及旧代次不得继续调用。助手的本地尾文没有发言通道。
- Codex 默认会额外打开审批推理，Sous 不依赖它做权限判断。仅私有 Sous MCP 桥直接转发，Hub 仍校验每次工具调用及其副作用。
- Hub 模型代理先在有效轮次的 `@model` 账本预留一次请求，再转发，且与内置驱动写相同的 `usage.recorded`。检查重启后预算累计、第 51 次零转发、按 bot 隔离、失效租约零请求和零用量。
- 当前 Claude 仅检测用户自装入口并以假可执行文件验版本，而不触碰真实安装或凭据。macOS arm64 的 Mach-O 不能在 Linux arm64 Guest 中执行；暂无宿主兜底、下载或分发。

## 实际 Guest 的本地 Responses canary

在 Apple Silicon macOS、CGO 开启，准备 P3 文档列出的三个固定运行时绝对路径（`MSB_PATH`、`MSB_LIBKRUNFW_PATH`、`SOUS_TEST_HELPER_IMAGE`），再运行：

```sh
SOUS_TEST_BOT_CODEX=offline go test -count=1 -p 1 -v ./internal/localrun -run '^TestLiveBotCodexGuest$'
```

该测试为主管和负责人各建一台无挂载、无外网的 Guest。在固定的 ACP/CLI 组合上，由本地脚本模型驱动真实 MCP 工具调用、核对当轮 ID 及回复计数。每一轮 Guest 会被销毁；续接由 Hub checkpoint 表达，不复用 CLI 会话。因此该 canary 没有用旧会话补做工具的路径。测试不挂载真实项目，不读取用户工作区或账号，不消耗上游请求。

桌面通过 `codex` 键注册，私有 `sous-sandbox bot-guest` 负责启动与销毁，每轮只接收 Hub checkpoint、当轮收件箱、环境及工具清单。Sideband 的模型与工具请求分别交给同轮租约的 `ProxyModel` 与 `Execute`；过期与迟到结果通过持久栅栏拒绝。合成测试并不替代完整资格：仍需在桌面隔离环境中验证真实效果及崩溃窗口去重、拒绝不重试、静默及尾文、在途取消和账本、硬隔离及额度。真实模型由协调者计量，两角色合计最多 60 次上游请求。`GET /api/v1/bot-drivers` 只返回经审查后明确登记的精确组合，不列候选。
