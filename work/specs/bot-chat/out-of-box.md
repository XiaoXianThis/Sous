# 开箱即用：只配模型就跑通 P3 闭环

用户目标：装好桌面端，只配一个模型，默认设置下就能让负责人派子 agent（内置 Codex）改项目、合并回项目，完成闭环。

## 已定的决定

1. **Codex 适配器打进助手镜像。** `@agentclientprotocol/codex-acp@2.10.0`（`guestwork/agents.go` 的 `codexVersion`）在 `apps/core/guest-image/Dockerfile` 里预装到与运行时安装相同的布局（`AgentRoot/codex/...`）。运行时发现预装副本且版本、主二进制大小相符时直接用，不再 npm 安装；其他助手仍走 npm。这样工作机里不需要 DNS，宿主代理的 fake-IP 不再挡路。镜像 pin 由 `build.sh` 重写，core 随之重编。
2. **桌面端默认打开。** 独立本机 Hub 的桌面原生装配下，`SOUS_BOT_CHAT`、`SOUS_BOT_AGENTS` 默认视为开；设为 `0` 才关。托管 Hub、非桌面装配不变。
3. **登记 Codex。** 资格测试用预装镜像跑通后，协调者审过 `registration suggestion`，才把精确组合写进 `verifiedSessionProfiles`。
4. **模型来源。** 子 agent 用 Sous 里配好的模型（`AgentModels`）。如果配的模型不能给 Codex 用（线协议不符等），要在待办里给出一句能照做的原因，不能静默失败。
5. **拒绝要有原因。** Bot 工具被拒绝时，返回给模型的结果带原因码（不含路径、ID、密钥），让 bot 能告诉用户该做什么。
6. **界面不改设计。** 闭环中界面挡路时，截图报给协调者，由协调者给出改法。

## 验收：端到端闭环

**已验收（2026-11-26）：** 第 4 轮 live 的步骤 1–7 全部通过。整轮共 24 次模型 HTTP 请求：23 次 Responses、1 次 models。

在全新的 `SOUS_HOME` 里，用重新打包的 `build/desktop/sous.app`（`dev` 版本，`SOUS_DESKTOP_INSTANCE` 隔离，不碰用户的 `~/.sous` 和 `~/.sous-botchat`）：

1. 只配置模型，其余全用默认值。
2. 打开一个临时 Git 项目。本机原生选择文件夹对话框需人工确认。
3. 在负责人会话里说「在项目根目录创建 hello.txt，内容是 hello」。
4. 负责人委派，内置 Codex 子 agent 在自己的副本里完成，团队格子显示真实状态；原项目在批准前保持不变。
5. 成果进合并队列，待办里出现合并审批；批准后项目里的 `hello.txt` 内容完全一致，Git 历史可查。
6. 主管用 `handoff` 把用户原话转给负责人，负责人收到并回复。
7. 分别在审批前和合并后退出并重开桌面端：前者恢复待审批候选，后者恢复已合并状态。这两次重启不验收 Codex `FreshRecovery`。

证据：每一步的截图、数据库里的关键状态、最终文件内容和 `git log`。真实模型调用最多 4 轮完整闭环，汇报请求数。
