# 本机工作区浏览器验收

先在仓库根目录运行 `wok build core web`。在本目录运行 `bun install`，准备 Chromium 后执行 `bun run test`。可用 `SOUS_TEST_CHROMIUM` 指定 Chromium 可执行文件；默认使用 Playwright 的 Chromium（可在本目录运行 `bunx playwright-core install chromium`）。

套件启动 `build/core/sous` 并由 Hub 提供 `build/web`，不使用真实工作区。`SOUS_CORE_BIN`、`SOUS_WEB_BUILD` 可覆盖构建产物。真实浏览器用虚拟认证器执行 WebAuthn，不访问 Passkey 系统存储；测试退出时停止 Hub、回收临时目录。默认测试不要求云账号、模型服务或沙盒运行时。

默认使用 `--agent none`，验证消息保存但不触发推理。设置 `SOUS_TEST_ACP=1` 则使用 `--agent acp`。测试启动独立的本机 SSE 模型夹具（不是生产推理），但实际连到 ACP 子进程与 MCP stdio 工具桥，验证流式回复、工具作用域、草稿落库和去重、取消、切回无主管后历史仍可读。

可用 `SOUS_TEST_ACP_MODEL_CONFIG` 指向一份测试专用的 ACP 模型 YAML，替换 SSE 模型夹具，验证实际推理、流式响应、草稿和重启保留。应选择本机已启动的模型服务；测试仅发送合成内容。故意越权和取消模拟仍以离线夹具模式为准。

## 助手任务端到端验收（Apple Silicon）
先在仓库根目录 `wok build core web`，再 `wok build desktop` 生成带运行时和 Debian 助手镜像的 `build/desktop/sous.app`。运行 `bun run test:auto-work`，默认读取该包；`SOUS_AUTO_APP` 可显式选其他同类包。测试通过继承管道代替原生项目选择器和桌面登录，使用真实 Chromium 在项目对话里提交一条消息，此后不再点击运行或验证。覆盖：负责人同一轮重复 `task_execute` 去重、真实隔离块设备、助手（Codex CLI）以 uid 1000 运行、宿主文件和模型密钥不可见、宿主和局域网探针未收到外联、基线失败到验证通过、限次自动返工、真实验收失败、成果交付为 `sous/*` 分支（不动工作区和当前分支）、任务卡结果、重启、显式合并、撤权后不能再派活。合成项目是一个 git 仓库，数据库孤立。

正常模式使用本机 SSE 模型夹具：它扮演负责人的模型，也经宿主的 Responses 转换扮演 Codex 的模型（调用 Codex 提供的 shell 工具）。若明确允许已配置的模型接收合成测试内容，可设置 `SOUS_AUTO_LIVE_PROFILE_HOME` 为已有桌面配置目录，再跑同一脚本。只在隔离目录复用模型配置、绑定记录和必要密钥，测试不读取现有对话、不更改原工作区、不回显凭据。Chrome 及包内 Hub/Guest 是真实进程，但此脚本不验证原生选择器和 Touch ID；那两项需通过桌面窗口验收。
## 真 Microsandbox 派发

在 Apple Silicon 上先构建 Core、Web 和 `wok run core build-sandbox`。设置 `MSB_PATH`、`MSB_LIBKRUNFW_PATH`、`SOUS_TEST_MSBOX_IMAGE_ARCHIVE` 分别指向经核验的运行时、固件和 `sous-sandbox download-image` 产生的离线归档。运行 `bun run test:sandbox`。它在真实 Chromium 中排队，在测试进程模拟 Desktop 接管私有管道，再实际运行及取消离线 Guest。它不是对原生窗口的验收。

## 打包 Desktop + Chromium 半自动验收

1. 运行 `wok run desktop build-sandbox`。只对本机隔离测试使用该开发包。启动包内 Desktop 进程前设置 `SOUS_HOME` 为新空测试目录，并用 `SOUS_SANDBOX_MSB`、`SOUS_SANDBOX_FIRMWARE`、`SOUS_SANDBOX_IMAGE_ARCHIVE` 设置已核验的同一组夹具。不连接生产工作区。
2. 这个兼容性用例刻意保留独立的 Chromium 控制端：在启动 Desktop 前先用包内 `sous hub --home <同一测试目录> --web-dir <包内 WebUI>` 初始化一次，把终端的一次性同源注册链接仅存进权限为 `0600` 的临时文件，然后退出 CLI Hub。正常启动 Desktop（不加 `--debug-login`），由它启动同一隔离工作区。准备只含 `note.txt`（内容为 `untouched original` 加换行）的合成项目。内置登录另用真实桌面窗口验收。
3. 任务详情里的「本机安全环境」面板只在没有装配助手任务（`--desktop-auto-work`）的包里出现；Hub 监听随机回环端口，注册链接以实际端口为准。用 `SOUS_TEST_DESKTOP_SETUP_FILE` 和 `SOUS_TEST_DESKTOP_PROJECT` 指向这两个测试夹具，运行 `bun run test:desktop-sandbox`。跟随输出操作原生选择、运行确认、内容审阅及写回，再发起第二轮并在浏览器撤回。测试会等待取消请求真正落库后再检查租约心跳，避免 UI 点击异步提交造成假失败。浏览器使用临时虚拟 Passkey；驱动不会启动 Hub、沙盒运行器或调用任何私有管道，不替代人工确认。结束后退出该测试 Desktop、关闭设置链接并清理合成项目和凭据。

## 浏览器内切换负责人连接（通用 → 高级）
运行 `bun run test:binding`，需要同一组 Core/Web 和 Chromium 构建。测试在隔离数据库中写入旧版留下的兼容主管绑定，不启动旧主管。重启后验证提供「不使用主管」「Sous 负责人」和「Sous ACP 主管」，显示停用提示且不会自动连接模型；ACP 探测失败保留原绑定。随后用两个回环 SSE 模型夹具验证繁忙时不能切换、取消、编辑配置不重定向当前会话、重启时已保存的 ACP 绑定迁移为负责人且配置变了不连接、显式重连，以及切回无主管后项目、任务、记忆和历史仍保留。可额外设置 `SOUS_TEST_BIND_LIVE_PROFILE` 指向测试专用本机模型 YAML，增加真实模型的探测、回复增量和持久化验证。
## 负责人模型首次配置（欢迎页）
运行 `bun run test:model`，使用同一组 Core/Web 和 Chromium 构建。以 `--app-managed --desktop-agent-switch --agent acp` 启动隔离 Hub，通过 Chromium 虚拟 Passkey 走 Windows 风格的浏览器登录（不启动原生窗口）。检查全新工作区显示欢迎页、默认绑定负责人但没有模型时不启动，「稍后再选」后消息离线保存且重启后仍在。在欢迎页选「自定义」填写地址和密钥，自动读取模型列表，用「开始」完成工具调用测试并保存；再在「设置 → 模型」验证故障候选不会更改原配置，重启后仍能使用已保存的模型和密钥。浏览器不直连模型；接口响应、界面和 `supervisor.yaml` 均不回显测试密钥。不使用真实模型、凭据或工作区。
## P4 bot 协作 Web 验收

用同一组 Core/Web 构建和 Chromium，运行 `bun run test:bot-collaboration`。独立 `SOUS_HOME`、回环 Hub 和虚拟 Passkey 仍走真实路径；P4 及相关 bot 投影走 HTTP/WS 夹具，不调用模型。四种主题/尺寸组合都验证负责人入口、只读协作与旧会议、主管摘要展开、提问上浮至用户、队列更新以及无横向溢出。截图默认写入 `work/logs/p4-web/`，可用 `SOUS_P4_SHOTS` 指定目录。

## 独立云工作区 HTTPS 验收

准备同一套 Core/Web 构建、Chromium 和 `openssl`，运行 `bun run test:hosted`。生成隔离证书和临时数据库，以实际 `sous hosted-hub` 独立监听；Chromium 仅信任测试证书的公钥。使用手机尺寸和触控、真实 HTTPS/WSS 与虚拟 Passkey，验证两项并发首次注册只允许一个、工作台保存、重启恢复、掉线提示和登出撤销。套件不需要云帐号或真实公网；不作为云工作机或真实手机公网 SLA 的验收。

设置 `SOUS_TEST_HOSTED_ACP=1` 会改为带同机第一方 ACP 主管的云装配：模型由回环 SSE 夹具模拟，ACP 子进程、MCP stdio、浏览器、TLS 和持久化路径是真实路径。设置 `SOUS_TEST_HOSTED_LATENCY=1`（无主管）可记录追加延迟 0/80/180 ms 的热连接、每组 30 个样本；脚本用浏览器提交到 202 为确认时间，并单列 `Server-Timing: hub_persist`。这是客户端模拟，不是对公网拓扑、模型首字或跨区流式性能的 SLA。

设置 `SOUS_TEST_CLOUD_WORKER=1` 则额外测试托管执行：在 Apple Silicon 使用默认 Core worker；在 Linux amd64/arm64 KVM 验收宿主上，用 `SOUS_CLOUD_WORKER_BIN` 指向 `build/core/linux-worker/sous`，Hub 仍用独立的普通构建。两者都需要与执行宿主架构一致且已核验的 `MSB_PATH`、`MSB_LIBKRUNFW_PATH`、`SOUS_TEST_MSBOX_IMAGE_ARCHIVE`。Linux 运行方法见[集成测试](../../integration/README.md)。驱动从手机布局实际上传材料并授权，确认镜像预检失败不消耗授权，再启动独立 worker 和真实 Guest，模拟已持久化但回执丢失、强杀 worker 和只重放回执；Hub 重启后再次选择前一结果启动，并验证浏览器停止长任务。无公共云帐户、无实体手机、无需对任何真实工作区授权。

设置 `SOUS_TEST_MANAGED_WORKER=1` 代替静态 worker 模式，使用同样的真实 Guest 夹具运行 `bun run test:hosted`。测试建立独立 HTTPS Hub，执行真实 `sous cloud-controller` 及托管代次 worker；厂商接口用 `capacity-driver-fixture.ts` 的临时文件模拟，不联系云 API。覆盖：普通工作台操作不启动、手机授权预留一次、开启后未确认的自动对账、浏览器显示启动或回收、worker 回执幂等、达到空闲阈值后旧代次不能领取、回收未确认时不启动第二台、厂商回收响应丢失后对账、下一代真实 Guest 恢复前一结果。结果只证明容量协议与 Guest 流程，不证明厂商资源或计费归零。

设置 `SOUS_TEST_EXTERNAL_MCP=1` 后运行 `bun run test:hosted`：在同一合成托管工作区注册一个固定 HTTPS 回调，使用手机视口、虚拟 Passkey 和真实 HTTPS 完成授权。回调在 Playwright 中隔离拦截；独立的非浏览器 HTTP 客户端换码、发现工具、创建草稿；回到工作台核对同一草稿并从「外部连接」撤销。默认模式验证 `/mcp` 不暴露。可与 `SOUS_TEST_MANAGED_WORKER=1` 合跑，覆盖不同机器身份不依赖同一令牌。官方 MCP Go SDK 客户端另由 `apps/core/internal/externalmcp` 用 TLS 验证；不访问真实外部厂商账号。
