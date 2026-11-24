# 实施约定（并行开发用）

> 给实施者看的分工和接口约定。产品行为以 [requirements](requirements.md)、[design](design.md)、[topics-and-plans](topics-and-plans.md) 为准。完成后接口写入 `docs/api/`。

## 分工与文件归属

同一文件只归一个工作包；需要改别人的文件时，只做最小改动并在报告里说明。

| 包 | 归属 | 内容 |
|---|---|---|
| W1-A 负责人 | `apps/core/internal/leadagent/`（新）、`internal/prompts/`、`internal/hub/bindings.go`、`internal/supervisor/`、`internal/httpapi/httpapi.go` 的 `postMessage`、`apps/core/cmd/sous/hub.go` | 常驻第一方负责人（D6） |
| W1-B1 任务与交付 | `internal/autowork/work.go`、`routes.go`、新 `delivery.go` | 并发池、预算、新的派活 API、完成时唤醒、git 分支交付 |
| W1-B2 安全环境与助手 | `internal/localrun/`、`internal/guestwork/`、`internal/autowork/runner.go`、`cmd/sous-execution-agent/`、`cmd/sous-sandbox/`、`internal/provider/responses_server.go`（新）、`apps/core/guest-image/`（新） | 联网、资源、导入、Codex 助手、Responses 转换、开发镜像 |
| W1-C 模型接入 | `internal/acpagent/desktop-profile.go`、`model-key-*.go`、`agent.go` 中的校验和 HTTP 客户端、`internal/hub/` 中的本机模型路由、`internal/provider/` 中的模型列表 | 服务商预设、模型列表、本机发现、工具调用测试、错误分类、钥匙串 |
| W1-D 桌面外壳 | `apps/desktop/`、`internal/auth/desktop.go` | 免解锁、随机端口、日志、诊断、通知桥、打包 |
| W2 界面 | `apps/web/` | 欢迎页、微信式对话、任务卡、设置精简、项目页 |
| W2 话题与方案 | `internal/plans/`（新）、`internal/store/` 新迁移、事件类型 | 线索、话题、方案 |
| W3 云端 | `apps/cloud/`（新 app） | 账号、模型网关、收件箱、设备连接 |

## 接口：负责人 ↔ 任务（W1-A 调用，W1-B1 实现）

```go
package autowork

type Request struct {
    ThreadID, TopicID string // 发起的对话和话题；话题可以为空
    ProjectID string        // 必填，必须已授权
    SourceSeq int64         // 发起这件事的消息序号，用于去重
    Index     int           // 同一轮里的第几个任务，从 0 开始；(ThreadID, SourceSeq, Index) 唯一
    Title, Goal string
    Acceptance string       // 验收标准，自然语言
    Verify     string       // 可选：验收命令；空时由助手自行确定并在结果中说明
    Kind       string       // dev / review / research / repro / proto；默认 dev
    PlanID     string       // 可选
    DependsOn  []string     // 依赖的任务 ID，全部 done 后才开始
    External   bool         // 来源链上有外部线索：需要用户确认后才开始（state=awaiting_confirm）
}
type TaskView struct {
    ID, ProjectID, ThreadID, TopicID, PlanID, Kind, Title, State, Phase, Summary string
    Branch     string // 交付的分支，如 sous/fix-login-3f2a
    Changes    int
    VerifyExit int
    CreatedAt, UpdatedAt int64
}
func (s *Service) Execute(ctx context.Context, r Request) (TaskView, error)
func (s *Service) List(ctx context.Context, projectID string, active bool) ([]TaskView, error)
func (s *Service) Get(ctx context.Context, id string) (TaskView, error)
func (s *Service) Cancel(ctx context.Context, id string) error
func (s *Service) Confirm(ctx context.Context, id string) error // 外部来源任务的确认
func (s *Service) Granted(ctx context.Context) ([]string, error)  // 已授权的项目 ID
func (s *Service) Merge(ctx context.Context, id string) error   // 合并到当前分支（git）或应用并备份（非 git）
func (s *Service) Discard(ctx context.Context, id string) error
```

- 状态：`awaiting_confirm`、`queued`、`waiting_deps`、`running`、`done`、`failed`、`blocked`、`cancelled`、`merged`、`discarded`。
- 进入终态（done、failed、blocked、cancelled）时，在同一事务里追加 `trigger.fired`，`Kind: "task"`，`Key: "auto:<id>:<state>"`，消息写到发起对话和话题，内容是一句结构化摘要。负责人据此醒来汇报。原来的 `report` 消息保留，但界面改为渲染成任务卡更新。
- 授权不再绑定模型指纹：`auto_work_grants.model` 保留列但不再校验。

## 接口：负责人用的模型（W1-A 调用，W1-C 实现）

```go
package acpagent
// LeadModel 读取桌面配置，返回负责人和助手使用的模型；未配置时 ok=false。
func (p DesktopProfile) LeadModel() (m Model, prov provider.Provider, identity string, ok bool, err error)
```

```go
// ProbeModel 用真实请求测试连通、工具调用和流式输出；失败时返回 *ProbeError。
func ProbeModel(ctx context.Context, prov provider.Provider, m Model) error
type ProbeError struct{ Code, Message string } // Code: auth / not_found / base_url / timeout / no_tools / network / rate_limit / unknown
```

- 非回环地址的模型请求走 `http.ProxyFromEnvironment`。桌面外壳在启动 Hub 时把 macOS 系统代理（`scutil --proxy`）转成 `HTTPS_PROXY`、`HTTP_PROXY`、`NO_PROXY` 环境变量。

## 负责人消息类型（W1-A 产生，W2 渲染）

- `message.assistant` 的 `kind`：空（普通回复）、`notice`（`notify`，触发系统通知）、`ask`（提问卡片，payload 带 `options: string[]`）、`silent`（静默处理，界面显示 ✓✓）、`report`（任务卡更新，带 `task_id`）。
- 用户点提问卡片的按钮，等同于发送一条内容为该选项的用户消息，`context.reply_to` 指向提问消息。

## 绑定

- 桌面绑定选项：`lead`（默认，界面名「Sous」）、`acp`（第三方或兼容 ACP，进「高级」）、`none`。
- 已有的 `acp` 绑定在升级后自动迁移为 `lead`。

## 桌面桥（W1-D 提供，W2 调用）

WebView 中存在 `window.sousDesktop` 时可用：

```ts
notify(title: string, body: string, tag?: string): void
setBadge(count: number): void
openPath(kind: 'result' | 'project', id: string): void
pickProject(): Promise<{ projectId: string } | null> // 原生选目录 + 授权，返回新建或已有项目
exportDiagnostics(): Promise<string | null>
```

## 安全环境默认值（W1-B2）

| 项 | 值 |
|---|---|
| 网络 | `NetworkPolicy.FromProfiles(public)`：公网放行，私网、宿主、元数据封锁 |
| 资源 | 4 vCPU，4 GiB（宿主内存小于 16 GiB 时 2 GiB），磁盘 20 GiB |
| 导入 | 2 GiB、20 万个文件，含 `.git`；排除 `.env*`、`*.pem`、`*.key`、`id_rsa*`、`id_ed25519*`、`.ssh/`、`.aws/`、`.npmrc`、`.netrc`、`*.keystore`、`node_modules/`、`.venv/`、`target/`、`dist/`、`build/` |
| 时间 | 任务 60 分钟，单条命令 10 分钟 |
| 助手 | 默认 `codex`（Codex CLI），可选 `opencode`、`lite`（自研循环） |
| 模型 | 虚拟机内 `127.0.0.1:18080` 的 HTTP 端点（`/v1/responses`、`/v1/chat/completions`），经执行通道的帧转给宿主，由宿主用用户配置的服务商转换协议后调用；真实密钥不进虚拟机 |
| 交付 | 助手在 `/workspace` 中提交到分支 `sous/<slug>`；宿主取回 `git bundle`，只写 `refs/heads/sous/*` |
