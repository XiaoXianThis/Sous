# backlog

TODOs and ideas that belong to no spec. When an item takes shape, move it into a new spec and remove it here.

## 项目面板（wokspace 项目的可视化）

M5 之后再做。前提：M5 已经记下项目是不是 wokspace（`projects.layout`）。

- 符合 wokspace 规范的项目，项目页多一个可视化面板：`apps/`、`build/`、`docs/`、`work/` 四个目录对应四个 tab，可以切换。
- `apps` tab 是项目导览：每个 app 一个节点（用途、技术栈、任务表），app 之间的依赖（`build/` 产物、`docs/api/` 契约）画成连线；点进 app 看它的模块结构，也用节点图表示。
- 可以切换到传统的目录树 + 文件查看。
- 待定：文件内容从哪台机器读（Hub 不碰仓库，见 0002，需要走 Node 的只读请求）；模块结构怎么得到（静态分析还是让 agent 生成并缓存）。

## brain 故障转移测试在高负载下不稳定

`internal/brain` 的 `TestZeroTrustEndToEnd` 在全库 `go test -race ./...` 下偶发失败（`trust: epoch 1 is unknown`，随后 `e2e_test.go:340 timed out waiting for the standby leads`），单独跑稳定通过。HEAD `e3a96f6` 上就能复现，与 bot-chat P3 无关。

- 原因：测试加备用节点时，`tunneltest.World.PutDomain` 生成了新的数据密钥，只发布 epoch 2；测试固定等 1 秒就停主节点。中继上最新快照如果还是 epoch 1，备用节点解不开，按设计拒绝接管。
- 修法：这个用例只测加备用和接管，应把现有 epoch 1 的密钥也封装给备用，并等备用确认能解开最新快照后再停主节点。真正的密钥轮换另写用例：新 epoch 快照发布且可恢复后，才移除旧 epoch。不要只加长 `Sleep`。
