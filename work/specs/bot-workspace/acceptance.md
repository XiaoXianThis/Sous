# Bot 工作台 · 独立验收记录

依据：[需求](requirements.md) · [设计](design.md) · [阶段 0 验证卡](tasks.md#阶段-0开工后才派发的验证卡)。**未放行**。下列记录区分「实际观察」、「仅覆盖一部分」、「未验证」；Windows 本机开发环境的证据不代替干净设备安装包，也不代替 macOS。

## 阶段 0：能力矩阵

Windows 环境 x64（10.0.22631），独立 QA 使用已安装 `omp/19.3.0`，运行文件 SHA-256 `b8361858a0232c01dd852e51ed2be313990b6b68cdf8253760cb9a78cd0c4931`。真实模型 `opencode-go/kimi-k2.7-code`，只通过已有本机认证入口使用，不读、导出或同步凭据；每次用不同的 OS 临时目录作为 cwd 和会话根，不恢复现有会话。记录仅包含合成标记、事件名称、状态和临时标识。

| 卡 | Windows 独立 QA | macOS |
|---|---|---|
| 0A 启动/权限 | **部分。** 绝对路径在空项目目录启动，独立空 HOME 无凭据：进程退出 1，无 JSON 帧，诊断 `No default model selected`，项目仍空。正常本机认证入口可得到 `ready` 及 `get_state` 成功，再得到真实模型输出。干净安装、无效已配置凭据与完整审批矩阵未签收。 | 未验证 |
| 0B 身份/流 | **部分。** 两个子进程的回复均可出现 `msg-2`；窗口内 `message_start`、`first_text_delta`、`message_end` 同 ID，另有 `response` / `prompt_result` 用请求 ID。此证据要求按会话作用域区分，不能用裸 `messageId` 作跨会话主键。未签收消费方重复帧、切换私聊、重启对账。 | 未验证 |
| 0C 插话/停止 | **运行时样例通过，产品语义部分。** 见下方六格。独立 B 会话在每个样例完成其自己的合成标记，未收到 A 标记；没有据此验证产品在同一私聊中的事项寻址或自然语言歧义处理。 | 未验证 |
| 0D 两级任务树 | 未验证：需要父工具调用、直属子任务、通知和快照的真实关联证据，不能从模型文案推断。 | 未验证 |
| 0E 断线/重发/交接 | 未签收：真实断开与交接产品记录分别核验；转录能证明到达，不证明工具副作用或可安全重放。 | 未验证 |
| 0F 生命周期 | 未验证：原生关窗、显式退出、宿主异常终止与重启需各自观察 app/子进程和会话持久化。 | 未验证 |

### Windows 0C：六个独立真实对照

复现：`python apps/bot-workspace/tool/qa/rpc_interruptions.py --case <操作>-<generation|tool>`。输入只使用合成文本，长工具是 `sleep 5`。时间为接收端单次进程内相对时间，用于证明顺序，不是产品时延承诺。

| RPC | 正在生成 | 普通工具中 |
|---|---|---|
| `steer` | A `msg-2` 首增量约 3060 ms，`response` 成功约 3063 ms，原助手消息才在 6875 ms 结束；随后 A 消费新用户 `msg-3` 并以 `msg-4` 回显唯一标记，原请求 `completed`。ACK 不能表示已经采用。 | 已核对 `args.command = sleep 5`，`tool_execution_start` 2532 ms，ACK 与匹配工具终局均约 2538 ms，终局 `isError: false`；A 随后消费新标记，原请求 `completed` 且 `sessionSettled: false`。**未确认**底层 sleep 完成还是被提前收束，不用工具成功字段推断 OS 侧行为。 |
| `follow_up` | 原助手 `msg-2` 首增量 → ACK → `msg-3` 用户和 `msg-4` 助手观察到新标记 → 原请求 `completed`。 | 同一 `toolCallId`：2853 ms 开始 → 2854 ms ACK → 8023 ms `isError: false` 工具终局 → A 才消费唯一标记，原请求 `completed`。 |
| `abort_and_prompt` | 原 `msg-2` 先有真实文本增量，随后匹配的 `message_end` 仍包含该增量；原请求 `aborted / sessionSettled:false`；替换请求独立 `completed / true` 且以新助手 `msg-4` 回显标记。 | 同一 `toolCallId`：2523 ms 开始 → 2524 ms 终局 `isError:true` → 2536 ms ACK，原请求 `aborted / false`；替换请求独立 `completed / true`。这是协议终局证据，不是控制任意外部进程的保证。 |

## 双端可达性与应用端到端

- Windows：本机发现 Flutter、Dart 与 VS 2022 MSVC。原生模型可用不代表安装包内首次配置与凭据接入已通过。
- macOS：未发现本项目明确指定的可用 QA Mac，未连接非指定 SSH 主机。发现时远端仓库公开 Actions API 返回工作流数 `0`，runner 枚举要求认证（HTTP 401），本机无 `gh`；官方 hosted runner 是可行接入方式，但工作流设计或提交不是实际运行。个人 OMP 凭据不会上传 CI。正式验收仍需可访问的 Mac 或已运行的 CI 作业，以及适合该端的专用真实模型认证。
- [GUI 执行协议](../../../apps/bot-workspace/test/e2e/manual-gui-protocol.md) 与 [独立合成夹具](../../../apps/bot-workspace/tool/qa/project_fixture.py) 不触及真实项目。另有 [真实模型宿主测试](../../../apps/bot-workspace/tool/qa/live_delivery_test.dart)，其证据不能替代桌面真实点击、系统文件选择器或安装环境。
