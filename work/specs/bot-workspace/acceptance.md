# Bot 工作台 · 独立验收记录

依据：[需求](requirements.md) · [设计](design.md) · [阶段 0 验证卡](tasks.md#阶段-0开工后才派发的验证卡)。**未放行**。下列记录区分「实际观察」、「仅覆盖一部分」、「未验证」；Windows 本机开发环境的证据不代替干净设备安装包，也不代替 macOS。

## 阶段 0：能力矩阵

Windows 环境 x64（10.0.22631），独立 QA 使用已安装 `omp/19.3.0`，运行文件 SHA-256 `b8361858a0232c01dd852e51ed2be313990b6b68cdf8253760cb9a78cd0c4931`。真实模型 `opencode-go/kimi-k2.7-code`，只通过已有本机认证入口使用，不读、导出或同步凭据；每次用不同的 OS 临时目录作为 cwd 和会话根，不恢复现有会话。记录仅包含合成标记、事件名称、状态和临时标识。

| 卡 | Windows（注明证据来源） | macOS |
|---|---|---|
| 0A 启动/权限 | **部分。** 绝对路径在空项目目录启动，独立空 HOME 无凭据：进程退出 1，无 JSON 帧，诊断 `No default model selected`。隔离 HOME 下配置 `openai/gpt-4o-mini` 和合成无效 key：`get_state`、prompt ACK 均成功，终局 `error`，未捕获可细分原因的受控错误码；两件测试源目录都保持空。本机已有认证返回真实模型输出。独立审批 `Approve` 生成标记一次；`Deny`、不答后中止、断 stdin、`--no-ui` 均零次。干净设备首次认证未签收。 | 未验证 |
| 0B 身份/流 | **部分。** 两个子进程的回复均可出现 `msg-2`；窗口内 `message_start`、`first_text_delta`、`message_end` 同 ID，另有 `response` / `prompt_result` 用请求 ID。不能用裸 `messageId` 作跨会话主键。适配组 [adapter_smoke.dart](../../../apps/bot-workspace/tool/probe/adapter_smoke.dart) 报告真实结构化宿主工具调用一次、ACK 与终局同请求，以及精确会话文件重开后 4 条持久消息。未签收消费方重复帧和切换私聊。 | 未验证 |
| 0C 插话/停止 | **运行时样例通过，产品语义部分。** 见下方六格。独立 B 会话在每个样例完成其自己的合成标记，未收到 A 标记；没有据此验证产品在同一私聊中的事项寻址或自然语言歧义处理。 | 未验证 |
| 0D 两级任务树 | **部分（适配组）。** [probe_advanced.py](../../../apps/bot-workspace/tool/probe/probe_advanced.py) 在合成角色和深度 2 下，根 `task_0_64aabd54` 对应 lead `GreasyFrog`；lead 的嵌套 `subagent_event` 中 `task_0_b7350851` 对应 member `GreasyFrog.DisturbedQuelea` 的 `parentToolCallId`。顺序为 lead 开始 → member 开始 → member 完成 → lead 完成；同一会话三条同角色并行分支可用 id/边区分。第二私聊同名、失败、在途消息和重启恢复未验证。 | 未验证 |
| 0E 断线/重发/交接 | **运行时样例部分。** 已保存单次无害副作用，客户端丢弃回执后杀掉自有进程；原 `prompt_result` 尚未观察。新进程 `open_session` 成功，10 条转录条目包含同一合成输入，本次动作计数前后都是 1，无重放工具帧。仅证明此查询式重开未重放；不证明应用 DB 意图对账、原位手动重发或交接去重。 | 未验证 |
| 0F 生命周期 | **Windows 部分。** 隔离 Release 的原生关窗隐藏窗口、保留原 PID；托盘菜单恢复同一窗口，明确退出后窗口、应用 PID 和托盘图标消失，未强制终止。测试时没有在途实现；关窗后在途工作、子进程确认与退出重开对账未验证。 | 未验证 |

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
- macOS：未发现本项目明确指定的可用 QA Mac，未连接非指定 SSH 主机。已观察到 `macos-15` arm64 [GitHub 原生包作业](https://github.com/XiaoXianThis/Sous/actions/runs/46303923117/job/141474877047)，在 `Package native DMG` 因不支持 `--no-codesign` 失败；打包修正 `8f91e32ee2` 已提交，不等于重跑通过。[原生包工作流](../../../.github/workflows/bot-workspace.yml) 不使用真实模型，回环探针不替代真实模型。另准备独立托管作业使用 job-local Ollama 的 Qwen3 4B 真实权重，不上传个人 OMP 凭据；截至此记录尚未观察到真实模型原生端到端作业通过。
- [GUI 执行协议](../../../apps/bot-workspace/test/e2e/manual-gui-protocol.md) 与 [独立合成夹具](../../../apps/bot-workspace/tool/qa/project_fixture.py) 不触及真实项目。另有 [真实模型宿主测试](../../../apps/bot-workspace/tool/qa/live_delivery_test.dart)，其证据不能替代桌面真实点击、系统文件选择器或安装环境。
- Windows 第一次宿主实测：真实流式私聊回复与已投递用户消息同属主管；模型调用设岗工具，确认后才出现项目负责人；主管到负责人交接记录的来源和目标匹配，空源目录在初始化及设岗后保持空。该次引用后的实施确认卡未在 20 秒观察窗出现，没有据此认定是模型选择还是路由。未执行应用动作。这是宿主集成证据，不是 GUI 证据。
- Windows 第二次宿主实测：[同一场景](../../../apps/bot-workspace/tool/qa/live_delivery_test.dart) 观察 `workspace_handoff`、收件者 `workspace_report_handoff`、结果回主管、引用同一事项后 `workspace_request_implementation` 均成功，确认前原目录仍空；调用了业务确认。之后原 20 秒观测窗内没有交付，记录中没有成功的 `write`/`read`/`workspace_stage_delivery`，未带写路径及请求归属，不能据此判断没发 prompt、模型自然终局未执行还是超时。未应用。验证程序现区分只读/写路径，使用应用状态或真实 RPC 终局推进并设单一总截止，不重发旧事项。
- Windows 合成期望 `report.txt` 字节为 `e2e-sample` 加一个 LF，SHA-256 `3a968899703427b110da0537e1d868d3a57b4ab1ce141d30771eb5b4238bc46a`；空夹具确实没有文件，Windows 快照端校验了空/缺文件/正确文件三种判定。该哈希不是模型交付已应用的证据。
- Windows 原生 Release（AOT SHA-256 `7d9c6a6fd4813e5b982d707dd5a8901207410bea397d5df10b09bc39ac017cba`）：实际打开首次模型配置，显式选择本机认证，收到真实回复 `QA_GUI_NATIVECONFIRMED`；初始仅主管，确认模型提出的设岗卡并用系统文件夹选择器绑定合成非 Git 空目录后，才出现项目负责人。主管的交接卡与负责人只读回复出现在发起私聊；正式结果未回传，右栏保持「待核对」。引用该回复仍关联同一事项，收到实施确认卡；点击后卡变为「已确认」，随后显示「OMP 未接收此消息」及断连，独立副本和空源均没有 `report.txt`。未签收应用内两级执行、交付卡或应用；留存的本机合成证据为 `win-first-reply.png`、`win-handoff-inspector.png`、`win-implementation-latest.png`、`win-implementation-progress.png`。
- 实现启动失败已单独定位：运行时组的 OMP 19.3.0 原生对照中，包含 `ls` 的 `--tools` 在 ready 前以 2 退出，诊断是 `Unknown tool in --tools: ls`；移除后进入 ready 且 `get_state` 成功。宿主修正 `ee2e23d9f141b4ecf33c13273a2f5fea6eba88ff` 不能追溯改变旧候选的失败。须以包含修正的新候选和新的隔离事项复验，不重放旧事项。
- Windows 修正后宿主 E2E **通过（1/1，53 秒）**：固定 OMP 19.3.0／`opencode-go/kimi-k2.7-code`，全新临时非 Git 空目录。主管 `workspace_handoff`、收件人 `workspace_report_handoff` 均实际成功，来源私聊有匹配事项和合成结果；该次测试在交接详情明确提示了报告工具。引用补充与实施确认后，可写运行收到 `agent_start`，`write` → `read` → `workspace_stage_delivery` 均观察到成功终局。应用前副本和差异为固定期望字节、源仍空；显式应用后源只有逐字节正确的 `report.txt`；重开宿主仍保留同一交接 ID 和已应用状态。不是安装包／GUI 证据，也不覆盖普通目录冲突或应用中断。
