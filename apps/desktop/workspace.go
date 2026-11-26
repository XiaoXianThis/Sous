package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"
)

const desktopPath = "/desktop"
const desktopPrefix = "sous.desktop:"
const debugCodeTTL = 2 * time.Minute
const maxDesktopMessage = 4096

// autoLoginLimit bounds how many silent grants one Hub run hands out; a
// longer pause (the desktop session's lifetime) allows the next one.
const autoLoginLimit = 3
const autoLoginWindow = 12 * time.Hour

type desktopRequest struct {
	ID      uint32 `json:"id"`
	Action  string `json:"action"`
	Code    string `json:"code,omitempty"`
	Project string `json:"project,omitempty"`
	Title   string `json:"title,omitempty"`
	Body    string `json:"body,omitempty"`
	Tag     string `json:"tag,omitempty"`
	Count   int    `json:"count,omitempty"`
	Kind    string `json:"kind,omitempty"`
	Pick    string `json:"pick,omitempty"`
}

type desktopReply struct {
	ID       uint32 `json:"id"`
	Debug    bool   `json:"debug,omitempty"`
	Sandbox  bool   `json:"sandbox,omitempty"`
	Auto     bool   `json:"auto,omitempty"`
	AutoWork bool   `json:"auto_work,omitempty"`
	Grant    string `json:"grant,omitempty"`
	Name     string `json:"name,omitempty"`
	Pick     string `json:"pick,omitempty"`
	Project  string `json:"project,omitempty"`
	Path     string `json:"path,omitempty"`
	Error    string `json:"error,omitempty"`
}

type debugCode struct {
	value string
	until time.Time
	tries int
}

func (c *debugCode) issue(now time.Time) (string, error) {
	n, err := rand.Int(rand.Reader, big.NewInt(100_000_000))
	if err != nil {
		return "", err
	}
	*c = debugCode{fmt.Sprintf("%08d", n.Int64()), now.Add(debugCodeTTL), 5}
	return c.value, nil
}

func (c *debugCode) verify(value string, now time.Time) bool {
	if c.tries == 0 || !now.Before(c.until) {
		*c = debugCode{}
		return false
	}
	c.tries--
	if subtle.ConstantTimeCompare([]byte(c.value), []byte(value)) != 1 {
		return false
	}
	*c = debugCode{}
	return true
}

// pendingPick is a folder chosen in the native picker, waiting for the page
// to register a project for it. The page only ever sees the folder name and
// an opaque token, never the path.
type pendingPick struct {
	token, path, name string
	until             time.Time
}

type desktopWorkspace struct {
	app         *application.App
	hub         *LocalHub
	prefs       *prefsStore
	alerts      *nativeAlerts
	debug       bool
	openSandbox func()
	mu          sync.Mutex
	window      *application.WebviewWindow
	windowPage  string
	busy        bool
	code        debugCode // touched only inside the serialized auth operation
	pick        pendingPick
	autoGrants  int
	autoLast    time.Time
	autoPipe    *sandboxPipe
}

func (d *desktopWorkspace) open(ctx context.Context) error {
	if err := d.hub.Ensure(ctx); err != nil {
		log.Printf("workspace: %v", err)
		return err
	}
	page := d.hub.Page()
	if page == "" {
		return errors.New("本机工作区已关闭，请重试")
	}
	if d.hub.NativeAuth {
		page = d.hub.Origin() + desktopPath
	}
	application.InvokeSync(func() {
		d.mu.Lock()
		w := d.window
		if w == nil {
			title := "Sous"
			if d.debug {
				title = "Sous · 调试工作区"
			}
			w = d.app.Window.NewWithOptions(application.WebviewWindowOptions{
				Name: "local-workspace", Title: title, URL: page, Width: 1180, Height: 780, MinWidth: 680, MinHeight: 480,
			})
			w.RegisterHook(events.Common.WindowClosing, func(e *application.WindowEvent) {
				w.Hide()
				e.Cancel()
				go d.backgroundHint()
			})
			d.window = w
		} else if !sameOrigin(d.windowPage, page) {
			// The Hub restarted on another port.
			w.SetURL(page)
		}
		d.windowPage = page
		d.mu.Unlock()
		w.Show()
		w.Focus()
	})
	return nil
}

func sameOrigin(a, b string) bool {
	ua, err1 := url.Parse(a)
	ub, err2 := url.Parse(b)
	return err1 == nil && err2 == nil && ua.Scheme == ub.Scheme && ua.Host == ub.Host
}

// backgroundHint tells the user once that closing the window keeps Sous running.
func (d *desktopWorkspace) backgroundHint() {
	if d.prefs == nil || d.prefs.get().BackgroundHintShown {
		return
	}
	if err := d.prefs.update(func(p *desktopPrefs) { p.BackgroundHintShown = true }); err != nil {
		log.Printf("prefs: %v", err)
	}
	if d.alerts != nil {
		d.alerts.notify("background", "Sous 会在后台继续工作", "可以从菜单栏的 Sous 图标重新打开工作台，或在那里退出。")
	}
}

// desktopFrame accepts only the main frame of <hub origin>/desktop.
func desktopFrame(origin *application.OriginInfo, hubOrigin string) bool {
	if origin == nil || !origin.IsMainFrame || hubOrigin == "" {
		return false
	}
	want, err := url.Parse(hubOrigin)
	if err != nil {
		return false
	}
	check := func(source string) bool {
		u, err := url.Parse(source)
		return err == nil && u.Scheme == "http" && u.Host == want.Host && u.User == nil && u.EscapedPath() == desktopPath && u.RawQuery == "" && !u.ForceQuery
	}
	return check(origin.Origin) && (origin.TopOrigin == "" || check(origin.TopOrigin))
}

func validID(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for _, c := range s {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

func validTag(s string) bool {
	if len(s) > 64 {
		return false
	}
	for _, c := range s {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("-_.:", c)) {
			return false
		}
	}
	return true
}

// parseDesktopRequest decodes a bridge message strictly and checks that each
// action carries only its own, well-formed fields.
func parseDesktopRequest(message string) (desktopRequest, bool) {
	var r desktopRequest
	if !strings.HasPrefix(message, desktopPrefix) || len(message) > maxDesktopMessage {
		return r, false
	}
	dec := json.NewDecoder(strings.NewReader(strings.TrimPrefix(message, desktopPrefix)))
	dec.DisallowUnknownFields()
	var extra json.RawMessage
	if dec.Decode(&r) != nil || r.ID == 0 || !errors.Is(dec.Decode(&extra), io.EOF) {
		return r, false
	}
	none := func(fields ...string) bool {
		for _, f := range fields {
			if f != "" {
				return false
			}
		}
		return true
	}
	notifyFields := none(r.Title, r.Body, r.Tag) && r.Count == 0
	switch r.Action {
	case "notify":
		return r, none(r.Code, r.Project, r.Kind, r.Pick) && r.Count == 0 && r.Title != "" &&
			utf8.RuneCountInString(r.Title) <= 120 && utf8.RuneCountInString(r.Body) <= 600 && validTag(r.Tag)
	case "badge":
		return r, none(r.Code, r.Project, r.Kind, r.Pick, r.Title, r.Body, r.Tag) && r.Count >= 0 && r.Count <= 1_000_000
	case "open-path":
		return r, none(r.Code, r.Pick) && notifyFields && (r.Kind == "result" || r.Kind == "project") && validID(r.Project)
	case "pick-bind":
		return r, none(r.Code, r.Kind) && notifyFields && validID(r.Project) && len(r.Pick) == 32
	case "auto-bind", "auto-revoke":
		return r, none(r.Code, r.Kind, r.Pick) && notifyFields && validID(r.Project)
	case "unlock-debug":
		return r, none(r.Project, r.Kind, r.Pick) && notifyFields && len(r.Code) == 8
	case "status", "auto-login", "unlock", "show-code", "open-sandbox", "pick-folder", "export-diagnostics":
		return r, none(r.Code, r.Project, r.Kind, r.Pick) && notifyFields
	}
	return r, false
}

func (d *desktopWorkspace) raw(w application.Window, message string, origin *application.OriginInfo) {
	if !d.hub.NativeAuth || !strings.HasPrefix(message, desktopPrefix) || !desktopFrame(origin, d.hub.Origin()) {
		return
	}
	r, ok := parseDesktopRequest(message)
	d.mu.Lock()
	if d.window == nil || w != d.window {
		d.mu.Unlock()
		return
	}
	target := d.window
	reply := desktopReply{ID: r.ID}
	if !ok {
		d.mu.Unlock()
		if r.ID != 0 {
			reply.Error = "此窗口不支持该操作。"
			d.send(target, reply)
		}
		return
	}
	switch r.Action {
	case "status":
		d.mu.Unlock()
		reply.Debug = d.debug
		reply.Sandbox = sandboxSupported() && sandboxBinary() != ""
		reply.Auto = !d.debug && d.prefs != nil && !d.prefs.get().RequireTouchID
		reply.AutoWork = supportsAutoWork()
		d.send(target, reply)
		return
	case "notify":
		d.mu.Unlock()
		if d.alerts != nil {
			go d.alerts.notify(r.Tag, r.Title, r.Body)
		}
		d.send(target, reply)
		return
	case "badge":
		d.mu.Unlock()
		if d.alerts != nil {
			d.alerts.badge(r.Count)
		}
		d.send(target, reply)
		return
	case "open-path":
		d.mu.Unlock()
		go func() {
			if err := d.openPath(r.Kind, r.Project); err != nil {
				reply.Error = err.Error()
			}
			d.send(target, reply)
		}()
		return
	}
	if d.busy {
		d.mu.Unlock()
		reply.Error = "请先完成或取消当前操作。"
		d.send(target, reply)
		return
	}
	d.busy = true
	d.mu.Unlock()
	go func() {
		if err := d.handle(target, r, &reply); err != nil {
			reply.Error = err.Error()
			log.Printf("workspace: %s: %v", r.Action, err)
		}
		d.mu.Lock()
		d.busy = false
		d.mu.Unlock()
		d.send(target, reply)
	}()
}

func (d *desktopWorkspace) handle(w *application.WebviewWindow, r desktopRequest, reply *desktopReply) error {
	switch r.Action {
	case "auto-bind", "auto-revoke":
		return d.manageAutoProject(w, r)
	case "pick-folder":
		return d.pickFolder(w, reply)
	case "pick-bind":
		return d.bindPick(r, reply)
	case "export-diagnostics":
		p, err := d.exportDiagnostics(w)
		reply.Path = p
		return err
	}
	mode := "native"
	switch {
	case r.Action == "open-sandbox" && sandboxSupported() && sandboxBinary() != "":
		application.InvokeAsync(d.openSandbox)
		return nil
	case d.debug && r.Action == "show-code":
		value, err := d.code.issue(time.Now())
		if err != nil {
			return errors.New("无法生成验证码，请重试。")
		}
		application.InvokeAsync(func() {
			d.app.Dialog.Info().AttachToWindow(w).SetTitle("Sous 调试验证码").
				SetMessage(value + "\n\n2 分钟内有效，只能使用一次。关闭此提示后，在 Sous 窗口输入验证码。").Show()
		})
		return nil
	case d.debug && r.Action == "unlock-debug":
		if !d.code.verify(r.Code, time.Now()) {
			return errors.New("验证码不正确或已失效。请重试，或重新显示验证码。")
		}
		mode = "debug"
	case !d.debug && r.Action == "auto-login" && nativeUnlockSupported:
		if err := d.allowAutoLogin(time.Now()); err != nil {
			return err
		}
	case !d.debug && r.Action == "unlock" && nativeUnlockSupported:
		if !authenticateDeviceOwner() {
			return errors.New("没有完成身份验证。可以重试，或在系统提示中使用登录密码。")
		}
	default:
		return errors.New("此窗口不支持该操作。")
	}
	// The grant can be redeemed only on the managed Hub instance which
	// issued it. Do not place it in a URL, environment variable, or log.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := d.hub.dispatch(ctx, sandboxPipeRequest{Action: "desktop-login", Outcome: mode}, &reply.Grant); err != nil {
		return errors.New("本机工作区已断开。请重新打开 Sous 工作台。")
	}
	log.Printf("workspace: %s grant issued (%s)", r.Action, mode)
	return nil
}

// allowAutoLogin applies the startup preference and the per-run limit.
func (d *desktopWorkspace) allowAutoLogin(now time.Time) error {
	if d.prefs == nil || d.prefs.get().RequireTouchID {
		return errors.New("已开启「启动时需要 Touch ID」，请用系统身份解锁。")
	}
	d.hub.mu.Lock()
	pipe := d.hub.pipe
	d.hub.mu.Unlock()
	d.mu.Lock()
	defer d.mu.Unlock()
	if pipe != d.autoPipe {
		d.autoPipe, d.autoGrants = pipe, 0
	}
	if d.autoGrants >= autoLoginLimit && now.Sub(d.autoLast) < autoLoginWindow {
		return errors.New("请用系统身份解锁。")
	}
	if now.Sub(d.autoLast) >= autoLoginWindow {
		d.autoGrants = 0
	}
	d.autoGrants++
	d.autoLast = now
	return nil
}

func (d *desktopWorkspace) send(w *application.WebviewWindow, reply desktopReply) {
	data, err := json.Marshal(reply)
	if err != nil {
		return
	}
	origin := d.hub.Origin()
	if origin == "" {
		return
	}
	application.InvokeAsync(func() {
		w.ExecJS(`if (location.origin === "` + origin + `" && location.pathname === '/desktop' && !location.search) window.dispatchEvent(new CustomEvent('sous-desktop-reply', { detail: ` + string(data) + ` }));`)
	})
}

func (d *desktopWorkspace) rememberProject(id, dir string) {
	if d.prefs == nil {
		return
	}
	if err := d.prefs.update(func(p *desktopPrefs) {
		if p.Projects == nil {
			p.Projects = map[string]string{}
		}
		if dir == "" {
			delete(p.Projects, id)
		} else {
			p.Projects[id] = dir
		}
	}); err != nil {
		log.Printf("prefs: %v", err)
	}
}

func (d *desktopWorkspace) manageAutoProject(w *application.WebviewWindow, r desktopRequest) error {
	if !supportsAutoWork() || !validID(r.Project) {
		return errors.New("本机自动工作不可用")
	}
	ctx, done := context.WithTimeout(context.Background(), 3*time.Minute)
	defer done()
	send := func(action, dir string, reply any) error {
		call, stop := context.WithTimeout(ctx, 6*time.Second)
		defer stop()
		return d.hub.dispatch(call, sandboxPipeRequest{Action: action, Project: r.Project, Directory: dir}, reply)
	}
	if r.Action == "auto-revoke" {
		var ok bool
		if err := send("auto-revoke", "", &ok); err != nil {
			return err
		}
		d.rememberProject(r.Project, "")
		return nil
	}
	var name string
	if err := send("auto-project", "", &name); err != nil {
		return err
	}
	if !d.debug && !authenticateDeviceOwner() {
		return errors.New("未完成系统身份验证")
	}
	p, err := d.chooseFolder(w)
	if err != nil {
		return errors.New("未选择项目，自动工作未开启")
	}
	confirm := &sandboxHost{app: d.app}
	if (desktopTestProject == nil || desktopTestProject(d) == "") && !confirm.confirm(ctx, w, "为此项目开启自动工作？", cleanSandboxText(name, 100)+"\n"+p+"\n\n"+grantNote, "开启自动工作") {
		return errors.New("已取消，未更改项目权限")
	}
	var ok bool
	if err := send("auto-bind", p, &ok); err != nil {
		return err
	}
	d.rememberProject(r.Project, p)
	return nil
}

const grantNote = "今后在这个项目对话中交办任务时，Sous 可自动读取所选目录中的项目文件，把任务所需内容发给当前配置的模型，并在隔离副本中执行。原项目不会被写回。可随时撤销。"

var desktopTestProject func(*desktopWorkspace) string

func (d *desktopWorkspace) chooseFolder(w *application.WebviewWindow) (string, error) {
	var p string
	if desktopTestProject != nil {
		p = desktopTestProject(d)
	}
	if p == "" {
		var err error
		p, err = d.app.Dialog.OpenFile().AttachToWindow(w).SetTitle("选择项目目录").CanChooseFiles(false).CanChooseDirectories(true).ResolvesAliases(false).SetButtonText("选择项目").PromptForSingleSelection()
		if err != nil || p == "" {
			return "", errors.New("未选择项目")
		}
	}
	st, err := os.Lstat(p)
	if err != nil || !st.IsDir() {
		return "", errors.New("请选择真实目录，不要选择链接")
	}
	return filepath.EvalSymlinks(p)
}

// pickFolder is the first half of pickProject: native picker, confirmation
// and system authentication. A folder this shell already authorized returns
// its project directly.
func (d *desktopWorkspace) pickFolder(w *application.WebviewWindow, reply *desktopReply) error {
	if !supportsAutoWork() {
		return errors.New("这台电脑上的 Sous 不支持开放项目文件夹")
	}
	p, err := d.chooseFolder(w)
	if err != nil {
		return nil // cancelled: the page resolves null
	}
	if d.prefs != nil {
		for id, dir := range d.prefs.get().Projects {
			if dir == p {
				reply.Project = id
				return nil
			}
		}
	}
	name := cleanSandboxText(filepath.Base(p), 80)
	if name == "" || name == "." || name == string(filepath.Separator) {
		name = "项目"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	confirm := &sandboxHost{app: d.app}
	if (desktopTestProject == nil || desktopTestProject(d) == "") && !confirm.confirm(ctx, w, "让 Sous 打开这个项目？", name+"\n"+p+"\n\n"+grantNote, "打开项目") {
		return nil
	}
	if !d.debug && !authenticateDeviceOwner() {
		return errors.New("未完成系统身份验证")
	}
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return err
	}
	token := fmt.Sprintf("%x", b)
	d.mu.Lock()
	d.pick = pendingPick{token: token, path: p, name: name, until: time.Now().Add(2 * time.Minute)}
	d.mu.Unlock()
	reply.Name, reply.Pick = name, token
	return nil
}

// bindPick grants the picked folder to the project the page just created.
func (d *desktopWorkspace) bindPick(r desktopRequest, reply *desktopReply) error {
	d.mu.Lock()
	pick := d.pick
	d.pick = pendingPick{}
	d.mu.Unlock()
	if pick.token == "" || subtle.ConstantTimeCompare([]byte(pick.token), []byte(r.Pick)) != 1 || time.Now().After(pick.until) {
		return errors.New("所选文件夹已失效，请重新选择")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	var ok bool
	if err := d.hub.dispatch(ctx, sandboxPipeRequest{Action: "auto-bind", Project: r.Project, Directory: pick.path}, &ok); err != nil {
		return err
	}
	d.rememberProject(r.Project, pick.path)
	reply.Project = r.Project
	return nil
}

// openPath shows a project folder or a result in the file manager. The page
// names only a kind and an ID; the folder comes from this shell's own
// records or the Hub's private pipe, and only directories are opened.
func (d *desktopWorkspace) openPath(kind, id string) error {
	var dir string
	switch kind {
	case "project":
		if d.prefs != nil {
			dir = d.prefs.get().Projects[id]
		}
		if dir == "" {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := d.hub.dispatch(ctx, sandboxPipeRequest{Action: "auto-directory", Project: id}, &dir); err != nil {
				return errors.New("找不到这个项目的文件夹")
			}
		}
	case "result":
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := d.hub.dispatch(ctx, sandboxPipeRequest{Action: "auto-result", Project: id}, &dir); err != nil {
			return errors.New("找不到这个成果")
		}
		root, err := filepath.EvalSymlinks(filepath.Join(d.hub.Home, "auto-results"))
		if err != nil {
			return errors.New("找不到这个成果")
		}
		if real, err := filepath.EvalSymlinks(dir); err != nil || !strings.HasPrefix(real, root+string(filepath.Separator)) {
			return errors.New("找不到这个成果")
		}
	default:
		return errors.New("无效的位置")
	}
	if !filepath.IsAbs(dir) {
		return errors.New("找不到这个文件夹")
	}
	st, err := os.Lstat(dir)
	if err != nil || !st.IsDir() {
		return errors.New("这个文件夹已不存在")
	}
	return revealDirectory(dir)
}

func revealDirectory(dir string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("/usr/bin/open", "--", dir)
	case "windows":
		cmd = exec.Command("explorer.exe", dir)
	default:
		cmd = exec.Command("xdg-open", dir)
	}
	hideWindow(cmd)
	return cmd.Start()
}

// exportDiagnostics asks where to save and writes the diagnostics zip.
// It returns "" when the user cancels.
func (d *desktopWorkspace) exportDiagnostics(w *application.WebviewWindow) (string, error) {
	home, _ := os.UserHomeDir()
	name := "sous-diagnostics-" + time.Now().Format("20060102-150405") + ".zip"
	dialog := d.app.Dialog.SaveFile().SetFilename(name).SetDirectory(filepath.Join(home, "Desktop")).CanCreateDirectories(true).SetButtonText("导出")
	if w != nil {
		dialog = dialog.AttachToWindow(w)
	}
	p, err := dialog.PromptForSingleSelection()
	if err != nil || p == "" {
		return "", nil
	}
	var buf bytes.Buffer
	if err := writeDiagnostics(&buf, d.collectDiagnostics()); err != nil {
		return "", fmt.Errorf("无法生成诊断信息：%w", err)
	}
	if err := os.WriteFile(p, buf.Bytes(), 0o600); err != nil {
		return "", fmt.Errorf("无法保存诊断信息：%w", err)
	}
	log.Printf("diagnostics exported (%d bytes)", buf.Len())
	return p, nil
}
