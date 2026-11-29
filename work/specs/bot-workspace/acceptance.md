# Bot 工作台 · 独立验收记录

依据：[需求](requirements.md) · [设计](design.md) · [阶段 0 验证卡](tasks.md#阶段-0开工后才派发的验证卡)。**未放行**。下列记录区分「实际观察」、「仅覆盖一部分」、「未验证」；Windows 本机开发环境的证据不代替干净设备安装包，也不代替 macOS。

## 阶段 0：能力矩阵

Windows 环境 x64（10.0.22631），独立 QA 使用已安装 `omp/19.3.0`，运行文件 SHA-256 `b8361858a0232c01dd852e51ed2be313990b6b68cdf8253760cb9a78cd0c4931`。真实模型 `opencode-go/kimi-k2.7-code`，只通过已有本机认证入口使用，不读、导出或同步凭据；每次用不同的 OS 临时目录作为 cwd 和会话根，不恢复现有会话。记录仅包含合成标记、事件名称、状态和临时标识。

| 卡 | Windows（注明证据来源） | macOS |
|---|---|---|
| 0A 启动/权限 | **部分。** 绝对路径在空项目目录启动，独立空 HOME 无凭据：进程退出 1，无 JSON 帧，诊断 `No default model selected`。隔离 HOME 下配置 `openai/gpt-4o-mini` 和合成无效 key：`get_state`、prompt ACK 均成功，终局 `error`，未捕获可细分原因的受控错误码；两件测试源目录都保持空。本机已有认证返回真实模型输出。独立审批 `Approve` 生成标记一次；`Deny`、不答后中止、断 stdin、`--no-ui` 均零次。干净设备首次认证未签收。 | **部分。** 锁定 arm64 OMP 在隔离目录启动，发现本地真实 Ollama，宿主收到 `agent_start`。审批与干净设备首次认证未签收。 |
| 0B 身份/流 | **部分。** 两个子进程的回复均可出现 `msg-2`；窗口内 `message_start`、`first_text_delta`、`message_end` 同 ID，另有 `response` / `prompt_result` 用请求 ID。不能用裸 `messageId` 作跨会话主键。适配组 [adapter_smoke.dart](../../../apps/bot-workspace/tool/probe/adapter_smoke.dart) 报告真实结构化宿主工具调用一次、ACK 与终局同请求，以及精确会话文件重开后 4 条持久消息。未签收消费方重复帧和切换私聊。 | **部分。** 独立宿主作业 #2 确认真模型私聊回复、原输入送达与已稳定 `prompt_result: completed`；未签收跨会话流式标识。 |
| 0C 插话/停止 | **运行时样例通过，产品语义部分。** 见下方六格。独立 B 会话在每个样例完成其自己的合成标记，未收到 A 标记；没有据此验证产品在同一私聊中的事项寻址或自然语言歧义处理。 | 未验证 |
| 0D 两级任务树 | **部分（适配组）。** [probe_advanced.py](../../../apps/bot-workspace/tool/probe/probe_advanced.py) 在合成角色和深度 2 下，根 `task_0_64aabd54` 对应 lead `GreasyFrog`；lead 的嵌套 `subagent_event` 中 `task_0_b7350851` 对应 member `GreasyFrog.DisturbedQuelea` 的 `parentToolCallId`。顺序为 lead 开始 → member 开始 → member 完成 → lead 完成；同一会话三条同角色并行分支可用 id/边区分。第二私聊同名、失败、在途消息和重启恢复未验证。 | 未验证 |
| 0E 断线/重发/交接 | **运行时样例部分。** 已保存单次无害副作用，客户端丢弃回执后杀掉自有进程；原 `prompt_result` 尚未观察。新进程 `open_session` 成功，10 条转录条目包含同一合成输入，本次动作计数前后都是 1，无重放工具帧。仅证明此查询式重开未重放；不证明应用 DB 意图对账、原位手动重发或交接去重。 | 未验证 |
| 0F 生命周期 | **Windows 样例通过。** 在途关窗隐藏、托盘恢复同一进程；已接收的真实模型请求在途时经托盘显式退出，返回 0、原宿主及两派生进程退出，重开不重放；另实测只读事项强停和部分应用中断的重开核对。未据此保证任意上游动作的副作用。 | **文件服务分项通过。** 部分应用后强停、只读重开及显式继续已实测；桌面宿主及 OMP 生命周期未验证。 |

Windows 审批与失回执复现：`python apps/bot-workspace/tool/qa/rpc_safety.py`。审批仅针对合成标记命令，强制询问通过临时配置，不改用户默认。拒绝及禁用 UI 的调用也可能有 `tool_execution_start/end`，判断依据是失败终局和没有副作用，不能用「未出现 tool 帧」代替。0E 故障探针只重开并查询，不主动重发旧动作。

### Windows 0C：六个独立真实对照

复现：`python apps/bot-workspace/tool/qa/rpc_interruptions.py --case <操作>-<generation|tool>`。输入只使用合成文本，长工具是 `sleep 5`。时间为接收端单次进程内相对时间，用于证明顺序，不是产品时延承诺。

| RPC | 正在生成 | 普通工具中 |
|---|---|---|
| `steer` | A `msg-2` 首增量约 3060 ms，`response` 成功约 3063 ms，原助手消息才在 6875 ms 结束；随后 A 消费新用户 `msg-3` 并以 `msg-4` 回显唯一标记，原请求 `completed`。ACK 不能表示已经采用。 | 已核对 `args.command = sleep 5`，`tool_execution_start` 2532 ms，ACK 与匹配工具终局均约 2538 ms，终局 `isError: false`；A 随后消费新标记，原请求 `completed` 且 `sessionSettled: false`。**未确认**底层 sleep 完成还是被提前收束，不用工具成功字段推断 OS 侧行为。 |
| `follow_up` | 原助手 `msg-2` 首增量 → ACK → `msg-3` 用户和 `msg-4` 助手观察到新标记 → 原请求 `completed`。 | 同一 `toolCallId`：2853 ms 开始 → 2854 ms ACK → 8023 ms `isError: false` 工具终局 → A 才消费唯一标记，原请求 `completed`。 |
| `abort_and_prompt` | 原 `msg-2` 先有真实文本增量，随后匹配的 `message_end` 仍包含该增量；原请求 `aborted / sessionSettled:false`；替换请求独立 `completed / true` 且以新助手 `msg-4` 回显标记。 | 同一 `toolCallId`：2523 ms 开始 → 2524 ms 终局 `isError:true` → 2536 ms ACK，原请求 `aborted / false`；替换请求独立 `completed / true`。这是协议终局证据，不是控制任意外部进程的保证。 |

## 双端可达性与应用端到端

- Windows：本机发现 Flutter、Dart 与 VS 2022 MSVC。原生模型可用不代表安装包内首次配置与凭据接入已通过。
- macOS：未发现指定 QA Mac，未连接非指定 SSH 主机。[历史包作业 #1](https://github.com/XiaoXianThis/Sous/actions/runs/46303923117/job/141474877047) 因 `--no-codesign` 失败；[历史 #2](https://github.com/XiaoXianThis/Sous/actions/runs/46304372370/job/141476252603) 因 `Pod install` 找不到 `RunnerTests` 失败。[原生 CI #6](https://github.com/XiaoXianThis/Sous/actions/runs/46305791788) 四项作业通过，[macOS arm64 DMG 安装冒烟](https://github.com/XiaoXianThis/Sous/actions/runs/46305791788/job/141482977858) 不使用真实模型。[独立真实模型作业 #5](https://github.com/XiaoXianThis/Sous/actions/runs/46307003792/job/141486419758) 使用同次运行 DMG、未上传个人凭据：安装、包内 OMP 19.3.0 发现 Ollama 模型 `ollama-qa/bot-workspace-qwen3-4b`、真实模型工具调用预检均通过；Apple Xcode 16.4 已编译并签名测试，但解析 `xctestrun` 失败，未进入 GUI。不把模型预检或测试驱动错误当作原生应用端到端结论。
- 候选 `27c8b3d0fb6d` 的 [macOS arm64 DMG 工件](https://github.com/XiaoXianThis/Sous/actions/runs/46308489119/artifacts/15329500584) 已取得，文件 `BotWorkspace-macOS-arm64.dmg`，SHA-256 `22269cfcb21446f30e65b65658c886b9bcb12fb9bea69728e2f44b294e3e2f26`。[该候选安装冒烟](https://github.com/XiaoXianThis/Sous/actions/runs/46308489119/job/141491463808) 已通过；真实模型原生 GUI 不随安装冒烟签收。
- 后续[独立 macOS 安装态作业 #9](https://github.com/XiaoXianThis/Sous/actions/runs/46310042053/job/141495791413) 的[脱敏工件](https://github.com/XiaoXianThis/Sous/actions/runs/46310042053/artifacts/15329329312) 证实 arm64 DMG 身份核对、生产应用复制、包内 OMP 版本及真实 Ollama 工具/模型发现预检；Apple Xcode UI 测试阶段退出 `65`，未形成可签收的原生桌面端到端证据。
- [独立 macOS Flutter 宿主作业 #1](https://github.com/XiaoXianThis/Sous/actions/runs/46308489323/job/141489229534) 从 `27c8b3d0fb` 在 macOS 15.8.2 arm64 上启动。锁定 OMP 19.3.0（SHA-256 `4272ebfb50198999c5dce3789f431d680d7be53ca782abe3d08da8e186366d83`），Ollama 真实工具预检 `tool_call_confirmed`，OMP 模型发现 `pass`。[脱敏工件](https://github.com/XiaoXianThis/Sous/actions/runs/46308489323/artifacts/15330125112) 的 Flutter 宿主只观察到第一条私聊原生 RPC `agent_start`，未观察到私聊回复或终局，测试退出 `1`。宿主交付和重开未签收；此作业不涉及原生安装态 GUI。
- [独立 macOS Flutter 宿主作业 #2](https://github.com/XiaoXianThis/Sous/actions/runs/46309312174/job/141491838409) 的[脱敏工件](https://github.com/XiaoXianThis/Sous/actions/runs/46309312174/artifacts/15329940817) 记录了真实私聊回复、原输入送达关联和 `prompt_result: completed (settled=true)`；下一次设岗请求到达 `agent_start`，随后测试退出 `1`。仅签收该宿主私聊样例，未签收设岗、交付或安装态。
- [独立 macOS Flutter 宿主作业 #3](https://github.com/XiaoXianThis/Sous/actions/runs/46310718009/job/141496244303) 的[脱敏工件](https://github.com/XiaoXianThis/Sous/actions/runs/46310718009/artifacts/15330581058) 记录一次本地模型 HTTP `200`，OMP 有首个文本增量，但未观察到 `prompt_result`，也未满足完整私聊回复断言。测试达到等待截止、按计划关闭宿主后退出 `1`；未观察到运行时提前断开传输，未到设岗阶段。此结果不撤销 #2 已通过的私聊样例。
- #3 首个文本增量与截止只按顺序写在工件中；GitHub 日志时间戳是测试结束后批量转发时刻，不是实际事件间隔。所用 `Qwen3-4B-Instruct-2507` [模型本身只支持非思考模式](https://huggingface.co/Qwen/Qwen3-4B-Instruct-2507)，因此后续对照仅将 QA Ollama 与 OMP 模型上下文由 12,288 改为 8,192，以单调时钟记录增量和截止，并保留真实工具预检、精确文件和重开断言。不改生产超时。
- [macOS 8,192 上下文真实宿主作业 #4](https://github.com/XiaoXianThis/Sous/actions/runs/46312524311/job/141501947778) 的[脱敏工件](https://github.com/XiaoXianThis/Sous/actions/runs/46312524311/artifacts/15331111413) 确认 Ollama 报告 `num_ctx=8192`，真实工具及 OMP 模型发现预检均通过。首个私聊文本增量在测试开始后 `395.438 s`，随后完整回复、送达关联与已稳定 `prompt_result: completed` 均通过。模型实际调用 `workspace_propose_bot`，宿主受理为待确认，确认后才创建联系人；定向交接在测试总时钟 `540.021 s` 达到截止（距首个私聊增量 `144.583 s`），未取得交接记录。该阶段共记录模型 HTTP `200` 两次、`500` 两次，计数未关联到具体请求，尚不能定因。整体退出 `1`；仅签收该宿主私聊与设岗样例，不签收交接、交付或安装态 GUI。
- [Darwin 文件服务独立验收](https://github.com/XiaoXianThis/Sous/actions/runs/46312524311/job/141501947889) 在 macOS 15.8.2 arm64 通过（[脱敏工件](https://github.com/XiaoXianThis/Sous/actions/runs/46312524311/artifacts/15330936257)，探针退出 `0`）。生产文件服务实际删除 `obsolete.txt`，下一项在途、日志 `completed=1/inFlight=true` 时仅对探针启动的子进程发送 `SIGKILL`，实得退出 `-9`，中断后 128 MiB 临时文件摘要与审查一致。重开只读检查识别已删除项且无冲突，源内容和日志原始字节不变，无自动重放。显式按已核对检查点继续后，准确新增、修改并保留未涉文件，清除临时文件，日志 `completed=3/finished=true`，再次重开仍为已应用。此为真实文件服务证据，不使用模型、不伪造提议，也不是安装态 GUI 或完整宿主 E2E。
- [GUI 执行协议](../../../apps/bot-workspace/test/e2e/manual-gui-protocol.md) 与 [独立合成夹具](../../../apps/bot-workspace/tool/qa/project_fixture.py) 不触及真实项目。另有 [真实模型宿主测试](../../../apps/bot-workspace/tool/qa/live_delivery_test.dart)，其证据不能替代桌面真实点击、系统文件选择器或安装环境。
- Windows 第一次宿主实测：真实流式私聊回复与已投递用户消息同属主管；模型调用设岗工具，确认后才出现项目负责人；主管到负责人交接记录的来源和目标匹配，空源目录在初始化及设岗后保持空。该次引用后的实施确认卡未在 20 秒观察窗出现，没有据此认定是模型选择还是路由。未执行应用动作。这是宿主集成证据，不是 GUI 证据。
- Windows 第二次宿主实测：[同一场景](../../../apps/bot-workspace/tool/qa/live_delivery_test.dart) 观察 `workspace_handoff`、收件者 `workspace_report_handoff`、结果回主管、引用同一事项后 `workspace_request_implementation` 均成功，确认前原目录仍空；调用了业务确认。之后原 20 秒观测窗内没有交付，记录中没有成功的 `write`/`read`/`workspace_stage_delivery`，未带写路径及请求归属，不能据此判断没发 prompt、模型自然终局未执行还是超时。未应用。验证程序现区分只读/写路径，使用应用状态或真实 RPC 终局推进并设单一总截止，不重发旧事项。
- Windows 合成期望 `report.txt` 字节为 `e2e-sample` 加一个 LF，SHA-256 `3a968899703427b110da0537e1d868d3a57b4ab1ce141d30771eb5b4238bc46a`；空夹具确实没有文件，Windows 快照端校验了空/缺文件/正确文件三种判定。该哈希不是模型交付已应用的证据。
- Windows 原生 Release（AOT SHA-256 `7d9c6a6fd4813e5b982d707dd5a8901207410bea397d5df10b09bc39ac017cba`）：实际打开首次模型配置，显式选择本机认证，收到真实回复 `QA_GUI_NATIVECONFIRMED`；初始仅主管，确认模型提出的设岗卡并用系统文件夹选择器绑定合成非 Git 空目录后，才出现项目负责人。主管的交接卡与负责人只读回复出现在发起私聊；正式结果未回传，右栏保持「待核对」。引用该回复仍关联同一事项，收到实施确认卡；点击后卡变为「已确认」，随后显示「OMP 未接收此消息」及断连，独立副本和空源均没有 `report.txt`。未签收应用内两级执行、交付卡或应用；留存的本机合成证据为 `win-first-reply.png`、`win-handoff-inspector.png`、`win-implementation-latest.png`、`win-implementation-progress.png`。
- 实现启动失败已单独定位：运行时组的 OMP 19.3.0 原生对照中，包含 `ls` 的 `--tools` 在 ready 前以 2 退出，诊断是 `Unknown tool in --tools: ls`；移除后进入 ready 且 `get_state` 成功。宿主修正 `ee2e23d9f141b4ecf33c13273a2f5fea6eba88ff` 不能追溯改变旧候选的失败。须以包含修正的新候选和新的隔离事项复验，不重放旧事项。
- Windows 修正后宿主 E2E **通过（1/1，53 秒）**：固定 OMP 19.3.0／`opencode-go/kimi-k2.7-code`，全新临时非 Git 空目录。主管 `workspace_handoff`、收件人 `workspace_report_handoff` 均实际成功，来源私聊有匹配事项和合成结果；该次测试在交接详情明确提示了报告工具。引用补充与实施确认后，可写运行收到 `agent_start`，`write` → `read` → `workspace_stage_delivery` 均观察到成功终局。应用前副本和差异为固定期望字节、源仍空；显式应用后源只有逐字节正确的 `report.txt`；重开宿主仍保留同一交接 ID 和已应用状态。不是安装包／GUI 证据，也不覆盖普通目录冲突或应用中断。
- Windows 自然语言复验（含宿主修正 `f814e95d14`）：用户未指定工具名。收件人实际调用只读项目工具并完成结构化 `workspace_report_handoff`；原私聊出现正确事项的正式结果，交接状态为已完成。随后另一个可写运行实际写和读成功，两次出现 stage 工具终局，但截止前未收到写运行终局／会话收束，没有可检查的交付卡，也没有应用。这次仅通过自然语言交接和引用确认，不以工具 ACK 代替成果。
- Windows 新一轮宿主（自然交接＋收到暂存回执后结束模型轮次）**通过 1/1，62 秒**。观察独立实现运行写、读，宿主真实暂存回执 `pending`，再观察 `prompt_result: completed (settled=true)`；审查前源仍空、差异正确，显式应用及重开再次通过。
- Windows 实际安装候选 `f814e95d14`（setup SHA-256 `2ffea8b779ebcb862cba28e27be9a2c3e7503666ad10c8f1343e96fb1189a2bd`）：新数据目录与隔离安装，显式复用已授权本机 OMP 认证。GUI 实际收到首次回复、系统选择空项目、正式交接回主管、引用确认实施。团队现场显示 `workspace-lead` 下有 `workspace-member`，均完成并显示同一合成发现；主管交接在独立「往来」区。窄窗引用成员发现自动收起检查器，重开恢复所选事项且保留引用；按正式回传标记搜索并点击能回到原话。通过系统选择器附加合成 txt，真实模型正确返回只存在于附件内的标记。差异对话框显示新增 `report.txt`、11 字节与验证证据；确认前源清单为空，点击原私聊「确认应用到项目」后卡为已应用、源只有固定 SHA-256 的 `report.txt`。主要证据：`native-installed-end-with-delivery.png`、`native-installed-task-quote-closes.png`、`native-installed-search-matches.png`、`native-installed-review-before-apply.png`、`native-installed-applied.png`、`native-installed-attachment-reply.png`。
- [归档 Windows 成功截图](../../assets/design/bot-workspace/windows-accepted.png)。同一安装包另通过取消设岗（卡显示「已取消」，未新增联系人）；普通非 Git 目录通过 C2/C3，审查前后确认源不变，点击应用后恰有 `report.txt` 和写入 `status: done\n` 的 `README.md`，`obsolete.txt` 移除。独立冲突场景有三项暂存变更；模型在该场景把副本 README 写成了 `done\n`，不是期望文本，未应用。用户在交付后改源 README，再点击应用，界面提示 README 冲突并保留差异入口，源清单精确等于用户修改后的版本、未新增 report、未删除 obsolete。证据：`native-installed-canceled.png`、`native-installed-normal-review.png`、`native-installed-normal-applied.png`、`native-installed-conflict-preserved.png`。
- 同一安装包在冲突事项运行中关窗，原 PID 保持；托盘还原同一窗口时仍在输出，随后交付卡出现。空闲时托盘退出窗口消失，但 Windows 返回 **`0xc000041d`**，不是干净退出；Application Error 1000 记录 `flutter_windows.dll+0x1e220` 同地址先报 `0xc0000005` 后报 `0xc000041d`。退出前空闲时未见派生进程。新进程重开后联系人、历史及应用／冲突卡仍保留，三个源目录哈希不变；未验证在途显式退出、异常中止后的未决动作对账。
- 同一安装包回复中切换到普通项目私聊，保留未发送草稿；切回仍在主管原私聊流式回复。新回复到达时，在历史位置相隔 2.2 秒的两帧，阅读区每 3 像素采样一致；只在点击「查看新内容」后跳转到 125 行模型回复。证据：`native-installed-switch-draft-during-stream.png`、`native-installed-switch-back-stream.png`、`native-installed-anchor-a.png`、`native-installed-anchor-b.png`、`native-installed-anchor-follow.png`。另用只读合成对话在两派生进程仍存活时仅强制终止本次隔离宿主；两派生进程自行退出，重开保留旧历史和一次新用户输入，没有新派生进程或自动重发。这不证明有副作用的未决事项能对账。
- 另在真实 GUI 确认了新事项 `QA Interrupted Work 121`（只读取独立副本元数据，不写文件）。检测到两派生进程后仅强制终止 QA 宿主；重开显示原实施确认，事项侧栏显示「阻塞：运行结果待核对，未重复投递」，没有新派生进程，源哈希不变。证据：`native-installed-force-work-live.png`、`native-installed-force-work-inspector.png`。此场景不覆盖写入或应用途中断电。
- Windows 安装修复候选 `e0373cff06`（setup SHA-256 `60f00bf22d1938bd8d02fb5b38210a885688303218bfcce81234e1a61bd8e88c`）在全新隔离应用数据中，经 GUI 选择「为此应用配置」并输入遮罩的合成无效密钥。通过包内 OMP 的官方 stdin 导入，在独立 managed home 的 OMP vault 出现唯一 OpenAI `api_key` 记录，数据和 salt 非空；`model.json` 仅含提供方、模型、认证来源。正常退出后扫描隔离数据所有文件（包括 SQLite、OMP vault 与转录），均未找到 UTF-8／UTF-16LE 明文密钥。未读取或复制本机既有凭据。首次请求 OMP 已接收，转录的真实 assistant 以 `error` 终结、诊断含 `403/forbidden`；不能据此认定提供方明确判定无效密钥。**GUI 结果失败项**：内部状态变为待核对，但未显示任何终局错误或 Bot 回复。重开仍在主管私聊，有且仅有一条原消息，没有自动重发或新派生进程；现场托盘退出两次均返回 `0`。此轮仅签专用存储和空闲退出，不签有效付费云认证或在途显式退出。
- Windows 独立真实文件系统中断复验（[宿主交付服务探针](../../../apps/bot-workspace/tool/qa/delivery_interrupt_probe.dart)，不含安装包 GUI）：在普通非 Git 临时目录中通过实际交付服务暂存新增 `added.txt`、修改 `modified.txt`、删除 `obsolete.txt`。已删除 `obsolete.txt`、从实际 journal 读到 `completed=1/inFlight=true/finished=false`、下一步 scratch 已完整时，仅强制终止该探针自己启动的应用子进程；子进程未返回成功。重开检查返回 `interrupted`，只报告 `obsolete.txt` 已应用，源和 journal 保持不变。显式沿该检查点继续应用，剩余两项达到精确预期字节，未碰无关文件、无残留 scratch，重开读取 `completed=3/finished=true`。另一次真实强停落在 scratch 尚未写完时，检查返回冲突，没有报已全部应用。新 GUI 继续应用与检测到并发编辑后的 UI 处理不由该服务探针签收。
- Windows 安装候选 `835aac3a49f0`（setup SHA-256 `94346e77640cefd9c6119f36e67a1c16459c5a934ddb906aa893d82c58d69945`）复验终局提示：全新专用 profile 仍只用合成密钥，真实 OMP 转录有 `assistant/error`、诊断含 `403/forbidden` 而非 `401`。原私聊保留唯一一条送达用户气泡，并明确提示「模型服务未能完成请求。已接收的消息不会自动重发；运行结果仍待核对。」没有误标无效密钥。托盘退出返回 0，重开相同记录且无派生进程。证据：`candidate-835-managed-terminal.png`、`candidate-835-terminal-reopened.png`。独立有效云凭据及明确 `401` 界面未签收。
- 同候选原生应用中断：用[夹具](../../../apps/bot-workspace/tool/qa/native_recovery_fixture.dart)从普通非 Git 临时目录预置一张真实宿主服务暂存的交付卡，未预置 journal 或模型结果。现场点击「确认应用到项目」，观察真实 journal `completed=1/inFlight=true/finished=false`、`obsolete.txt` 已删除、下一步完整 128 MiB scratch 后仅强停所启动的 QA 应用。重开卡显示待核对，源与 journal 内容未变；只读核对明确显示已应用 `obsolete.txt`、剩余 `added.bin` 与 `modified.txt`、无冲突，不写任何文件。返回原私聊显式确认继续后，剩余项逐字节正确，无关文件不变，scratch 消失，journal `completed=3/finished=true`；再重开卡仍已应用。证据：`candidate-835-recovery-reopened.png`、`candidate-835-recovery-read-only-check.png`、`candidate-835-recovery-explicit-continue.png`、`candidate-835-recovery-applied-reopened.png`。本次只签中断恢复，夹具未调用模型。
- 同候选真实模型请求已被 OMP 接收、两派生进程仍存活时，从真实系统托盘选择退出：宿主退出码 `0`，逐一核对原宿主和两子进程 PID 均消失。重开保留一条已送达用户消息和「回复中断；未确认运行结果。」提示，记录未改、无派生进程、无自动重投。证据：`candidate-835-active-before-tray-exit.png`、`candidate-835-active-exit-reopened.png`。该请求不使用工具，不主张已流出文本或能自动恢复副作用。

## 首发场景签收

「本机部分」指有真实 Windows 证据但未达到[干净设备执行协议](../../../apps/bot-workspace/test/e2e/manual-gui-protocol.md)的全部条件。「未验证」不等于失败；打包成功、宿主测试及运行时探针都不能替代安装包 GUI。

| 场景 | Windows | macOS |
|---|---|---|
| S1 首次配置、真模型私聊、设岗/取消 | Windows 实装通过真模型私聊、确认/取消设岗、原生目录选择、txt 读取、全新专用凭据存储及重开、已接收请求的通用 `403` 失败提示；独立有效云凭据、明确 `401`、原生输入法组字、拖放和截图粘贴未签收。 | 未验证 |
| S2 定向交接、结果回原私聊 | 新安装包非 Git 空项目 GUI 通过自然语言交接、正式回传，正确显示从主管到项目负责人。 | 未验证 |
| S3 两级任务树 | 新安装包 GUI 验证两级完成节点及交接不作为祖先；并行同名、失败和中途消息未签收。 | 未验证 |
| S4 事项内引用补充 | 新安装包 GUI 验证引用补充、窄窗任务引用自动收起并可重开，搜索回原话；寻址歧义澄清未签收。 | 未验证 |
| S5 副本成果、源未改写 | 新安装包的空目录及普通非 Git 目录 GUI 均通过 C1/C2。 | 未验证 |
| S6 确认应用 | Windows 安装包空目录与普通目录通过 C3；实装在普通目录部分写入后强停、重开只读核对、显式继续剩余项及再次重开均通过。 | 普通目录真实文件服务分项通过；安装包确认应用、空目录端到端仍未签收。 |
| S7 用户冲突 | 新安装包 GUI 通过 C4：检测 README 冲突，保留可审查成果，源逐项等于用户编辑后清单。 | 未验证 |
| S8 生命周期 | 在途关窗、同一窗口恢复、只读事项强停不重放、已接收真实模型请求的在途托盘退出与零残留进程、部分应用中断后重开核对均已观察。退出修复候选及更新候选的空闲退出为 `0`。 | 未验证 |
