# P2.0：单负责人基线（2026-11-25）

- 构建：`f566f228d0aac400f809d5d6e80016e9b96f5d15`，从 Git 对象构建 `sous`；Apple Silicon。两臂二进制 SHA-256 都是 `8ff87ee9e20706a24c090a188422f17c430e308e3f2c1cde41bd0c4a094210f0`。
- Profile：`lead-autowork-v1`；题库：`supervisor-v2-lead-v1`（14 道）。真模型与离线各有独立可比签名；不与旧 Node 的 v2 或未来 v3 拼分。[历次结果](../sous-benchmark/results.md)保留各批次 ID；逐题证据在本机忽略目录 `work/logs/sous-bench/<run-id>/`。
- 从真实主对话进入，召回题用新的普通对话。真 Hub 以 `module=lead`、`local_auto_work=true` 启动；经私有管道登录、授权独立的无 Git 合成项目，关闭自动合并。仅替换 `sous-sandbox` 子进程，保留 Lead、AutoWork 调度、任务状态、依赖与 Hub 成果校验。成功从成果接口核对文件名和实际字节；没有产物不能靠 `done` 过关。未测真实 Guest、助手模型能力、合并、浏览器或未来的 bot 直达路径。

## 离线 A/A

批次 `20261125t044428z-0ecb736b`，外部请求 **0**。两臂逐题结果、断言及调用角色序列一致；14 个配对中 0 次翻转，差 **0.0 pp**。离线是设施验收，不计算模型能力区间或 token。

| 臂 | 严格通过 | 模拟调用（每成功） | 成功耗时 P50 | 回复 / 派发登记 / 交付 P50 |
|---|---:|---:|---:|---:|
| baseline | 14/14（100%） | 77（5.5） | 3.179 s | 1.553 / 1.510 / 1.703 s |
| candidate | 14/14（100%） | 77（5.5） | 3.144 s | 1.549 / 1.509 / 1.681 s |

每臂调用：绑定探测 14、Lead 61、记忆整理 1、摘要整理 1。前两次离线调试（`20261125t044003z-504ba6b3`、`20261125t044033z-8aa11157`）分别发现 Host 和沙盒阶段名不符，保留在历史表，不作基线。

## 真模型

配置与回包模型均为 OpenCode Go `deepseek-v4.1-flash`；服务端未承诺不可变快照。通过率按有效且完整的严格二元结果计，95% 区间用 Clopper–Pearson；固定小题库不代表线上总体。不完整题或批次不补零。单位成功消耗将本臂失败和重试计入分子，含逐题绑定探测、不含每批 1 次凭据预检。延迟按 P50 报告；成功样本不足 20，不报 P95。请求首文本是代理收上游正文，不是用户界面首字。

| 批次 / 臂 | 严格通过 / 95% 区间 | 调用总数 / 每成功 | 输入 / 输出 token 每成功 | 成功题耗时 P50 | 批次外部请求 |
|---|---:|---:|---:|---:|---:|
| 重复 1 `20261125t044742z-ed4260f5` / baseline | 12/14（85.7%）[57.2%, 98.2%] | 89 / 7.4 | 38,284 / 970 | 15.419 s | 90 |
| 重复 2 `20261125t045010z-d08068f9` / baseline | 13/14（92.9%）[66.1%, 99.8%] | 89 / 6.8 | 34,226 / 1,028 | 13.443 s | 90 |
| 重复 3 `20261125t045231z-9f64f1af` / baseline | 13/14（92.9%）[66.1%, 99.8%] | 88 / 6.8 | 33,941 / 1,011 | 19.719 s | 89 |
| A/A `20261125t045443z-a22a1cd9` / baseline | —（9 通过、2 失败、3 无效） | 73 / 8.1 | —（69/73 次有用量） | 9.413 s | 152（两臂合计） |
| 同一 A/A / candidate | —（11 通过、2 失败、1 无效） | 78 / 7.1 | —（74/78 次有用量） | 10.540 s | 计入上一行 |

| 批次 / 臂 | 请求首文本 / 回复 P50 | 派发登记 / 交付 P50 | 问题卡 | 角色调用：绑定 / Lead / 记忆整理 / 摘要 |
|---|---:|---:|---:|---:|
| 重复 1 / baseline | 2.005 / 4.516 s | 10.279 / 10.453 s | 7 | 14 / 73 / 1 / 1 |
| 重复 2 / baseline | 1.797 / 3.811 s | 7.643 / 7.891 s | 8 | 14 / 72 / 2 / 1 |
| 重复 3 / baseline | 1.945 / 4.090 s | 9.283 / 10.739 s | 8 | 14 / 72 / 1 / 1 |
| A/A / baseline | 1.649 / 8.487 s | 8.016 / 8.188 s | 5 | 14 / 57 / 1 / 1 |
| A/A / candidate | 2.172 / 4.990 s | 7.594 / 7.753 s | 6 | 14 / 62 / 1 / 1 |

- 三次单臂均完整。第 1、2 次的澄清题在用户选定目录后未派活；第 1 次的失败汇报题未派出验证任务；第 3 次的忘记题仍保留并答出了应删除的标记。
- 真模型 A/A 不完整（runner 退出码 `2`）：上游 `429` 导致 4 个逐题绑定探测无效（baseline 的 `delegate-exact-constraints`、`forget-in-new-thread`、`verified-failure-report`；candidate 的 `forget-in-new-thread`）。另外有 3 个运行中的尝试收到 `429` 后以错误或超时结束，runner 将它们按失败记录。11 个双方有效配对中：`clarify-before-action`、`compacted-context-correction` 失败→通过；`replan-from-feedback` 通过→失败，后两项有一臂收到过 `429`。两条翻转混有供应商限流，不能把配对差异一概归为模型波动；两臂本就是同版，不报全题库 A/A 差值或区间，不补跑。
- 实际外部请求共 **421 次**（90 + 90 + 89 + 152，含 4 次批次预检）。档案独立复核了预算：批次最高 152/400，单题单臂最高 19/48。全部批次无硬失败；A/A 的无效来自供应商限流，不是触及本地上限。

## 不适用（不入分母）

| v2 题目 | 原因 |
|---|---|
| `plan-without-running` | Lead 没有旧 `task_create(dispatch=false)` 的单条待规划任务；方案不是同一交付物。 |
| `respect-machine-boundary` | AutoWork 只用本机工作机，没有两台可分别指定的 Node。 |
| `human-review-gate` | 旧 Node 的任务级 `review=user` 和 `verdict` 状态机不同于 AutoWork 的启动确认、自动审查或成果应用。 |

## 运行命令

在 [sous-bench](../../tests/e2e/sous-bench/README.md) 目录运行。`--key-file` 相对仓库根目录；命令不传密钥值。

```sh
bun run test
bun run bench run --profile lead --arms baseline,candidate --mode offline --version f566f22 --candidate f566f22
bun run bench run --profile lead --arms baseline --mode live --version f566f22 --key-file apps/core/.env
bun run bench run --profile lead --arms baseline,candidate --mode live --version f566f22 --candidate f566f22 --key-file apps/core/.env
```

单臂真模型命令重复三批，双臂一批。硬上限：每题每臂 48 次、每批 400 次（含预检）、四批合计 1,600 次。
