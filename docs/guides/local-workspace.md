# 本机工作区

本机工作区与[独立托管工作区](hosted-workspace.md)分开存储，只接受本机回环连接。它保存对话、项目、记忆和任务。桌面版默认的负责人是常驻在本机 Hub 进程里的「Sous」；在你选好模型并通过测试之前，它**不调用模型**，消息会保存，选好模型后再处理还没回复的消息。

旧配对工作区和桌面的旧运行入口已退役，不支持接入远程个人电脑。旧配对数据保留在原处，不自动迁移、改写或删除。若已安装旧版常驻服务，升级前见[停用旧服务与更新桌面](deploy.md#从旧配对版本升级)。

## 使用桌面版

1. 安装发行包（见[首页](../README.md#安装)），或自己构建：`wok build core web` 后在 macOS 上 `wok build desktop`；Windows 先 `wok run core build-windows`，再 `wok run desktop build-windows`。
2. 启动 Sous 即显示内置工作台。macOS 不需要解锁：外壳经私有管道领取一次性授权，换成本次运行的会话。想每次启动都验证，在托盘菜单勾选「启动时需要 Touch ID」（取消勾选也要系统验证）。添加项目文件夹等敏感操作仍要系统验证。非 macOS 桌面保留内置窗口的 Passkey 路径，取决于系统 WebView 支持。
3. 首次打开时选模型（见[选择模型](models.md)）。
4. 在 Apple Silicon 上点「添加项目」授权项目文件夹后，负责人就能派助手干活，成果以 git 分支交回，见[桌面自动工作](desktop-auto-work.md)。Windows 和 Intel Mac 只支持聊天、项目和记忆。
5. 可以在「设置 → 账号与设备」锁定；退出桌面版后，由它启动的本机 Hub 停止。关闭窗口时 Sous 留在托盘里继续工作。

Hub 优先用上次的端口，其次 8787，被占用时取一个空闲端口并记住。日志写在 `~/Library/Logs/Sous/`（Windows 在 `%LOCALAPPDATA%\Sous\logs`）：外壳写 `desktop.log`，Hub 写 `hub.log`，每个 5 MB、最多 5 个轮转。托盘的「导出诊断…」或「设置 → 通用」里的「导出诊断」生成一个 zip，含去掉密钥和主目录名的日志、版本和配置摘要，不读取项目内容。

> 托盘里的「本机安全环境与审阅…」是另一个手动预览入口，见[本机沙盒](local-sandbox.md)，不是助手任务的操作步骤。

## 负责人

负责人「Sous」在主对话里管理所有项目，在项目对话里只管这个项目。它：

- 把连发的几条消息放在一起理解，只回复一次；没话说时静默，界面上显示已读。
- 用 `task_execute` 把要动手的事交给助手，一轮可以派多个任务、指定依赖；用 `task_list`、`task_status`、`task_cancel`、`task_merge`、`task_discard` 跟进。只能派给已授权的项目。
- 任务结束时被唤醒，20 秒内结束的任务合在一轮汇报。没有拿到真实结果之前，不会说「已完成」。
- 需要你决定时发一张带选项的提问卡片（`ask`），重要的事用系统通知（`notify`）。
- 可以保存和查找记忆，创建定时任务，查回长对话的原文；长对话会自动压缩成摘要。

每轮开始时，负责人会看到一块看板：可以派活的项目、进行中的任务和等你决定的事。

## 高级：ACP 主管

「设置 → 通用 → 高级 → 负责人连接」可以改用 Sous ACP 主管或「不使用主管」。ACP 主管是独立进程，只能查项目名称和 ID、在主对话查询记忆、在用户回合登记待分配任务；不读宿主项目文件、不派助手、不执行命令、不处理审批，也不支持附件和会议。已有的 ACP 绑定在模型可用时会自动迁移到负责人。

## 调试登录（macOS 开发包或 Alpha）

支持调试登录的包可用 `open -n -a /path/to/sous.app --args --debug-login` 启动（先退出另一份 Sous）。在内置工作台点击「显示验证码」，关闭原生提示后输入 8 位验证码。验证码 2 分钟内有效、只能使用一次；多次输错需要重新生成。

只对 `dev` 和显式启用的 Alpha 桌面构建生效，使用独立的 `SOUS_HOME/desktop-debug/`。验证码登录后，可以在该隔离工作区配置模型或切换主管；不能改 Passkey 或替代原生的目录授权和系统验证。退出后正常启动即可恢复使用非调试工作区。

## 使用命令行

用构建后的 `sous` 执行 `sous hub --web-dir <WebUI 构建目录>`，按终端显示的链接注册或解锁。默认使用独立的 `SOUS_HOME/workspace/`（未设置时在用户的 `~/.sous` 下），不能同时运行两个 Hub 操作该目录。CLI 接受 `--agent none`（默认）或 `--agent acp --agent-config <模型 YAML>`；负责人 `lead` 只在桌面托管模式（`--desktop-agent-switch`）下可用，助手只在 Apple Silicon 的托管桌面（`--desktop-auto-work`）下可用。如果端口被其他进程占用，用 `--listen` 选择另一个回环端口；不要把本机工作区反代到公网。

ACP 的模型 YAML 例如：

```yaml
kind: openai-chat
model: your-local-model
base_url: http://127.0.0.1:1234/v1
```

`kind` 也可选 `openai-responses` 或 `anthropic-messages`，前提是模型服务实现对应协议。手工配置的密钥用 `api_key_env` 指定环境变量名。只有本机回环地址允许 HTTP，其他地址须用 HTTPS。浏览器不会直连模型服务。
