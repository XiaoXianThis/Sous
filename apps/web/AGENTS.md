# web

- Purpose: Sous 的 PWA 前端：按会话组织消息、待办、现场和设置。浏览器与桌面端共用构建产物。
- Stack: React 19 + TypeScript + Vite 6 + Tailwind CSS 4 + Vitest；Hugeicons、Motion、Radix Dialog / Popover、react-markdown + remark-gfm、highlight.js、@xterm/xterm。手写 Service Worker 和 manifest 在 `public/`。
- Depends on: Core 的 `docs/api/core-hub-http.md`、`core-desktop-sandbox-dispatch.md`、`core-desktop-auto-work.md`、`core-cloud-work.md`、`core-external-mcp.md`、`core-cloud-service.md`、`core-bot-chat.md`。本地与托管 Hub 同源提供 `build/web/`，桌面端也打包同一产物。

## Tasks

Commands run in `apps/web/`. `wok ls web` shows the resolved commands.

| task | command | windows |
|---|---|---|
| install | bun install | |
| dev | bun run dev -- --outDir "$WOK_OUT" | |
| test | bun run test | |
| check | bun run check | |
| build | bun run build -- --outDir "$WOK_OUT" | |

## 视觉与布局

- 以 `work/specs/bot-chat/design.md` §8–9 为准，`prototype.html` 是对照，冲突以设计文档为准。用 `src/app.css` 变量：`--r-ctl` 6、`--r-card` 10、`--r-pop` 14、胶囊全圆角；`--accent-soft` 是强调色 12%，`--scrim` 浅色 `rgb(20 20 20 / .32)`、深色 `rgb(0 0 0 / .5)`。只在待办、选中态、主操作使用天蓝；框架、卡片、状态、diff 均用已有灰阶，不新增装饰。卡片和气泡只用规定的 `--shadow-sm`，居中弹窗用 `--shadow-lg`。状态用图标和文字区分，不只靠颜色。次要文字在浅色、深色下均要满足 4.5:1 对比度。主题由 `theme.ts` 和 `public/theme-init.js` 写到 `<html data-theme>`，不要另用 `prefers-color-scheme` 覆盖。
- 字级（字号/行高）：标题 14/20、600；正文 13/20、400；强调 13/20、600；辅助 12/18；注 11/16。数字用等宽数字。全部图标走 `Icon.tsx` 的映射；按钮带 `aria-label`，图标说明用 `data-tip`，数字可配图标和可读说明。圆形 bot 头像列表/标题/消息 36/28/24；方形子 agent 用 `agents.ts` 的品牌图标，团队与线程头像 20。运行用灰环，等待用沙漏，失败用感叹号，完成用实心对勾。
- 按 4px 网格：标题栏 48、会话/待办行 56、团队格 48、线程条 32、图标按钮 28（图标 16）、导航按钮 36（图标 20）、表单行 28–32、胶囊 20、带字按钮 28、圆形发送按钮 32。聊天内容最大 760。弹窗详情/资料/小窗宽 880/720/440，详情最高 80dvh；标题栏 48、需要时底栏 52，正文独立滚动。表单标签在上，勾选框与开关各占一行、标签在右，行距 12。
- `Shell.tsx`：桌面导航 56、列表 264、聊天弹性（≥1100px 时最小 480）、团队 300。761–1099px 默认收起团队，展开挤占聊天而非覆盖。现场复用 `Dispatch`，占满导航右侧；设置和记事本不更换主视图。手机 ≤760px（和 `PHONE_QUERY` 一致）：消息／待办／现场／我；会话列表与聊天分别全屏，行无选中底，标题 17/22，输入框 16；团队用底部 sheet，详情用全屏 sheet。保留 Liquid Glass（决策 0018）；玻璃材质写在伪元素上，不要让 `backdrop-filter` 困住内部 fixed 元素。
- JS 动画只用 `motion/react` 的命令式 `useAnimate`，不再加 framer-motion 或直接调 WAAPI。消息淡入上移 4px/120ms、弹窗淡入缩放 0.98→1/140ms、列表重排 160ms、定位高亮 1.2s 渐隐。`MotionConfig reducedMotion="user"` 之外，组件主动判断 `useReducedMotion()`，避免非变换值仍播放。结束后不要保留影响响应式布局的内联尺寸或位移。

## 会话和数据

- 登录后先探测 `GET /conversations`。仅 `404 not_found` 启用 P1 映射：主管走 `kind: main`，项目线程合并，本地 `chatSeen` 记录每线程的已读。其他错误不退回旧 API。`ChatPanel.tsx` 复用同一个 `ChatView.tsx`；不要恢复线程选择器、项目卡片网格或项目聊天侧栏。
- Bot 模式用 `bot-api.ts` + `bot-session.ts`：会话 URL、发送对象和待办定位分别使用服务端会话 ID、稳定参与者 ID 和消息 ID；同名 `409` 只提示选择，不自动改投。用首屏 `last_seq` 建立同源 WS，重复事件不应用，`*.changed` 按资源重读；`seq=0` 的 delta 不移动游标，由持久消息替代。已读只在显示会话时向 Hub 提交；回执按实际收件人，不用旧回执推断。桌面角标用 `setBadge`。
- Bot 团队、待办和权限分别读取 `/bots/{id}/team`、`/todos`、`/bots/{id}/permissions`，不拿旧摘要补空值。成果卡只读取 `team?include_finished=1` 的 `file_count`、`lines_added` 和 `lines_removed`；缺值省略，两项增删行必须一起存在才展示，不从预览估算。Bot 资料只读记忆使用 `/bots/{id}/memories` 的游标；笔记发送历史用 `conversation_id`、`message_id` 定位，复用待办高亮。权限除接口明确支持的自动合并开关外只读；保存自动合并前验证身份，并原样使用读取的权限版本。没有已知额度池或助手直接送达时不造数据。项目管理、话题/方案、授权和成果详情继续使用明确的业务接口；预览明确标出二进制和截断，禁止显示尚未开放的委派和方案启动。关闭开关时 P1 仍用既有 `auto_work`、本地待办投影、只读会议和话题聊天，不走 Bot 读接口。
- P4 协作不进入会话列表；`ChatPanel` 把协作入口、主管摘要和持久化的提问上浮事件插入时间线，`CollaborationThread` 复用子 agent 的聊天布局且没有输入框；当前协作只允许通过专用的协作 stop 接口叫停，不调用负责人的全停操作。协作与问题的 WS 变更只触发 HTTP 重读。非用户层问题只读投影到待办；用户层继续使用常规待办与回答路径。队列计数只从协作队列读取，不推断额度。
- `Dispatch.tsx` 复用 2.5D Canvas2D 绘制、拖动缩放、交接和看板墙，接受项目或任务筛选。只画你、主管、项目负责人及当前分配给该团队的子 agent；与团队缩略图共用 `bot-scene.ts` 的项目和任务映射。运行中的任务占并发格，排队和待确认不占；上限未知时不补空格。`dispatch.ts` / `office.ts` 维护事件与布局，`dispatch-draw.ts` 绘制。只在挂载时建绘制循环；更新 `scene.input`，尺寸变了才重设画布并在同一 ResizeObserver 回调重画。
- `app.ts` 的 `chat`、`ui`、`wb` 是可变 store；改完调用对应的 `emit()`。状态归并在 `reduce.ts`，纯计算加 `*.test.ts`。概况和收件箱按修订号去抖重拉；Run 暂停、终止也可能让审批过期。哈希路由在 `route.ts`，由 `followHash` 处理浏览器与 Service Worker 的推送链接；同一页面上仅改哈希不刷新构建，必要时用 `location.reload()`。

## 交互与运行约定

- 界面只用中文，IME `isComposing` 时 Enter 不发送。项目 @ 引用在 `context.mentions` 里传保留下来的项目 id 和名称。文件通过 `api.upload` 上传，发送只带附件 id；未传完不能发送。粘贴剪贴板有文本时保留文本，大图由 `attachments.ts` 压缩，文件数和大小上限与 Hub 一致。Markdown 不渲染原始 HTML，代码按需加载高亮；可复制内容用 `.selectable`。
- 浮层通过 `components/ui/` 的 Radix 包装层：popover 限制可用宽高与 8px 边距，@ 候选不抢焦点；对话框挂载即开、卸载即关，只有最上层响应 Escape 和遮罩，设置不响应遮罩。嵌入式页面用 `SheetPageContext`，其中另开的对话框仍进 portal。触发按钮与关闭后的焦点要可用，工具提示由全局 `TipLayer` 管理。
- 手机页面不整体滚动，内容区独立滚动。安全区用 `--safe-t`、`--safe-b`、`--tabbar-space`；使用 `dvh`。`ios.ts` 用 `visualViewport` 驱动 `--vv-h`、`--vv-top`、`--kb` 与 `kb-open`，键盘打开或聊天输入聚焦时隐藏标签栏。下拉关闭 `.sheet` 依赖相邻 `.backdrop`，滑动返回使用 `[data-page]`、`[data-back]` 或向 document 派发可取消的 Escape。不要在 viewport 里禁用用户缩放。
- `workspace-transport.ts` 只走同源 REST、会话和 WebSocket。回环 `/api/v1/me` 必须是 `local_workspace`；托管用 HTTPS，HTML 和 `/me` 都声明 `hosted_workspace`。`index.html` 的 `sous-workspace=direct` 由托管 Hub 改为 `hosted`。不回退到其他工作区或传输。桌面 `/desktop` 走 `desktop-workspace.ts` 的原生桥，不注册 Service Worker；浏览器走 Passkey。敏感操作 `reauth` 按当前身份路径验证后重试。
- Bun 固定 1.3.14，用 `bun.lock`。联调先 `wok dev web`、等产物就绪后 `wok dev core`，使用 Hub 输出的工作区地址和一次性 Passkey 注册链接。不要用独立静态站替代 Hub，别输出注册令牌或真实模型密钥。验收用独立 `SOUS_HOME`、回环端口和浏览器 context。
- `vite.config.ts` 写 `build-info.json` 和 `__BUILD__`；设置、现场和登录终端等大型视图按需加载。CSP 禁止内联脚本和外部脚本、样式、字体。
