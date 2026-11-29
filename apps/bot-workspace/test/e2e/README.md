# bot-workspace 手动 GUI E2E

首发验收用的**人工执行**协议与无 Git 目录校验助手。这里不跑运行时、不写验收结论文件。

冻结依据：[需求](../../../../work/specs/bot-workspace/requirements.md) · [设计](../../../../work/specs/bot-workspace/design.md) · [分期任务卡](../../../../work/specs/bot-workspace/tasks.md)。本文只描述怎么测，不修改上述规格，也不写 `acceptance.md`。

| 文件 | 用途 |
|---|---|
| [manual-gui-protocol.md](manual-gui-protocol.md) | 逐场景可执行的手工步骤、固定期望字节、空白证据栏与判定 |
| [snapshot.sh](snapshot.sh) | macOS：目录快照 / 比对 / 核对（不调用 git） |
| [snapshot.ps1](snapshot.ps1) | Windows：同一位置参数 CLI 与同一清单格式（不调用 git） |

## 硬约束

- 只走真实 GUI：点击、输入、系统目录选择器。不注入 DOM、不改应用状态或数据库、不调调试接口或 RPC、不用模拟回复或伪造日志截图充当证据。判定证据只来自 GUI 观察与文件哈希；**不读取应用数据库、内部接口或 OMP 转录作为证据**。
- 首发签收只认干净 Windows / macOS 设备、专用安装包与专用配置，不复用任何既有认证或真实项目。
- 临时本机 QA 可沿用执行人**自己的**本地 OMP 正常认证，单列为「非签收」轨道（见协议末节），不接触他人进程、授权文件或真实项目，不把密钥写入任何文档，且不能替代干净设备签收。
- Windows 与 macOS 各跑一遍、各自签收；一端通过不代表另一端。
- 所有证据栏在执行时填写；未观察写「未验证」，不能从界面还原的写「未知」。本协议不含任何已执行结果。

## 无 Git 目录校验助手

两侧命令与清单格式完全相同。`S` 代表 `bash snapshot.sh` 或 `powershell -NoProfile -File snapshot.ps1`。

| 命令 | 用法 | 退出码 |
|---|---|---|
| 快照 | `S snapshot <dir> <manifest> [--dirs] [--all]` | 0 成功 / 2 用法或不支持项 |
| 比对 | `S compare <a> <b> [<expect>]` | 0 相同 / 1 有差异 / 2 用法错误 |
| 核对（子集） | `S check <expect> <dir>` | 0 全部命中 / 1 有缺失或不符 / 2 用法错误 |

清单格式（LF 行尾、按 POSIX 相对路径排序，Windows 与 macOS 产出逐字节一致）：

```
# bw-e2e-snapshot-v1
<relative-path>\tF\t<sha256-lowercase>
<relative-path>\tD\t<64-zeros>
```

`F` 文件、`D` 目录（`--dirs` 时记录）；遇到符号链接直接报错退出，不跟随。默认忽略 `.DS_Store` / `Thumbs.db` / `desktop.ini`，用 `--all` 取消忽略。清单必须写在被检目录之外。

**同一比对链上的每次 `snapshot` 必须使用完全相同的 `--dirs` / `--all` 组合**：本协议统一用 `--dirs`、不用 `--all`。混用会让根目录 `D .` 记录被误判为删除。

## 夹具生成（可选）

可从仓库根目录执行 `python apps/bot-workspace/tool/qa/project_fixture.py`，取得临时目录、`empty` / `existing` / `conflict`、`app-data`、证据目录和两个独立的固定字节期望目录。**不要把期望目录授权给 Bot。** 生成器不执行应用或写入交付；仍须执行 [C1–C4](manual-gui-protocol.md#无-git-目录校验c1c4)。

## 实际宿主单测（不等于 GUI 验收）

在 `apps/bot-workspace/` 设置 `BOT_WORKSPACE_QA_OMP` 为经授权的 OMP 绝对路径、`BOT_WORKSPACE_QA_MODEL` 为可用的 `provider/model`（二者均不是密钥），然后运行 `flutter test tool/qa/live_delivery_test.dart`。使用该设备允许使用的认证方式，不为此测试导出密钥，不在共享日志中保留模型转录。此检查使用真实宿主、模型和合成空目录，但不验证安装包、系统目录选择器或原生窗体。
