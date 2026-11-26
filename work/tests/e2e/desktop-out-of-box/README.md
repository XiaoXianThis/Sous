# 桌面开箱即用验收

启动真实桌面 E2E 专用包，用 Chromium 经测试桥登录随包 Hub。完整流程验证：只配一个模型、绑定临时 Git 项目、负责人委派内置 Codex、在待办中批准合并、主管转交用户原话与负责人回复，以及审批前和合并后重启恢复。无需预先运行 Hub，不会读取日常工作区。

## 前置条件

- Apple Silicon macOS，Node.js 24、Bun 1.3.14、Git 和支持 `-json` 的系统 SQLite。
- 按[桌面打包说明](../../../../apps/desktop/AGENTS.md#本机-e2e-专用包apple-silicon)生成 `build/desktop-e2e/sous.app`。须为带 `sous_e2e` 标签的 `dev` 专用包，包含当前 Core、Web、sandbox runner、guest agent、Microsandbox 运行时和校验过的内置 Codex 助手镜像。不要用正式包替代。
- 在本目录执行 `bun install --frozen-lockfile`，然后用 `bunx playwright-core install chromium` 安装浏览器；也可用 `SOUS_TEST_CHROMIUM` 指定现有 Chromium 可执行文件。

## 运行

- `node oob-loop.mjs --dry`：不配模型、不发消息，只验证登录、绑定项目、负责人会话和「选模型」入口。
- `node oob-loop.mjs --live`：运行完整流程并统计真实上游 HTTP 请求。**每次 live 都须事先获得授权；失败不得自行重跑。** 默认请求上限 80，包含模型列表和推理请求。
- `node oob-loop.mjs --check-db <state目录>`：在该轮桌面和 Hub 退出后，按 SQLite immutable 只读模式复核合并回执、转交副本和关联回复。不启动应用或浏览器，不调用模型。参数是一次验收保留的 `state` 目录，不是 `SOUS_HOME`。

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

每轮的截图和 `report.json` 写在 `work/tmp/desktop-out-of-box/runs/`，路径由脚本位置推导。驱动用 SIGTERM 关闭隔离桌面并等待 Hub 退出；live 会保留 `state` 供凭据扫描和数据库复核，失败时也保留现场。分享结果前检查日志和证据中是否出现密钥或 base URL，只报告命中的文件名，不打印原文。验证结束后清理临时数据，不提交截图、数据库或日志。
