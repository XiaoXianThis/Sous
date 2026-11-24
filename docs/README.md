# sous

**你的项目负责人：你在对话里说要做什么，Sous 安排助手去做，做完把成果交回给你。**

> *sous* 取自法餐后厨的 *sous-chef*（副主厨）：你是主厨，重要决定由你拍板。

## Sous 是什么

- **负责人「Sous」**：你只和它对话，可以连发几条消息。它记得你的项目和偏好，自己决定要不要建任务、派给几个助手，只在有结果、需要你决定或遇到阻塞时开口。
- **助手**：真正动手的是助手（默认 Codex CLI）。每个任务一台一次性的 Linux 虚拟机，里面只有项目的一份副本：能上公网装依赖、跑测试，但碰不到你的电脑、局域网和密钥文件。
- **成果**：做完的改动放进项目里的一个新 git 分支 `sous/...`，不动你当前的工作区。点「合并」才会合入；不是 git 的文件夹可以一键应用，并且能撤销。

详细说明见[桌面自动工作](guides/desktop-auto-work.md)。

## 安装

从 [GitHub Releases](https://github.com/XiaoXianThis/Sous/releases) 下载：

| 电脑 | 下载 | 能做什么 |
|---|---|---|
| Apple Silicon Mac | `sous-desktop_<版本>_darwin_arm64.dmg`（或同名 `.zip`） | 全部功能：对话、项目、助手干活和分支交付 |
| Windows | `sous-desktop_<版本>_windows_amd64.zip` | 只支持聊天、项目和记忆，不能派助手 |
| Intel Mac、Linux | 命令行 `sous`（用 `sous hub` 在浏览器里打开） | 只支持聊天 |

打开 DMG，把 Sous 拖进「应用程序」再打开。启动不需要解锁；只有添加项目文件夹这类敏感操作才会要 Touch ID。macOS 提示无法验证开发者时，见 [macOS 签名与权限](guides/macos-signing-and-permissions.md)。

## 第一次打开

1. **选一个模型。** 选服务商卡片（OpenAI、Anthropic、DeepSeek、Kimi、通义、智谱、豆包等）并粘贴密钥，或选自动发现的本机 Ollama、LM Studio，或「登录 Sous 云」用赠送额度。Sous 会自动测试，包括能不能调用工具。见[选择模型](guides/models.md)。
2. **把项目文件夹交给它。** 点「添加项目」，在系统选择器里选中项目文件夹，确认一次授权。
3. **直接说要做什么**，比如「修复失败的测试」。负责人会派助手去做，完成后在对话里汇报，并弹出系统通知。

关掉窗口后 Sous 留在托盘里继续工作。

## 选择工作区

- **本机工作区**（桌面版或 `sous hub`）：数据保存在这台电脑上，只接受本机连接。见[本机工作区](guides/local-workspace.md)。
- **独立托管工作区**（`sous hosted-hub`，部署预览）：单所有者 HTTPS 源站，用 Passkey 登录，数据保存在该服务器。见[托管工作区](guides/hosted-workspace.md)。

两种工作区各自保存数据，不同步。对话和所需的项目片段会发给你选的模型服务。Sous 云（可选）只提供账号、模型额度和收件箱，不保存对话和项目，见 [Sous 云服务](guides/cloud-service.md)。旧的配对、中继和兼容主管已退役，旧数据保留在原处，不自动迁移。

## 开发者

本仓库遵循 [wokspace](https://wokspace.wxian.cc) 规范，包含 `apps/core`（Go 核心）、`apps/web`（React WebUI）、`apps/desktop`（Wails 桌面版）和 `apps/site`（Astro 官网与文档站）：

```sh
git clone https://github.com/XiaoXianThis/Sous.git
cd Sous
wok ls                 # 查看应用及任务
wok build core web     # 构建 sous 与 WebUI
wok build desktop      # 打包桌面版
wok test --all         # 运行全部测试
```

带助手的完整 Apple Silicon 包还要先构建沙盒运行器、Guest 代理和助手镜像，步骤见 [`apps/desktop/AGENTS.md`](../apps/desktop/AGENTS.md)。命令行 `sous` 支持[独立签名更新](guides/deploy.md#独立签名更新)。

## 文档索引

- [使用与运维指南](guides/README.md)：桌面自动工作、模型、本机和托管工作区、Sous 云、更新和签名。
- [系统架构](architecture/README.md)：当前桌面链路和历史设计参考。
- [应用间接口契约](api/README.md)：Hub HTTP、助手任务、沙盒、话题与方案、Sous 云等。
- [架构决策记录](decisions/README.md)：历代设计和取舍。
- [仓库与代理规范](../AGENTS.md) · [应用索引](../apps/README.md)

## License

Released under the [MIT License](../LICENSE).
