# 任务

- [x] 1. 宿主模型转发支持 Anthropic Messages（`/v1/messages`、`count_tokens`），带测试
- [x] 2. `guestwork`：agent 登记表、协议字段（agent、模型来源、项目、账号环境变量）、新的转发路径
- [x] 3. Guest 驱动：`sous-execution-agent` 的 ACP 模式，各 agent 的「Sous 的模型」配置
- [x] 4. 工作机：常驻虚拟机的创建 / 连接 / 初始化 / 锁 / 修复，安装、卸载、状态、登录命令
- [x] 5. 项目副本：APFS 克隆同步、链接安全的写入、改动收集、成果目录
- [x] 6. `sous-sandbox`：`auto-agent` 改用工作机，新增 `ws` 子命令
- [x] 7. Hub：助手设置与接口、Key 存储、登录会话、默认助手、`task_execute` 的助手校验
- [x] 8. 自动合并：独立审查 + 硬规则，去掉负责人的 `task_merge`
- [x] 9. 网页：设置里的「助手」页
- [x] 10. 实测：7 个 agent 的安装与握手；codex / claude / opencode 跑通改代码任务（脚本模型，当前配置的服务商返回 403）；两个项目并行；空项目；项目间隔离
- [x] 11. 打包桌面应用并重启（界面走查需要用户在应用里点一遍）
- [x] 12. 文档：决策 0037、API 契约、指南、各 app 的 AGENTS.md
- [x] 13. 同项目的排队任务按提交顺序串行，已取消的任务退出后才释放副本；不同项目按槽位并行。`TestOneProjectRunsOneTaskAtATime` 和 `TestCancelledTaskKeepsProjectUntilRunnerExits` 守住调度，`TestLiveWorkstation` 验证同步前清理遗留的 Guest 进程。
