---
title: "Sous 是什么：独立工作区"
description: "了解本机桌面与独立托管的区别，以及可选的 Sous ACP 主管和执行预览。"
group: "getting-started"
order: 1
sourceDoc: "docs/README.md"
updatedAt: "2026-11-23"
---

Sous 取自法餐后厨的 *sous-chef*（副主厨）。你是主厨：重要决定由你拍板。Sous 把对话、项目资料、任务和记忆放在同一工作区。即使不用 AI，也能手动管理这些内容。

## 选一个工作区

| 形态 | 怎么用 | 数据在哪里 |
| --- | --- | --- |
| [本机桌面](/docs/getting-started/) | 打开应用内置的工作台，在这台电脑上工作 | 本机 |
| [独立托管 · 部署预览](/docs/hosted-workspace/) | 在自己的 HTTPS 源站部署，从浏览器用 Passkey 登录 | 该工作区的服务器 |

两个工作区可以各自使用，不自动同步。托管不是远程访问桌面版，也不是 Sous 提供的账号或 SaaS。

## 主管和执行都可选

桌面版默认选中随包的 Sous ACP 主管，但在「设置 → 主管」[配置模型](/docs/workbench-and-presets/)前不会启动主管或联网。命令行和独立托管默认不启用主管，由操作者通过 YAML 显式配置。未启用时，消息照常保存，但不调用模型或自动回复。

任务默认只是工作记录。需要运行明确的命令时，见 [Apple Silicon 本机沙盒与专用云工作机预览](/docs/execution-previews/)。启用主管不会开启执行；两种执行预览也都不能远程操作个人电脑。

旧配对运行时与 Relay 中继已退役。旧数据保留在原处，不自动迁移、改写或删除。见[退役说明](/docs/connect-machine/)。
