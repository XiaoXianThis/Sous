---
title: "执行预览：本机沙盒与专用云工作机"
description: "了解 Apple Silicon 本机沙盒的授权和写回，以及独立托管的专用 Worker 能做什么。"
group: "guides"
order: 3
updatedAt: "2026-11-23"
---

两种执行预览分别装配，不依赖 ACP 主管，也不会把待办自动变成执行。执行环境不可用时，不回退到个人电脑或直接在宿主机运行。

## Apple Silicon 本机沙盒

需要带沙盒模块的 Apple Silicon Mac 桌面预览包，并按[运行时准备说明](https://github.com/XiaoXianThis/Sous/blob/main/docs/guides/local-sandbox.md#准备)配置已核验的 Microsandbox 运行时。Windows 和 Intel Mac 不在此执行预览范围内。

1. 可在本机工作台的任务详情点「请求本机沙盒」。在桌面的「本机沙盒与审阅」中领取请求，再用系统选择器选择本次要授权的输入，并在本机确认命令。任务说明只供参考。
2. 沙盒在无网络的 Guest 内运行授权内容的副本。它不挂载原项目；运行结束后先回收 Guest，再提供本机审阅材料。
3. 审阅差异，明确确认要写回的每一项。未确认不修改原件；结果不会自动同步到远程工作区。

## 独立托管的专用云工作机

托管管理员可给工作区单独配置专用 Worker。在任务详情的「云工作机」中核对并提交脚本和所需文件副本。Worker 使用短时任务租约领取，在隔离的无网络 Guest 里运行，再把回执交给托管工作区。它不会操作你的电脑、读取宿主目录或提供通用远程终端。

参考路径是单 Worker、单并发的受限预览，目前以 Apple Silicon 上的参考运行时验证；不承诺 Linux/KVM 或云厂商容量的生产可用性，也不自动写回个人电脑。搭建和限制见[专用云工作机运维说明](https://github.com/XiaoXianThis/Sous/blob/main/docs/guides/hosted-workspace.md#可选云工作机隔离预览)。
