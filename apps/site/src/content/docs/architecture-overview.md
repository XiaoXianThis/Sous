---
title: "架构：独立工作区与执行边界"
description: "本机回环、托管 HTTPS、同源连接、独立存储与可选模块。"
group: "architecture"
order: 1
sourceDoc: "docs/README.md"
updatedAt: "2026-11-23"
---

## 本机：桌面应用持有工作区

Sous Desktop 启动仅监听回环地址的本机 Hub，在应用内加载随包工作台，退出时关闭由它启动的 Hub。macOS 桌面通过系统验证解锁；Windows 桌面在内置窗口使用 Passkey，取决于 WebView 支持。工作区拥有独立身份和 SQLite 存储。它不是直接对公网提供的服务。

## 托管：浏览器直连独立源站

独立托管的 WebUI 和 API 使用同一个专用 HTTPS 源站，Passkey 与该源站绑定。工作区状态保存在该服务器，与桌面不共享身份或数据。没有配对或 Relay 中继，也不会回退到旧运行时。

## 文本辅助与执行分离

第一方 Sous ACP 主管是单独配置的文本子进程，不为工作区添加宿主命令权限。Apple Silicon 本机沙盒须通过原生窗口确认；托管预览通过专用 Worker 的任务租约运行提交的副本。两者不互相派发，托管侧不能连接或操作个人电脑。

另见[接口入口](/docs/api-and-events/)与[执行预览](/docs/execution-previews/)。
