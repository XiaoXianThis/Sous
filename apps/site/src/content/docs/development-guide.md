---
title: "从源码构建 Sous"
description: "构建 Core、WebUI、桌面应用与官网，并找到各应用的任务表。"
group: "development"
order: 1
sourceDoc: "docs/README.md"
updatedAt: "2026-11-23"
---

## 仓库与构建

Sous 采用 wokspace 布局：`apps/core` 是 Go 核心，`apps/web` 是工作台，`apps/desktop` 打包本机工作台，`apps/site` 是本网站。使用 [wok](https://wokspace.wxian.cc) 从仓库执行：

```sh
wok ls
wok install web site
wok build core web
wok build site
wok test core web
wok test site
```

官网验证读取已构建的页面，因此先构建再测试。构建输出位于 `build/<app>/`。各应用的构建与测试细节可从[仓库应用索引](https://github.com/XiaoXianThis/Sous/blob/main/apps/README.md)进入。

## 打包桌面或试用托管

先完成 Core 和 WebUI 构建。在 macOS 上运行 `wok build desktop`。要生成 Windows amd64 包，运行 `wok run core build-windows` 后运行 `wok run desktop build-windows`。Apple Silicon 沙盒包是单独的构建路径，见[本机沙盒准备指南](https://github.com/XiaoXianThis/Sous/blob/main/docs/guides/local-sandbox.md#使用桌面沙盒工作台)。

构建托管预览使用同一版本的 Core 和 WebUI，应用与数据放在不同目录；见[独立托管部署预览](/docs/hosted-workspace/)。
