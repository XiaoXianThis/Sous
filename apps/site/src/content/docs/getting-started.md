---
title: "快速开始：安装 Sous Desktop"
description: "下载并打开独立的本机工作台，或在本机从命令行启动工作区。"
group: "getting-started"
order: 2
sourceDoc: "docs/guides/local-workspace.md"
updatedAt: "2026-11-23"
---

## 打开桌面工作台

1. 在 [GitHub Releases](https://github.com/XiaoXianThis/Sous/releases) 选择包含独立桌面工作台的版本，下载适合系统和架构的 `sous-desktop_*.zip`（发布包提供 macOS arm64、Windows amd64）。解压后启动应用。无需额外部署 WebUI 或启动后台服务。
2. macOS 点击「验证并解锁」，按系统提示验证身份；可使用系统提供的登录密码选项。Windows 在应用的内置窗口使用 Passkey，取决于系统 WebView 支持。
3. 从[创建第一个任务](/docs/first-task/)开始。桌面默认选中随包的 Sous ACP 主管，但未配置模型时不会启动或联网。你可以离线保存对话、项目资料、手动任务和记忆；需要 AI 时，再到「设置 → 主管」[配置并测试模型](/docs/workbench-and-presets/)。

退出桌面应用时，由它启动的本机 Hub 会停止。Apple Silicon 沙盒执行需要包含沙盒模块的包和运行时，见[执行预览](/docs/execution-previews/)。

## 从命令行启动本机工作区

从[源码构建](/docs/development-guide/) Core 与 WebUI。若构建后的 `sous` 已在 `PATH` 中，可在仓库根目录运行（若使用其他输出目录，请替换 `build/web`）：

```sh
sous hub --web-dir build/web
```

按终端提示打开回环地址完成注册或解锁。默认只监听本机，数据使用 `SOUS_HOME/workspace/`（未设置 `SOUS_HOME` 时为 `~/.sous/workspace/`）。不要把本机工作区反代到公网。如需从另一台设备的浏览器访问工作区，请选择[独立托管部署预览](/docs/hosted-workspace/)，而不是公开桌面入口。
