package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"time"
)

// LocalHub owns a relay-free workspace. The control pipes carry a single
// readiness record and give the Hub a lifetime tied to the desktop process.
type LocalHub struct {
	Home       string
	NativeAuth bool
	Debug      bool
	Prefs      *prefsStore
	Log        io.Writer // the Hub's stderr; nil keeps the shell's stderr
	mu         sync.Mutex
	stopping   bool
	port       int
	stop       io.WriteCloser
	proc       *os.Process
	done       chan struct{}
	page       string
	pipe       *sandboxPipe
}

func sousHome() string {
	if h := os.Getenv("SOUS_HOME"); h != "" {
		return h
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".sous")
}

// sousBinary finds the Hub executable, preferring the copy shipped with the app.
func sousBinary() (string, error) {
	name := "sous"
	if runtime.GOOS == "windows" {
		name = "sous.exe"
	}
	if exe, err := os.Executable(); err == nil {
		p := filepath.Join(filepath.Dir(exe), name)
		if _, err := os.Stat(p); err == nil {
			return p, nil
		}
	}
	if p, err := exec.LookPath(name); err == nil {
		return p, nil
	}
	home, _ := os.UserHomeDir()
	p := filepath.Join(home, ".local", "bin", name)
	if _, err := os.Stat(p); err == nil {
		return p, nil
	}
	return "", errors.New("找不到 sous：请重新安装桌面版，或先安装 sous 命令行")
}

func localWebDir() (string, error) {
	if dir := os.Getenv("SOUS_WEB_DIR"); dir != "" {
		return filepath.Abs(dir)
	}
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	dir := filepath.Dir(exe)
	if runtime.GOOS == "darwin" {
		dir = filepath.Join(dir, "..", "Resources")
	}
	return filepath.Join(dir, "web"), nil
}

func (h *LocalHub) launchArgs(webDir string, port int, sandbox bool) []string {
	args := []string{"hub", "--home", h.Home, "--web-dir", webDir, "--listen", "127.0.0.1:" + strconv.Itoa(port), "--agent", "lead", "--app-managed", "--desktop-agent-switch"}
	if h.NativeAuth {
		args = append(args, "--desktop-native-auth")
	}
	if h.Debug {
		args = append(args, "--desktop-debug-workspace")
	}
	if sandbox {
		args = append(args, "--desktop-sandbox-dispatch")
		if h.NativeAuth && supportsAutoWork() {
			args = append(args, "--desktop-auto-work")
		}
	}
	return args
}

func (h *LocalHub) Ensure(ctx context.Context) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.stopping {
		return errors.New("桌面正在退出")
	}
	if h.running() {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	bin, err := sousBinary()
	if err != nil {
		return err
	}
	dir, err := localWebDir()
	if err != nil {
		return err
	}
	if st, err := os.Stat(filepath.Join(dir, "index.html")); err != nil || !st.Mode().IsRegular() {
		return errors.New("没有找到随桌面版提供的工作台，请重新安装或设置 SOUS_WEB_DIR")
	}
	saved := 0
	if h.Prefs != nil {
		saved = h.Prefs.get().Port
	}
	port, err := choosePort(saved, portFree)
	if err != nil {
		return fmt.Errorf("找不到可用的本机端口：%w", err)
	}
	err = h.launch(ctx, bin, dir, port)
	if err != nil && ctx.Err() == nil && !portFree(port) {
		// Another program took the port between the check and the bind.
		log.Printf("hub: port %d unavailable (%v); retrying on another port", port, err)
		if port, err = choosePort(0, portFree, port, saved); err == nil {
			err = h.launch(ctx, bin, dir, port)
		}
	}
	if err != nil {
		return err
	}
	if h.Prefs != nil && saved != port {
		if err := h.Prefs.update(func(p *desktopPrefs) { p.Port = port }); err != nil {
			log.Printf("prefs: %v", err)
		}
	}
	log.Printf("hub: ready on %s", originFor(port))
	return nil
}

func (h *LocalHub) launch(ctx context.Context, bin, dir string, port int) error {
	enableSandbox := sandboxBinary() != ""
	cmd := exec.Command(bin, h.launchArgs(dir, port, enableSandbox)...)
	cmd.Env = systemProxyEnv(os.Environ())
	cmd.Stderr = os.Stderr
	if h.Log != nil {
		cmd.Stderr = h.Log
	}
	hideWindow(cmd)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return err
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return err
	}
	type handshake struct {
		page string
		pipe *sandboxPipe
		err  error
	}
	ready := make(chan handshake, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		scanner := bufio.NewScanner(stdout)
		scanner.Buffer(make([]byte, 8192), 1<<20)
		if !scanner.Scan() {
			ready <- handshake{err: errors.New("本机 Hub 未返回启动记录")}
			_ = stdin.Close()
			_ = cmd.Wait()
			return
		}
		line := scanner.Bytes()
		page, err := localPage(line, originFor(port))
		var protocol struct {
			Version     int `json:"sandbox_dispatch"`
			DesktopAuth int `json:"desktop_auth"`
			AutoWork    int `json:"auto_work"`
		}
		if err == nil {
			err = json.Unmarshal(line, &protocol)
		}
		if err == nil && (enableSandbox && protocol.Version != 1 || !enableSandbox && protocol.Version != 0) {
			err = errors.New("本机 Hub 的沙盒派发协议不匹配")
		}
		if err == nil && (h.NativeAuth && protocol.DesktopAuth != 1 || !h.NativeAuth && protocol.DesktopAuth != 0) {
			err = errors.New("本机 Hub 的桌面身份协议不匹配，请重新安装完整应用")
		}
		if err == nil && protocol.AutoWork != 0 && protocol.AutoWork != 1 {
			err = errors.New("本机自动工作协议不匹配")
		}
		var pipe *sandboxPipe
		if err == nil && (enableSandbox || h.NativeAuth) {
			pipe = newSandboxPipe(stdin)
		}
		ready <- handshake{page: page, pipe: pipe, err: err}
		if pipe != nil {
			pipe.pump(scanner)
		} else {
			_, _ = io.Copy(io.Discard, stdout)
		}
		_ = cmd.Wait()
	}()
	select {
	case r := <-ready:
		if r.err == nil {
			h.stop, h.proc, h.done, h.page, h.pipe, h.port = stdin, cmd.Process, done, r.page, r.pipe, port
			return nil
		}
		err = r.err
	case <-ctx.Done():
		err = ctx.Err()
	}
	stopHubChild(stdin, cmd.Process, done)
	return fmt.Errorf("启动本机工作区失败（端口 %d；详见 %s）：%w", port, logDir(), err)
}

func localPage(line []byte, origin string) (string, error) {
	var ready struct {
		Origin   string `json:"origin"`
		SetupURL string `json:"setup_url"`
	}
	if err := json.Unmarshal(line, &ready); err != nil {
		return "", err
	}
	if ready.Origin != origin {
		return "", errors.New("本机 Hub 返回了不匹配的地址")
	}
	if ready.SetupURL == "" {
		return ready.Origin, nil
	}
	u, err := url.Parse(ready.SetupURL)
	if err != nil || u.Scheme+"://"+u.Host != ready.Origin || u.Path != "/setup" || u.RawQuery != "" || u.User != nil {
		return "", errors.New("本机 Hub 返回了无效的注册链接")
	}
	fragment, err := url.ParseQuery(u.Fragment)
	if err != nil || len(fragment) != 1 || len(fragment["token"]) != 1 || fragment.Get("token") == "" {
		return "", errors.New("本机 Hub 返回的注册链接缺少一次性令牌")
	}
	return ready.SetupURL, nil
}

func (h *LocalHub) running() bool {
	if h.done == nil {
		return false
	}
	select {
	case <-h.done:
		return false
	default:
		return true
	}
}

func (h *LocalHub) Page() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.running() {
		return ""
	}
	return h.page
}

// Origin is the running Hub's http://localhost:<port>, or "".
func (h *LocalHub) Origin() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.running() {
		return ""
	}
	return originFor(h.port)
}

func (h *LocalHub) Stop() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.stopping = true
	if h.stop == nil {
		return
	}
	stopHubChild(h.stop, h.proc, h.done)
	h.stop, h.proc, h.done, h.page, h.pipe, h.port = nil, nil, nil, "", nil, 0
}

func stopHubChild(stdin io.WriteCloser, process *os.Process, done <-chan struct{}) {
	_ = stdin.Close()
	select {
	case <-done:
	case <-time.After(47 * time.Second):
		_ = process.Kill()
		<-done
	}
}

func supportsAutoWork() bool {
	if !sandboxSupported() {
		return false
	}
	exe, err := os.Executable()
	if err != nil {
		return false
	}
	p := filepath.Join(filepath.Dir(exe), "..", "Resources", "sous-execution-agent-linux-arm64")
	st, err := os.Lstat(p)
	return err == nil && st.Mode().IsRegular()
}
