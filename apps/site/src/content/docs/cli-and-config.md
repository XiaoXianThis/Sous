---
title: "独立工作区的 CLI 与配置"
description: "查找本机与独立托管的启动命令、可选主管及独立 CLI 更新。"
group: "reference"
order: 1
sourceDoc: "apps/core/cmd/sous/main.go"
updatedAt: "2026-11-23"
---

| 命令 | 用途 |
| --- | --- |
| `sous hub --web-dir DIR` | 用构建好的 WebUI 启动本机回环工作区。默认不启用主管。 |
| `sous hub --web-dir DIR --agent acp --agent-config FILE` | 用操作者提供的静态模型 YAML 显式启用 Sous ACP 主管。 |
| `sous hosted-hub --config FILE` | 从指定配置启动独立托管预览。默认不启用主管；首次注册见[托管指南](/docs/hosted-workspace/)。 |
| `sous cloud-worker --help` | 查看专用云工作机预览的参数。 |
| `sous update --check` | 检查独立命令行程序是否有新版本。`sous update` 更新 CLI，不迁移工作区数据。 |
| `sous version` | 查看当前二进制的版本。 |

本机可通过 `--home DIR` 或 `SOUS_HOME` 指定 Sous 主目录；Hub 默认使用其下的 `workspace/`。如回环端口冲突，可通过 `--listen` 选择另一回环地址。不要用它对公网提供服务。

托管配置可参考[仓库中的 `workspace.yaml` 示例](https://github.com/XiaoXianThis/Sous/blob/main/work/infra/deploy/hosted/workspace.yaml)。同时启用模型或执行不是必需步骤：模型由 `agent_config` 单独配置，专用 Worker 需单独授权。请查看[主管配置](/docs/workbench-and-presets/)和[执行预览](/docs/execution-previews/)。
