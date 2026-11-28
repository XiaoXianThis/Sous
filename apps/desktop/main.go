// Sous desktop hosts the bundled local workspace and separate native tools.
package main

import (
	"bytes"
	"context"
	"embed"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"syscall"
	"time"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"
)

//go:embed assets/tray.png
var trayIcon []byte

//go:embed assets/page/sandbox
var sandboxPage embed.FS

// version is set by the build (-ldflags "-X main.version=...").
var version = "dev"

// Release packaging can opt into the isolated debug workspace for alphas.
var debugLoginBuild = "off"

var desktopTestMain func() (bool, error)

func main() {
	if desktopTestMain != nil {
		handled, err := desktopTestMain()
		if err != nil {
			log.Fatal(err)
		}
		if handled {
			return
		}
	}
	debug := (version == "dev" || debugLoginBuild == "on") && slices.Contains(os.Args[1:], "--debug-login")
	root := sousHome()
	if debug {
		root = filepath.Join(root, "desktop-debug")
	}
	var hubLog io.Writer
	if shellLog, err := openLog(logDir(), "desktop"); err == nil {
		log.SetOutput(io.MultiWriter(os.Stderr, shellLog))
		defer shellLog.Close()
	}
	if l, err := openLog(logDir(), "hub"); err == nil {
		hubLog = io.MultiWriter(os.Stderr, l)
		defer l.Close()
	}
	log.Printf("sous desktop %s starting (%s/%s)", version, runtime.GOOS, runtime.GOARCH)
	prefs := openPrefs(root)
	alerts := &nativeAlerts{}
	local := &LocalHub{Home: root, NativeAuth: nativeUnlockSupported || debug, Debug: debug, Prefs: prefs, Log: hubLog}
	sandbox := &sandboxHost{home: root, hub: local}
	display := &desktopWorkspace{hub: local, prefs: prefs, alerts: alerts, debug: debug, openSandbox: sandbox.open}
	instance := "cc.wxian.sous.desktop"
	if version == "dev" && validID(os.Getenv("SOUS_DESKTOP_INSTANCE")) {
		// Development builds can run next to another instance (isolated SOUS_HOME).
		instance += "." + os.Getenv("SOUS_DESKTOP_INSTANCE")
	}
	app := application.New(application.Options{
		RawMessageHandler: func(w application.Window, message string, origin *application.OriginInfo) {
			display.raw(w, message, origin)
			sandbox.raw(w, message, origin)
		},
		Name:        "sous",
		Description: "sous 桌面版",
		Assets: application.AssetOptions{
			Handler: sandboxAssets(),
		},
		Mac: application.MacOptions{
			ActivationPolicy: application.ActivationPolicyRegular,
		},
		SingleInstance: &application.SingleInstanceOptions{
			UniqueID: instance,
		},
	})
	sandbox.app, display.app = app, app
	sandbox.openWorkspace = display.open
	openLocal := func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := display.open(ctx); err != nil {
			application.InvokeAsync(func() {
				app.Dialog.Info().SetTitle("无法打开本机工作区").SetMessage(err.Error()).Show()
			})
		}
	}
	alerts.onClick = func() { openLocal() }
	buildTray(app, display, openLocal, sandbox.open)
	app.Event.OnApplicationEvent(events.Common.ApplicationStarted, func(*application.ApplicationEvent) {
		go openLocal()
		go prepareDownloadedRuntime(context.Background(), root)
	})
	if runtime.GOOS == "darwin" {
		app.Event.OnApplicationEvent(events.Mac.ApplicationShouldHandleReopen, func(*application.ApplicationEvent) { go openLocal() })
	}
	if sandboxSupported() && slices.Contains(os.Args[1:], "--open-sandbox") {
		app.Event.OnApplicationEvent(events.Mac.ApplicationDidFinishLaunching, func(*application.ApplicationEvent) { sandbox.open() })
	}
	shutdown := func() {
		sandbox.stop()
		local.Stop()
	}
	app.OnShutdown(shutdown)
	// Wails handles native Quit, not SIGTERM on the GUI backend. Finish
	// managed cleanup before asking AppKit to exit. Window close still hides.
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(signals)
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-done:
		case <-signals:
			shutdown()
			application.InvokeAsync(app.Quit)
		}
	}()
	if err := app.Run(); err != nil {
		log.Fatal(err)
	}
}

func sandboxAssets() http.Handler {
	// Serve only the embedded files without redirecting /sandbox/index.html:
	// the sandbox bridge accepts that exact document URL.
	return http.StripPrefix("/sandbox/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := r.URL.Path
		body, err := sandboxPage.ReadFile("assets/page/sandbox/" + name)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(body))
	}))
}

func buildTray(app *application.App, display *desktopWorkspace, openLocal, openSandbox func()) {
	tray := app.SystemTray.New()
	tray.SetIcon(trayIcon)
	tray.SetTooltip("sous · 本机工作区")
	m := app.NewMenu()
	m.Add("打开 Sous 工作台").OnClick(func(*application.Context) { go openLocal() })
	if sandboxSupported() && sandboxBinary() != "" {
		m.Add("本机安全环境与审阅…").OnClick(func(*application.Context) { openSandbox() })
	}
	m.Add("导出诊断…").OnClick(func(*application.Context) {
		go func() {
			p, err := display.exportDiagnostics(nil)
			application.InvokeAsync(func() {
				switch {
				case err != nil:
					app.Dialog.Error().SetTitle("导出诊断失败").SetMessage(err.Error()).Show()
				case p != "":
					app.Dialog.Info().SetTitle("诊断信息已导出").SetMessage(p + "\n\n其中包含日志、版本和配置摘要，不含密钥和项目内容。").Show()
				}
			})
		}()
	})
	if nativeUnlockSupported && !display.debug {
		item := m.AddCheckbox("启动时需要 Touch ID", display.prefs.get().RequireTouchID)
		item.OnClick(func(*application.Context) {
			want := item.Checked()
			go func() {
				// Turning the check off needs the device owner; turning it on does not.
				if !want && !authenticateDeviceOwner() {
					application.InvokeAsync(func() { item.SetChecked(true); m.Update() })
					return
				}
				if err := display.prefs.update(func(p *desktopPrefs) { p.RequireTouchID = want }); err != nil {
					log.Printf("prefs: %v", err)
				}
			}()
		})
	}
	m.AddSeparator()
	m.Add(fmt.Sprintf("sous 桌面版 %s", version)).SetEnabled(false)
	m.Add("退出").OnClick(func(*application.Context) { app.Quit() })
	tray.SetMenu(m)
	tray.OnClick(func() { go openLocal() })
}
