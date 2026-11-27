# desktop

- Purpose: sous 的桌面版：独立本机工作台窗口、托盘和单独的沙盒审阅工具。应用持有本机 Hub 的生命周期，用户只装这一个程序。
- Stack: Go + Wails v3（v3.1.0）
- Depends on: core 的构建产物 `build/core/sous`（打包进应用，不引用 core 源码）；契约 `docs/api/core-hub-http.md`；Apple Silicon 的包默认带 `build/core` 的 `sous-sandbox`、`sous-execution-agent-linux-arm64`、`auto-runtime/` 和 `guest-image/image.tar`，契约 `docs/api/core-sandbox-cli.md`、`docs/api/core-desktop-sandbox-dispatch.md`、`docs/api/core-desktop-auto-work.md`；随包带 `build/web` 由本机 Hub 同源提供。

## Tasks

Commands run in `apps/desktop/`. Leave a command empty to use what `wok` detects; `wok ls desktop` shows the result.

| task | command | windows |
|---|---|---|
| install | go mod download | |
| dev | go run . | |
| test | go test ./... | |
| test-hub | SOUS_TEST_HUB=1 PATH="$WOK_ROOT/build/core:$PATH" SOUS_WEB_DIR="$WOK_ROOT/build/web" go test -run TestManagedHubAutoLogin -v . | |
| build | go run ./tools/package -goos darwin -goarch arm64 -sous "$WOK_ROOT/build/core/sous" -web-dir "$WOK_ROOT/build/web" -fetch-runtime -out "$WOK_OUT" | go run ./tools/package -goos windows -sous "$WOK_ROOT/build/core/sous.exe" -web-dir "$WOK_ROOT/build/web" -out "$WOK_OUT" |
| build-download | go run ./tools/package -goos darwin -goarch arm64 -sous "$WOK_ROOT/build/core/sous" -web-dir "$WOK_ROOT/build/web" -fetch-runtime -image-mode download -image-url "$SOUS_HELPER_IMAGE_URL" -out "$WOK_OUT/download" | |
| build-lite | go run ./tools/package -goos darwin -sous "$WOK_ROOT/build/core/sous" -web-dir "$WOK_ROOT/build/web" -helpers=false -out "$WOK_OUT/lite" | |
| build-windows | go run ./tools/package -goos windows -goarch amd64 -sous "$WOK_ROOT/build/core/windows-amd64/sous.exe" -web-dir "$WOK_ROOT/build/web" -out "$WOK_OUT" | |

## Conventions

- 打包先构建 core 和 web；macOS 不修改源资源，直接把 `build/web` 放进 `Contents/Resources/web`；Windows 放入 zip 的 `sous/web/`。`SOUS_WEB_DIR` 可设开发用产物。启动应用或从托盘打开「Sous 工作台」时，通过 `sous hub --listen 127.0.0.1:<端口> --agent lead --app-managed --desktop-agent-switch` 拉起独立 Hub（优先上次的端口，其次 8787，被占用时取空闲端口并记入 `SOUS_HOME/desktop-prefs.json`，以保持 WebView 的同源存储），读取私有管道的启动记录，在应用的 WebView 载入包内工作台；关闭管道关闭所持有的进程。
- 普通和调试工作区均不传 `--agent-config`。新工作区不会调用模型，直到用户在欢迎页或「设置 → 模型」选好模型（或登录 Sous 云）；之后默认由常驻负责人（`lead`）接管，ACP 只作为高级选项；设置沿用工作台认证，由 Core 管理固定的 YAML 文件，无需桌面原生对话框或桥接。
- `sous` 二进制找法：应用旁边（macOS 是 `sous.app/Contents/MacOS/sous`，Windows 是同目录的 `sous.exe`）→ PATH → `~/.local/bin/sous`。
- 本机工作台不调用系统浏览器。macOS 默认免解锁（D4）：`/desktop` 页面请求 `auto-login`，外壳经继承管道领取一次性授权并在同源换成内存会话，不弹 Touch ID（每次 Hub 运行最多 3 次，之后 12 小时一次）；`desktop-prefs.json` 的 `require_touch_id`（托盘「启动时需要 Touch ID」，关闭它需系统验证）恢复 LocalAuthentication。`reauth` 和开放新文件夹仍要系统验证；模型和主管设置接受本次运行的桌面会话，不要求近期验证（`auth/desktop.go` 的 `RequireWorkspaceSettings`）。其他平台保留内置窗口的 Passkey 路径。`dev` 和打包时显式允许的 Alpha 构建用 `--debug-login` 启动隔离的 `SOUS_HOME/desktop-debug`，不走生物识别。
- 日志：外壳写 `desktop.log`，Hub 的 stderr 写 `hub.log`（stdout 是管道协议），在 `~/Library/Logs/Sous/`（Windows `%LOCALAPPDATA%\Sous\logs`；`SOUS_LOG_DIR` 可改），每个 5 MB、共 5 个轮转。托盘「导出诊断…」和桥 `exportDiagnostics()` 用原生保存框（默认桌面）存 zip：去掉密钥样式和主目录名的日志、版本、配置摘要（`SOUS_HOME` 顶层只列名字和大小，不读内容）。
- 系统代理：拉起 Hub 前解析 `scutil --proxy`，未设置时补 `HTTPS_PROXY`、`HTTP_PROXY`，`NO_PROXY` 总含 `localhost,127.0.0.1,::1`。
- 桥 `window.sousDesktop`（`apps/web/src/lib/desktop-workspace.ts` 在 `/desktop` 页面安装，经 `sous.desktop:` 原生消息到 `workspace.go`；只接受 Hub 当前 origin 的 `/desktop` 主框架，字段严格校验）：`notify`、`setBadge`（Dock 角标）、`openPath(kind, id)`（只收 ID：项目用外壳记录的授权目录或管道 `auto-directory`，成果用管道 `auto-result` 且须在 `SOUS_HOME/auto-results` 内；只打开目录）、`pickProject()`（原生选目录 → 确认 → 系统验证 → 页面按文件夹名 `POST /api/v1/projects` → `pick-bind` 经管道 `auto-bind`；页面只拿到名字和一次性令牌）、`exportDiagnostics()`。关闭窗口留在托盘，第一次关闭时通知一次「Sous 会在后台继续工作」。`version=dev` 时 `SOUS_DESKTOP_INSTANCE` 可与另一个实例并行运行（配合独立 `SOUS_HOME`）。
- 本机安全环境与审阅：`wok run core build-sandbox` 后 `wok build desktop`。托盘入口打开独立本机 WKWebView，桥只接受该窗口的内置主页面。路径由系统选择器授权，`run` 与 `apply` 需通过原生确认；不向工作台开放宿主 shell、授权、审阅接口。工作台请求仅从其所持本机 Hub 的私有进程管道领取，任务说明不会当作命令。
- macOS 打包（`tools/package`）：`sous.app` 有 Dock 图标和主窗口，同时保留托盘，用和 core 相同的自签名身份「Sous Dev Signing」签名，标识 `cc.wxian.sous.desktop`；里面的 `sous` 直接复制 core 已签名的产物，保持 `cc.wxian.sous`，不改变它的隐私授权。
- Windows 打包是 zip（`sous/sous-desktop.exe` + `sous/sous.exe`），`-H windowsgui` 不弹控制台；`sous.exe` 用 core 的交叉编译产物（先 `wok run core build-windows`）。

- 打包（`tools/package`）：darwin/arm64 默认带助手部件，从 `-sous` 所在目录（`build/core`）找 `sous-sandbox`（放 `MacOS/`，Hub 在自身旁边找它）、`sous-execution-agent-linux-arm64`、`auto-runtime/{msb,libkrunfw.dylib}`（`-fetch-runtime` 从 Microsandbox v0.7.16 官方发行下载并核对固定 SHA-256）和 `guest-image/image.tar`（按旁边 `image.json` 的清单摘要逐块校验）。`-image-mode bundle`（默认）放进 `Resources/auto-runtime/`；`-image-mode download -image-url <https> [-image-sha256]` 只放 `Resources/auto-runtime-base/` 与 `auto-runtime-download.json`，首次启动时外壳在 `SOUS_HOME/auto-runtime/` 组装（发布镜像是手动步骤，见 release.yml 顶部）。`-helpers=false` 不带这些。同时写 `Resources/THIRD-PARTY-NOTICES.txt`（libkrunfw GPL-2.0 与源码地址），用 `hdiutil` 生成 DMG（`-dmg=false` 跳过）。`-developer-id <身份>`（`SOUS_DEVELOPER_ID`、`-developer-id-keychain`）以 hardened runtime 和时间戳由内向外签名：`msb` 带 `com.apple.security.hypervisor` 与 `disable-library-validation`，`sous-sandbox` 带 `disable-library-validation`（SDK 解出并加载自带 FFI 库）。
- 标签发行的 macOS arm64 / Windows amd64 压缩包由 `.github/workflows/release.yml` 构建。Apple Silicon 包含沙盒运行器、Guest 代理、已核对的 Microsandbox 运行时，助手镜像为首次启动下载；DMG 另外上传（不在 `checksums.txt`）。默认用指定钥匙串和 `SOUS_SIGN=require`，不得降到 ad-hoc；配齐 Apple secrets 时改用 Developer ID 签名并公证。两份 ZIP 都纳入发行 `checksums.txt`。

- 本机完整包：先 `wok build core web`、`wok run core build-sandbox`、`wok run core build-guest-agent` 和助手镜像（`sh apps/core/guest-image/build.sh build/core/guest-image`），再 `wok build desktop`。`SOUS_SANDBOX_MSB`、`SOUS_SANDBOX_FIRMWARE`、`SOUS_SANDBOX_IMAGE_ARCHIVE` 仍可指定本地夹具。项目授权走原生选择器和私有管道；成果默认交付为项目里的 `sous/*` 分支，不改动工作区，合并由用户显式触发（决策 0036）。

## 本机 E2E 专用包（Apple Silicon）

先按上面的「本机完整包」生成包含待测 Core、Web 和助手镜像的 `dev` 底包；以下从 `apps/desktop/` 执行，只复制底包到新目标，不覆盖普通产物。发布打包工具仍拒绝 `sous_e2e`，不要发行此专用包。

```sh
base=../../build/desktop/sous.app
out=../../build/desktop/e2e/sous.app
(
  set -eu
  test "$(uname -m)" = arm64
  test "$(/usr/libexec/PlistBuddy -c 'Print :CFBundleShortVersionString' "$base/Contents/Info.plist")" = dev
  test -f "$base/Contents/Resources/auto-runtime/image.tar"
  test ! -e "$out"
  mkdir -p "$(dirname "$out")"
  ditto "$base" "$out"
  CGO_ENABLED=1 MACOSX_DEPLOYMENT_TARGET=11.0 go build -tags sous_e2e -ldflags '-X main.version=dev' -o "$out/Contents/MacOS/sous-desktop" .
  codesign --force --sign - --identifier cc.wxian.sous.desktop.e2e "$out"
  codesign --verify --strict "$out"
)
```

启动：`SOUS_HOME="$test_home" SOUS_E2E_PROJECT="$test_project" "$out/Contents/MacOS/sous-desktop" --e2e`。`test_home` 必须是空的绝对路径目录（权限 `0700`），同一测试的重启可复用已标记的目录；`test_project` 必须是与它互不包含的真实临时项目目录（绝对路径）。不要使用个人工作区或项目。此模式不打开原生窗口；随包 Hub 启动后依次写入 `e2e-bridge.json` 和 `e2e-login.json`（均为 `0600`，正常退出时清除）。

先准备 Playwright 浏览器，等到 `e2e-login.json` 出现后立刻调用 `work/tests/e2e/desktop-out-of-box/desktop-bridge.mjs` 的 `installDesktopBridge(context, test_home)` 并访问返回的 `/desktop` URL；登录授权沿用原有短时有效期，桥接令牌只留在 Node 侧。现有 Web 代码完成原生授权的同源兑换和 `pickProject()`。重启使用新的浏览器上下文和授权；用 SIGTERM 结束桌面进程并等待它关闭 Hub 后再清理临时工作区。
