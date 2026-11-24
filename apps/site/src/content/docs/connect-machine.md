---
title: "历史：旧配对运行时已退役"
description: "旧版配对、中继和后台服务不再使用；了解原有数据如何保留。"
group: "history"
order: 1
updatedAt: "2026-11-23"
---

旧版接入电脑的配对工作区、Relay 中继、后台常驻执行服务与兼容主管已退役。以下仅为历史说明，不是当前安装指南。当前版本不支持把个人电脑注册为远程执行节点，也不支持网页远程控制个人电脑。

## 旧数据如何处理

旧配对数据留在原处，不会自动导入、迁移、改写或删除。不要用旧数据目录启动新的独立工作区。已有的本机桌面兼容主管绑定会转为「不使用主管」，不会自动选用 ACP；本机工作区内容保留。

## 现在从哪里开始

- 在本机工作：[安装 Sous Desktop](/docs/getting-started/)。
- 在浏览器管理服务器上的独立工作区：[托管部署预览](/docs/hosted-workspace/)。

如需查阅当时的配对、服务与 Agent 接入说明，可查看 [GitHub 上固定的旧版文档快照](https://github.com/XiaoXianThis/Sous/tree/9d7e1d6536c20fbb7cd1247b2921eb129bf0e639/apps/site/src/content/docs)或[历史发布记录](/changelog/)。这些资料不适用于当前版本。
