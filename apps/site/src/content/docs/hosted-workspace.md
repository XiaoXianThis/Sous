---
title: "独立托管工作区（部署预览）"
description: "在独立 HTTPS 源站提供单所有者工作区，通过 Passkey 登录；不依赖个人电脑在线。"
group: "guides"
order: 2
sourceDoc: "docs/guides/hosted-workspace.md"
updatedAt: "2026-11-23"
---

独立托管是自托管部署预览，不是正式生产服务或 Sous SaaS。它由服务器持有工作区数据，使用浏览器（包括手机）管理对话、项目、任务和记忆。它不依赖桌面工作区，不连接个人电脑，也不从本机或旧工作区自动导入数据。

## 部署和首次登录

1. 准备同一版本的 Core 和 WebUI 构建产物，以及专用 HTTPS 源站和私有持久目录。托管入口不支持 Windows。部署文件和配置样例见[仓库中的托管预览指南](https://github.com/XiaoXianThis/Sous/blob/main/docs/guides/hosted-workspace.md#准备一个独立-https-源站)。
2. 从服务账号运行 `sous hosted-hub --config FILE --setup-link-file LINK_FILE` 生成首次注册链接。其中 `FILE` 是部署配置，`LINK_FILE` 是私有目录中尚未存在的文件。链接限时、只能完成一次首次注册，只交给工作区所有者。
3. 用 `sous hosted-hub --config FILE` 启动，在该 HTTPS 源站打开注册链接并注册 Passkey。后续登录使用该 Passkey。预览不提供遗失所有 Passkey 后的自助恢复。

一次只允许一个 Hub 使用同一数据目录。备份或恢复应以整个工作区数据目录为单位，恢复时使用同一 HTTPS 源站；不要用桌面或旧运行时的数据目录启动它。

## 可选功能

- **Sous ACP 主管**：默认不启用，消息照常保存但不调用模型。需要启用时，由管理员在服务器上设置 `agent_config`，指向静态模型 YAML。使用远程模型时，必要上下文会发给该服务。
- **专用云工作机预览**：由管理员另行配置，仅在明确提交脚本和输入副本后，通过短时任务租约执行。仍处于受限预览，不等于面向公众的云容量服务。见[执行预览](/docs/execution-previews/)。
