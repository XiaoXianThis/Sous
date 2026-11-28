# 桌面开箱即用验收

启动真实桌面 E2E 专用包，用 Chromium 经测试桥登录随包 Hub。完整流程验证：只配一个模型、绑定临时 Git 项目、负责人委派内置 Codex、在待办中批准合并、主管转交用户原话与负责人回复，以及审批前和合并后重启恢复。无需预先运行 Hub，不会读取日常工作区。

## 前置条件

- Apple Silicon macOS，Node.js 24、Bun 1.3.14、Git 和支持 `-json` 的系统 SQLite。
- 按[桌面打包说明](../../../../apps/desktop/AGENTS.md#本机-e2e-专用包apple-silicon)生成 `build/desktop/e2e/sous.app`。须为带 `sous_e2e` 标签的 `dev` 专用包，包含当前 Core、Web、sandbox runner、guest agent、Microsandbox 运行时和校验过的内置 Codex 助手镜像。不要用正式包替代。
- 在本目录执行 `bun install --frozen-lockfile`，然后用 `bunx playwright-core install chromium` 安装浏览器；也可用 `SOUS_TEST_CHROMIUM` 指定现有 Chromium 可执行文件。

## 运行

- 人工合并由成果预览内的按钮确认。签名包脚本核对 POST 与打开预览时 Hub 返回的完整 `merge.approval` 一致（含 `approval_version`）；旧包不能和此版脚本混用。

- `node oob-loop.mjs --dry`：不配模型、不发消息，只验证登录、绑定项目、负责人会话和「选模型」入口。
- `node oob-loop.mjs --timeline`：不配置或调用模型，通过输入框发送本地测试消息，检查「回到最新」的 8px 间距、居中、底部留白和滚动结果，并验证浅色和深色，并核对同一工作区在桌面退出和重启后消息不丢失。可设 `SOUS_TEST_E2E_BUNDLE` 指向另一个已验签的 E2E 专用包。
- `node task-status-browser.mjs http://127.0.0.1:4177 ../../../tmp/desktop-out-of-box/runs/p3-task-status`：无模型的浏览器状态回归。先在 `apps/web/` 执行 `bun x --no-install vite --host 127.0.0.1 --port 4177`。浏览器使用实际 WebUI、隔离的 HTTP 和 WS 夹具，在同一任务上跑派出、检查、受阻、等所有者、合并及完成，核对五个显示位置，并保存桌面和 390×844 的浅／深色截图。移动端还走查团队抽屉、消息与待办切换，以及从待办取消丢弃确认后没有发出交付写请求。它不启动桌面包、也不替代真实 Hub 的审批回归。
- `node retry-review-browser.mjs http://127.0.0.1:4177 <截图目录>`：同一回环 WebUI，使用隔离 HTTP／WS 夹具验证独立审查失败的原待办和详情、同候选重审、409 重读、202 后等权威投影与新审批 pin；保存双尺寸、双主题截图，不发真实模型请求。
  - 实际 Hub 契约：`GET /api/v1/todos` 返回 `merge_todo.reason=review_failed` 和 `candidate_rev`、`candidate_oid`、`failure_generation`。近期验证的所有者向 `POST /api/v1/auto-tasks/{task_id}/delivery-action` 提交 `action: retry_review` 和三项 pin；`202` 只表示同一候选重新排队，不写 Git，旧 pin 或重复请求返回 `409 stale_version`。通过后须等新审批 pin 并由所有者重新批准才合并。这不是同任务返工生成 `rev+1`。
- `node model-retry-browser.mjs http://127.0.0.1:4177 <截图目录>`：用上面同一回环 WebUI、隔离 HTTP/WS 夹具验证原回执的自动重试中、已耗尽和鉴权拒绝，检查重复点击保护和打开模型设置，并保存 1440×900／390×844 两种主题的截图；不发真实模型请求。
- `node oob-loop.mjs --live`：运行完整流程并统计真实上游 HTTP 请求。**每次 live 都须事先获得授权；失败不得自行重跑。** 默认请求上限 80，包含模型列表和推理请求。
- `node oob-loop.mjs --go-todo`：在独立仓库的 `dev` 分支上跑 Go 待办 CLI（声明 Go 工具链）；两个独立改动并行后合并，目标移动时点「重排」，冲突时点「交给负责人解决」创建关联任务，核验独立审查通过和候选中的精确帮助文案再确认合并；运行中重启后通过确认框丢弃成果并保留分支，核对浅／深色窄屏无横向溢出，最后实际运行 CLI 核验帮助输出与别名，并验证主管原消息先显示「已转给」，实际负责人回复后才显示带摘要和跳转的「已回复」。夹具从未加入 `hello.txt`，因此转话检查要求负责人如实说明合并状态未核实，不能复述指令或声称已合并；核对没有额外主管消息、派发或仓库变动。与 `--live` 一样须事先获批；预检、模型列表和推理共用同一上游 HTTP 请求上限，默认 60 次。另行获批时，严格停止模式可显式设置 `OOB_MODEL_HTTP_LIMIT`，最多 100 次。宿主也须能运行 `go test ./...`，不下载模块。
- `node oob-loop.mjs --go-todo-restart`：获批的后半段定位模式。使用独立 Go 夹具直接准备组合帮助文案，只派一项 Codex 任务，走与完整轮相同的运行中重启、恢复、审查、丢弃和窄屏路径。必须启用严格停止和同包 27 工具全形状预检，每轮最多 30 次；不替代完整轮验收。
- `node oob-loop.mjs --kv-project`：K 道的签名包场景。新建空 `dev` 仓库与隔离 `SOUS_HOME`；宿主只声明固定 Go 工具链，全部 Go 文件由 Guest 创建。以回环脚本模型驱动真实负责人、Guest ACP、独立审查、审批、重启和 P4 协作。默认不上游；Go 固定工具链使用桌面正常下载／校验流程（首次准备可能需网络）；完全不下载时，用 `OOB_KV_GO_CACHE` 指向上一次可信测试生成的工具链缓存目录，镜像仍由 Sous 校验。签名包未接入隔离测试时钟时不做长时间等待：只验实际发生的提问和暂停，两个时间边界记为未跑（不是整轮通过）；续用 Core 假时钟覆盖边界。不改系统时钟或 SQLite。需 macOS Command Line Tools（用 Vision OCR 扫描截图）。失败报告保留阶段及未运行项；只扫证据目录，不可分享 `state`。`OOB_KV_P4_ONLY=1` 仅诊断桌面 P4，`OOB_KV_MOBILE_ONLY=1` 仅走窄屏转交路径，两者均不替代完整轮。`OOB_KV_AUTO_RETRY=1` 仅运行 J 道独立离线场景，默认关闭。只有收到本轮授权才可设 `OOB_KV_LIVE=1` 并使用下方模型变量启动；两类上游请求合计硬上限 60，不能提高。额度触发后停止场景，不把未完成当作通过。
- 完整 KV 使用包含 `28d4f2a` 的签名 Web：核对短拒绝理由只显示一次且不可展开；另派独立缺陷候选验证长理由展开时替换摘要，不重复显示。用真实任务回执验证紧邻分隔行省略、有间隔的分隔行带任务名称、合并或丢弃后不显示旧待审批文案和蓝点。
- 下一签名候选的独立离线定向（每次仅设置一个开关，仍运行 `node oob-loop.mjs --kv-project`）：`OOB_KV_CHILD_ONLY=1` 单项目单子任务，分层记录派发、Guest、原始 MCP 到问答投影；`OOB_KV_STOP_ONLY=1` 用真实协作按钮验证取消与确认，并保持另一会话、普通轮及已派任务；`OOB_KV_QUOTA_ONLY=1` 独立运行，自然等待 `resume_at` 后验证原排队项只处理一次，需预留至少 70 分钟并保持桌面／Hub 运行，不改系统时钟或数据库。默认场景只验证暂停和恢复时间，不串行等待这一小时。需要带 G/W 单协作叫停及 child 路由修复的候选；这些开关不替代完整 KV。
- `OOB_KV_CHILD_TIMEOUT_ONLY=1 node oob-loop.mjs --kv-project`：独立签名桌面验收。保留真实 Child MCP 等待提问，分别自然等待负责人 10 分钟和主管 30 分钟；核对两条自动升级事件、原问题与唯一可回答用户待办 ID，并截图。预留至少 45 分钟，不改系统时钟或数据库，不发送手动升级。
- `node oob-loop.mjs --check-db <state目录>`：在该轮桌面和 Hub 退出后，按 SQLite immutable 只读模式复核合并回执、转交副本和关联回复。不启动应用或浏览器，不调用模型。参数是一次验收保留的 `state` 目录，不是 `SOUS_HOME`。

### Git 旧审批与普通目录：签名包离线串行验收

- 不启动应用、浏览器或 Guest 的场景单测：`node --test git-stale-approval.test.mjs plain-review-refresh.test.mjs`。
- 在本目录设置 `SOUS_TEST_E2E_BUNDLE`（已验签的 `dev` / `sous_e2e` 包）、`SOUS_TEST_CHROMIUM`（Chromium 可执行文件）、`OOB_KV_GO_CACHE`（已完成的可信验收所留下的 Go 镜像缓存目录），执行 `node git-stale-approval.mjs --serial`。签名包须包含 `5aeabda` 普通目录重审和 `99256ab` 预览批准契约。仅验 Git 时可省略 `--serial`；`99256ab` 不能验普通目录。脚本不读取 live 配置。启动前与 Git 派发前须实测至少 4 GiB 可用，否则停止。
- 一次运行从空的隔离 `SOUS_HOME` 开始，在 Git 阶段按正常路径冷准备运行时镜像。Git 阶段用两页证明旧 pin 不会随目标移动而改绑；重排后必须打开新预览并另行确认。成功后先关闭 Chromium 会话，确认桌面和 Hub 均已退出，再用同一包、同一 `SOUS_HOME` 和回环模型端点重启。普通目录夹具在仓库外创建，不做 Git 初始化；保留 Home 中已准备的运行时和工具链缓存，不安排第二次冷导入。实际导入次数应另查该轮受控运行时日志，不从脚本单测或签到推断。
- 普通目录阶段验证旧 pin 返回 `409`、原任务和候选重新独立审查、新确认前不写回、随后恰好一次批准和写回。重审阶段不得再派发任务或增加该任务的执行租约。证据在该轮 `evidence/report.json`；隔离状态和外部普通目录保留供本机复核，不分享原始工作区或数据库。

- `node git-stale-approval.mjs --serial-child`：在上述两段后用同一新建测试 Home 执行独立 Child 项目；须用含任务 Guest MCP 转发修复的当前签名候选。每次交棒先完成桌面与 Hub 退出，再读已关闭 SQLite 复核无活租约、问答、协作或待执行轮次；不能证明时停止，不启动下一段。每段使用独立项目、负责人、主会话和用户消息，不接受外部 Home。Child 为末项并保留真实 waiting ask，不能接 Stop 或小时配额；`OOB_KV_STOP_ONLY=1` 仍独立运行。协议、持久化、API 和可见待办的断言与独立 Child 场景相同。这一模式没有降低 4 GiB 启动门槛。

已获本次 live 授权后，只能用 `set -a` 在同一个 shell 中读取受信任的本机测试密钥文件。不要直接查看、回显或记录文件和变量值，不要启用 `set -x`，也不要把凭据或真实 base URL 写进仓库：

```sh
(
  set +x
  set -a
  . "$HOME/.config/sous-test/codex.env" || exit 1
  set +a
  export OOB_MODEL_BASE_URL="$SOUS_TEST_P3_CODEX_BASE_URL"
  export OOB_MODEL_KEY="$SOUS_TEST_P3_CODEX_API_KEY"
  export OOB_MODEL_ID="$SOUS_TEST_P3_CODEX_MODEL"
  export OOB_MODEL_HTTP_LIMIT=80
  node oob-loop.mjs --live
)
```

每轮的截图和 `report.json` 写在 `work/tmp/desktop-out-of-box/runs/`，路径由脚本位置推导。live 失败时，报告只读查询最后一条已提交消息和关联转交的送达状态、实际认领回合及模型尝试／工具步骤数。`model_http.upstream` 按固定接口汇总本轮 HTTP 状态码、无响应头的终态 (`without_status`)、收到状态后流被中断的次数 (`interrupted_after_status`，与状态码并存、不另计请求) 和传输错误；状态码加无响应头记录必须等于发出的请求数。转发逻辑在 `upstream-meter.mjs`，用 `node --test *.test.mjs` 在本机回环上离线验证每种终态都恰好记一次。失败报告的 `request_evidence` 只留最近 12 次 Responses 的字节数、SHA-256、完整性标记和白名单内的工具名称（其余只计数），不保存正文、请求地址、模型文本或凭据。

`--go-todo` 启动浏览器和桌面前，以同一模型配置发送一次固定、最小的 `/responses` 预检。只有上游实际返回 200 且预算有余才启动。收到 5xx 时至少间隔 5 分钟再预检，整个窗口最多 1 小时，也受剩余请求预算约束；其他状态或传输错误直接停止，不跟随重定向。每次预检独立输出 UTC 时间、状态码或固定传输错误标签，不记录正文、地址或凭据。预检和后续桌面运行共用同一计数器，不另开一轮补预算。

若获批用完整派发形状预检（严格停止模式必须使用），设 `OOB_GO_TODO_PREFLIGHT_BODY` 为本次签名包在受控回环服务上生成的 Go 夹具请求体（位于 `work/tmp/`，不使用真实会话内容）。驱动保留 27 个工具和完整输入，只替换 model 并设置 `max_output_tokens:64`，仅探测一次；非 200 即停止，不启动桌面。此模式通过 `OOB_MODEL_HTTP_LIMIT` 使用当轮扣除诊断请求后的余额；例如已用 24 次时设为 36。

`--go-todo` 等待委派时，仅当原消息出现安全、可重试的「未回复 · 模型调用失败」回执且该回合未执行工具，才截取该回执本身的浅色与深色图片，并点击一次「重试」。驱动核对 202、唯一的持久化重试事件和原消息不变；同一委派再次失败或不可安全重试就停止，不截取整个失败页面，也不重跑 live。连续工具参数错误被拦截时，记录 `dispatch_tool_arguments` 并只截取原回执，不自动点击重试。若本轮明确要求首个 5xx 或首次超预算即停，设 `OOB_GO_TODO_STOP_ON_UPSTREAM_FAILURE=1`：运行中收到任何上游 5xx 时立即停转发、取消在途请求，不点击重试；预算已满时拦截下一次请求并结束本轮。严格模式遇到真实、终止回合且显示在原消息下的非 5xx 模型失败时，仅核对允许的原因代码和「详情」，对回执截图，不点击重试、不保存原始上游响应。没有这样的回执则标为 `offline_only`；已触发 5xx 停止时不进入截图流程。此开关只影响测试驱动，不改变产品重试。

驱动用 SIGTERM 关闭隔离桌面并等待 Hub 退出；每次关闭后只读检查该轮 Hub 私有运行时，没有退出的 Guest machine 会令该轮失败，驱动不会替产品发信号清理。live 会保留 `state` 供凭据扫描和数据库复核，失败时也保留现场。分享结果前检查日志和证据中是否出现密钥或 base URL，只报告命中的文件名，不打印原文。验证结束后清理临时数据，不提交截图、数据库或日志。
