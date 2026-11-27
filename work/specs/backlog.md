# backlog

TODOs and ideas that belong to no spec. When an item takes shape, move it into a new spec and remove it here.

## 项目面板（wokspace 项目的可视化）

M5 之后再做。前提：M5 已经记下项目是不是 wokspace（`projects.layout`）。

- 符合 wokspace 规范的项目，项目页多一个可视化面板：`apps/`、`build/`、`docs/`、`work/` 四个目录对应四个 tab，可以切换。
- `apps` tab 是项目导览：每个 app 一个节点（用途、技术栈、任务表），app 之间的依赖（`build/` 产物、`docs/api/` 契约）画成连线；点进 app 看它的模块结构，也用节点图表示。
- 可以切换到传统的目录树 + 文件查看。
- 待定：文件内容从哪台机器读（Hub 不碰仓库，见 0002，需要走 Node 的只读请求）；模块结构怎么得到（静态分析还是让 agent 生成并缓存）。

## brain 故障转移和密钥轮换：历史记录

`internal/brain` 的 `TestZeroTrustEndToEnd` 在全库 `go test -race ./...` 下偶发失败（`trust: epoch 1 is unknown`，随后 `e2e_test.go:340 timed out waiting for the standby leads`），单独跑稳定通过。HEAD `e3a96f6` 上就能复现，与 bot-chat P3 无关。

- 原因：测试加备用节点时，`tunneltest.World.PutDomain` 生成了新的数据密钥，只发布 epoch 2；测试固定等 1 秒就停主节点。中继上最新快照如果还是 epoch 1，备用节点解不开，按设计拒绝接管。
- 修法：这个用例只测加备用和接管，应把现有 epoch 1 的密钥也封装给备用，并等备用确认能解开最新快照后再停主节点。真正的密钥轮换另写用例：新 epoch 快照发布且可恢复后，才移除旧 epoch。不要只加长 `Sleep`。

备用接管夹具已修正；F 道另加了密钥轮换回归，验证新 epoch 快照可恢复后才移除旧 epoch。

## P4R 全量 race 的三个待查超时

- `internal/brain` 的 `TestZeroTrustEndToEnd` 在等主节点接任时超时（`timed out waiting for the brain machine leads`），基线 `13e885a` 同样复现。这不是上面已登记的 `trust: epoch 1 is unknown` 后备用节点接任超时。停掉并行全量后，基线和 `55e9d94` 各串行跑五次，均通过。
- `cmd/sous` 的 `TestDesktopAgentAskAndStopE2E/stop_with_host_fence` 偶发等待团队状态 HTTP 请求超时；单独用 race 复跑通过，尚未定位原因。
- `cmd/sous` 的整包 race 耗时可能超过 10 分钟；协调者记录在独占、`-p 1` 时也遇到整包超时。超时时正在运行 `TestDesktopBotDelegateRefusalE2E/valid_delegate`，这不等于该子用例自身超时。

## supervisor TestLongThread 在共享树全量 race 下失败过一次

`internal/supervisor` 的 `TestLongThread` 在 P3 开发中的共享树上跑两包全量 race 时失败过一次，第 235 轮没等到回复：用例本身耗时 174.40s，整个包 378.228s。干净 HEAD 跑同一条命令通过，当前树单独跑 12/12 通过。

- 这个用例、legacy worker 和 compaction 路径都没改过。F 的改动只在 Bot 请求和子摘要分支，而这个用例不带 Bot 配置。两次全量跑的负载不一样，autowork 耗时相差将近 3 倍。
- 根因还没定位：失败后 cleanup 会 cancel supervisor，日志里 compaction 的 canceled 记录分不出哪个是先因。
- 处理：P3 提交前在最终树上跑一次全量 race。如果再次失败，就带首个错误和 goroutine dump 单独调查，不能只调大超时。

## StopThenDelegateAgain 偶发 TempDir 清理失败

P4 G 开发期间，在多个工作树并行跑测试、机器负载较高时，`cmd/sous` 的 `TestBotDeepScenarioS12StopThenDelegateAgain` 失败一次：测试结束清理 TempDir 时报告 `unlinkat …/001: directory not empty`。未定位到仍在写入的进程或 goroutine。

单独运行 `go test -race -count=20 -run '^TestBotDeepScenarioS12StopThenDelegateAgain$' ./cmd/sous`，20 次均通过。暂不继续调查，也不增加等待或跳过测试。

## Bot 模型请求带 `send` 工具时稳定返回 502

- P4R-J 将这类 502 按上游暂时故障处理；另查为何同一模型仅在暴露 `send` 工具时稳定失败，分离工具定义、请求翻译和上游兼容性问题。不把发送或派发本身当作可重跑操作。

## bot-chat P3 暂缓项

为了尽快交付 P3，下面这些先不做：

- 封存 launch 前在 Hub 层复查 detached 状态，并测试 detached 启动不产生 copy/start intent。现在启动时已经有 `detached_head` 阻塞待办兜底。
- P4（bot 之间的协作）的开发：调研报告在 [p4-research.md](bot-chat/p4-research.md)，等用户看过 P3 的效果再定。
- P5.1 基准测试：需要用户授权模型、账号和费用上限。

## 桌面开箱即用验收后续

- 已修复的历史记录：审批前重启后，负责人会话首次审查该候选却提示「交付需要重新审查」。应区分首次审查和重新审查；界面文案由协调者决定。
- Codex ACP 2.10.0（`source=sous`）的 `FreshRecovery` 保持 `false`，不登记。真实 Linux arm64 Guest 中移除原 Codex 状态后，`session/load` 返回 `load_uncertain`，不是明确的「会话不存在」，不能据此安全地自动新建会话。验收夹具显式新建的会话已通过离线续接，核对了同一副本且未重复写入；上游请求 **0 次**。等适配器提供可明确判定「会话不存在」的信号后再重新验收；现有不确定响应继续阻断恢复，避免重复副作用。
- Claude Code bot 驱动暂停：已发现的 macOS arm64 安装是 Mach-O，不能在 Linux arm64 Guest 运行。后续只评估两条隔离路径：用户自供可在 Guest 运行的 Linux arm64 ELF，或单独验证隔离的 macOS VM。两条路径均需重新验证 Sous 模型代理、凭据隔离与许可条件；Sous 不下载、不捆绑，不在宿主直接运行。

## 让主管和负责人学会协调子 agent

`work/agent/skills/coordinate-parallel-agents.md` 记录了协调并行子 agent 的做法和踩过的坑：按文件分工；一条指令只发在一个地方；跨道依赖由协调者转达；开发期只跑定向测试；汇报不超过 10 行；自己核对证据；定期自检；剪枝。做 P4（bot 之间的协作）时，把其中适用的部分写进主管和负责人的系统提示或工具规则。比如每个子 agent 只拥有自己的文件，汇报要附 file:line 和命令，主管每隔几轮检查一次卡点。只挑能落成规则或检查项的写，不整篇塞进提示词。

## P4：消息在忙碌 agent 的队列里堆积

协调 P3 时，一个跑长任务的道一轮下来能积 10 条以上的消息。多数是进度通知，或者已经过期的指令，那个道读完一轮后还会照顺序再做一遍。Sous 的主管、负责人和子 agent 也是这种结构，bot 之间能互相发消息以后会更明显。P4 的设计要求：

1. 状态和消息分开：「做完了」「编译已绿」这类进度写进共享状态（团队状态、待办、`bot.team.changed`），不进对方的队列。
2. 新消息替代旧消息：消息可以标明替代哪一条，或者按话题合并，同一件事只留最新的一条。
3. 一轮结束后，先给 agent 一份队列摘要（共几条、哪些已过期、现在要做什么），不按顺序逐条重放。
4. 分紧急程度：叫停、缩小范围这类消息在一轮中途插入（复用 P3 的 steer 和叫停），其他消息才排到轮末。
5. 长操作（测试、构建）放后台跑，agent 本身保持能响应。
6. 依赖用订阅表达：「等 X 做完」订阅 X 的完成事件，由系统唤醒，不靠 X 记得发通知。
7. 兜底：队列设上限，消息设有效期，重复的消息去重。

## 宿主代理的 fake-IP 让工作机装不了助手

用户本机开着 fake-IP 模式的代理（Clash/Mihomo、Surge 一类），宿主解析 `registry.npmjs.org` 拿到的是 `198.18.x.x`。Microsandbox v0.7.16 的 DNS 代理按防重绑定规则过滤掉保留网段，结果 Guest 收到 NXDOMAIN，npm 安装报 `ENOTFOUND`。生产的 `limited` 网络档也会这样（`cmd/sous-sandbox/auto_darwin_arm64.go:182-189`）。

- 短期：在用户的代理里把 `registry.npmjs.org` 排除出 fake-IP，也就是 Clash 的 `fake-ip-filter`，或 Surge 的 `always-real-ip`。
- 产品：安装前先检测宿主解析结果是否落在 `198.18.0.0/15`。如果是，生成受阻待办，用一句话告诉用户哪里要改，不要只报 `ENOTFOUND`。是否给 DNS 代理另配一个经批准的上游 resolver，以后再定。防重绑定、默认拒绝和现有的域名、端口规则都不放宽。
- 安装失败时，ACP 握手探测会丢掉 stderr（`internal/guestwork/agent-install.py:98-101`），一起改掉。

## Guest 工具链按项目按需提供（方案 B，历史设计）

已实现；现行契约见 [P3 私有副本的工具链](../../docs/api/core-desktop-auto-work.md#p3-私有副本的工具链)。

2026-11-26 先按方案 A 在 helper 镜像里预装 Go 1.27.4（固定 SHA-256，镜像约 472 MB），让 `go test ./...` 这类验收命令能在 Guest 里跑。其他语言（Rust、Java、新版 Go 等）仍会以 exit 127 受阻。

- 安全边界已确认：首版只支持 Go、Node、Python，各固定一个 Linux arm64 版本。宿主下载对应归档，用代码内固定的 SHA-256 校验；校验失败删除归档并明确报错，不改用其他来源。
- 宿主不在 APFS 上解压。用固定工具确定地生成 ext4 或 squashfs 镜像 `SOUS_HOME/toolchains/<名字>-<版本>-<归档 SHA 前 12 位>.img`，记录镜像 SHA-256，每次挂载前复验，缓存命中不再下载。Python 使用 CPython Linux aarch64 固定归档。生成不能使用 Guest 网络；若需要安装新的宿主工具或扩大权限，先确认。
- 只有声明工具链的项目使用独立 Guest，持久绑定配置摘要与真实 Guest 身份。恢复找不到原 Guest 时停止，不以新 Guest 替代。仅将所声明的镜像挂在独立的 `/sous/toolchains/<名字>-<版本>`，只读且 `nosuid,nodev`，不与项目副本、HOME 或 `/sous/readonly` 共用目录。
- 项目用 `.sous/toolchains` 或已有的等价项目配置声明名称与版本；没有声明时保留镜像内的 Go，不猜测。只在验收或执行命令的环境里前置工具链路径，不开放 Guest 下载、宿主命令或新增可写挂载。
- 验收：归档校验失败明确拒绝；镜像哈希被改动后拒绝挂载；Guest 无法写入工具链；不挂载未声明工具；缓存命中不再下载。
