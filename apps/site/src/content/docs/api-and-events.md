---
title: "工作区 HTTP 接口与事件"
description: "了解工作区同源 API、能力探测、WebSocket 以及独立的执行契约。"
group: "reference"
order: 2
updatedAt: "2026-11-23"
---

## 同源连接

WebUI 直接连接自己的工作区 Hub：本机使用启动时提供的回环 origin，独立托管使用配置的 HTTPS origin。工作区业务使用 `/api/v1`，事件流走同源 `/ws`。会话使用 Cookie，修改数据的请求遵循 CSRF 约定。

- `GET /api/v1/me` 可识别本机或托管工作区。
- 登录后，使用 `GET /api/v1/capabilities` 查询主管状态和已装配的能力。不要仅凭启用了主管就显示执行入口，或在执行能力缺失时回退到外部机器。

各工作区的鉴权方式见 [Hub 契约中的本机直连](https://github.com/XiaoXianThis/Sous/blob/main/docs/api/core-hub-http.md#本机工作区直连)和[托管直连](https://github.com/XiaoXianThis/Sous/blob/main/docs/api/core-hub-http.md#独立云工作区直连)。

## 执行契约

- [本机沙盒请求](https://github.com/XiaoXianThis/Sous/blob/main/docs/api/core-desktop-sandbox-dispatch.md)：工作台提交待授权意图和查看状态；本机授权、运行、审阅和写回走桌面端。
- [云工作机执行](https://github.com/XiaoXianThis/Sous/blob/main/docs/api/core-cloud-work.md)：独立的 Worker 凭据与短时任务租约，不是通用宿主终端。
