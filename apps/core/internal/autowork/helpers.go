package autowork

// Helper agents (decision 0037): which agents are installed in the
// workstation, which one is the default, where each gets its model, the
// keys for agents' own accounts, install jobs and sign-in sessions.

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/auth"
	"github.com/XiaoXianThis/Sous/apps/core/internal/guestlife"
	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/ids"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

const helpersKey = "helpers.config"

// HelperSettings are the user's helper choices.
type HelperSettings struct {
	Default   string                  `json:"default"`
	Network   string                  `json:"network"`
	AutoMerge bool                    `json:"auto_merge"`
	Agents    map[string]AgentSetting `json:"agents"`
}

// AgentSetting is where one agent gets its model.
type AgentSetting struct {
	Source string `json:"source"`
	// Model overrides the relayed model id (same provider) for this agent.
	Model string `json:"model,omitempty"`
}

func defaultSettings() HelperSettings {
	return HelperSettings{Default: guestwork.HelperCodex, Network: "open", AutoMerge: true, Agents: map[string]AgentSetting{}}
}

// Settings reads the helper settings, filling in defaults.
func (s *Service) Settings(ctx context.Context) HelperSettings {
	out := defaultSettings()
	if s.log == nil {
		return out
	}
	if raw, err := s.log.Store.Setting(ctx, helpersKey); err == nil && raw != "" {
		_ = json.Unmarshal([]byte(raw), &out)
	}
	if !guestwork.Helper(out.Default) {
		out.Default = guestwork.HelperCodex
	}
	if out.Network != "limited" {
		out.Network = "open"
	}
	if out.Agents == nil {
		out.Agents = map[string]AgentSetting{}
	}
	return out
}

func (s *Service) saveSettings(ctx context.Context, v HelperSettings) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return s.log.Store.SetSetting(ctx, helpersKey, string(b))
}

// sourceFor is the model source an agent runs with.
func (s *Service) sourceFor(set HelperSettings, id string) string {
	a, ok := guestwork.AgentByID(id)
	if !ok {
		return guestwork.SourceSous
	}
	src := set.Agents[id].Source
	for _, x := range a.Sources() {
		if x == src {
			return src
		}
	}
	return a.Sources()[0]
}

// ---- keys ----

func (s *Service) keysPath() string { return filepath.Join(s.cfg.Home, "agent-keys.json") }

func (s *Service) keys() map[string]string {
	out := map[string]string{}
	b, err := os.ReadFile(s.keysPath())
	if err == nil {
		_ = json.Unmarshal(b, &out)
	}
	return out
}

func (s *Service) agentKey(id string) string { return s.keys()[id] }

func (s *Service) setKey(id, key string) error {
	s.keyMu.Lock()
	defer s.keyMu.Unlock()
	k := s.keys()
	if key == "" {
		delete(k, id)
	} else {
		k[id] = key
	}
	b, err := json.Marshal(k)
	if err != nil {
		return err
	}
	tmp := s.keysPath() + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.keysPath())
}

// ---- workstation commands ----

// wsArgs are the runner flags that locate the workstation.
func (s *Service) wsArgs(ctx context.Context) ([]string, error) {
	r, err := s.runtime()
	if err != nil {
		return nil, err
	}
	return []string{"--runtime-home", s.cfg.RuntimeHome, "--msb", r.MSB, "--firmware", r.Firmware, "--image-archive", r.Image, "--sous-home", s.cfg.Home, "--network", s.Settings(ctx).Network}, nil
}

type agentJob struct {
	Op    string // install / uninstall
	Log   []byte
	Error string
	Done  bool
}

// ErrHelperNeedsReinstall means that a first install is not safe. The helper
// can only be repaired through an explicit install request.
var ErrHelperNeedsReinstall = errors.New("helper_needs_reinstall")

var errHelperStatusInvalid = errors.New("助手安装状态无法解析")

type HelperNeedsReinstallError struct{ HelperID string }

func (e *HelperNeedsReinstallError) Error() string {
	return fmt.Sprintf("%s: %s 需重装", ErrHelperNeedsReinstall, e.HelperID)
}

func (e *HelperNeedsReinstallError) Unwrap() error { return ErrHelperNeedsReinstall }

func (s *Service) readInstallStatus(ctx context.Context) (guestwork.InstallStatus, error) {
	var status guestwork.InstallStatus
	args, err := s.wsArgs(ctx)
	if err != nil {
		return status, err
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	cmd := s.command(ctx, append([]string{"ws", "status"}, args...)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return status, errors.New(firstLine(stderr.String(), "无法读取工作机状态"))
	}
	if err := json.Unmarshal(out, &status); err != nil || status.Installed == nil {
		return status, errHelperStatusInvalid
	}
	return status, nil
}

// refreshInstalled updates the settings display, never the launch decision.
func (s *Service) refreshInstalled(ctx context.Context) error {
	status, err := s.readInstallStatus(ctx)
	if err != nil {
		return err
	}
	s.rememberInstalled(status)
	return nil
}

func (s *Service) rememberInstalled(status guestwork.InstallStatus) {
	got := make(map[string]bool, len(status.Installed))
	for _, id := range status.Installed {
		got[id] = true
	}
	for _, id := range status.NeedsReinstall {
		delete(got, id)
	}
	s.mu.Lock()
	s.installed, s.checked = got, time.Now()
	s.mu.Unlock()
}

func firstLine(s, fallback string) string {
	for _, l := range strings.Split(strings.TrimSpace(s), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			return l
		}
	}
	return fallback
}

// installedAgents returns the settings display snapshot; it does not
// authorize launching or installing a helper.
func (s *Service) installedAgents() (map[string]bool, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.installed, !s.checked.IsZero()
}

// ensureInstalled installs the agent when the workstation does not have it.
// It runs before a task, so the default helper works without setup.
func (s *Service) ensureInstalled(ctx context.Context, id string) error {
	return s.ensureInstalledForTask(ctx, id, "")
}

func (s *Service) ensureInstalledForTask(ctx context.Context, id, task string) error {
	if id == guestwork.HelperLite {
		return nil
	}
	status, err := s.readInstallStatus(ctx)
	if errors.Is(err, errHelperStatusInvalid) {
		return &HelperNeedsReinstallError{HelperID: id}
	}
	if err != nil {
		return err
	}
	s.rememberInstalled(status)
	if slices.Contains(status.NeedsReinstall, id) {
		return &HelperNeedsReinstallError{HelperID: id}
	}
	if slices.Contains(status.Installed, id) {
		return nil
	}
	return s.runInstallJob(ctx, id, task, false, 0)
}

// runInstall runs one install or uninstall; one per agent at a time.
func (s *Service) runInstall(ctx context.Context, id string, remove bool) error {
	return s.runInstallJob(ctx, id, "", remove, 0)
}

func (s *Service) runInstallJob(ctx context.Context, id, task string, remove bool, retryRev int64) error {
	op := "install"
	if remove {
		op = "uninstall"
	}
	s.mu.Lock()
	previous := s.jobs[id]
	if previous != nil && !previous.Done {
		s.mu.Unlock()
		return errInstallBusy
	}
	j := &agentJob{Op: op}
	s.jobs[id] = j
	s.mu.Unlock()
	if retryRev > 0 {
		if err := s.checkInstallRetry(ctx, id, retryRev); err != nil {
			s.mu.Lock()
			s.jobs[id] = previous
			s.mu.Unlock()
			if !errors.Is(err, errInstallStale) {
				return errors.Join(errInstallNotice, err)
			}
			return err
		}
	}
	err := s.invokeInstall(ctx, id, op, j)
	if !remove && (err == nil || ctx.Err() == nil) {
		settle, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if noticeErr := s.recordInstallOutcome(settle, id, task, err); noticeErr != nil {
			slog.Warn("auto-work: cannot settle helper install notice", "agent", id, "err", noticeErr)
			err = errors.Join(err, errInstallNotice)
		}
	}
	s.mu.Lock()
	j.Done = true
	s.checked = time.Time{}
	if err != nil {
		j.Error = err.Error()
		var fake *guestwork.ProxyFakeIPError
		if errors.As(err, &fake) {
			j.Log = []byte(fake.Error())
		}
	}
	s.mu.Unlock()
	var fake *guestwork.ProxyFakeIPError
	if retryRev == 0 && !errors.As(err, &fake) {
		if rerr := s.refreshInstalled(context.WithoutCancel(ctx)); rerr != nil {
			slog.Warn("auto-work: cannot refresh agents", "err", rerr)
		}
	}
	return err
}

func (s *Service) invokeInstall(ctx context.Context, id, op string, j *agentJob) error {
	args, err := s.wsArgs(ctx)
	if err == nil {
		ctx, cancel := context.WithTimeout(ctx, 25*time.Minute)
		defer cancel()
		cmd := s.command(ctx, append([]string{"ws", op, id}, args...)...)
		w := &jobWriter{s: s, j: j}
		cmd.Stdout, cmd.Stderr = w, w
		err = cmd.Run()
		if err != nil {
			return readInstallFailure(id, op, err, lastLines(j, 4))
		}
	}
	return err
}

func lastLines(j *agentJob, n int) string {
	lines := strings.Split(strings.TrimSpace(string(j.Log)), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	for i, j := 0, len(lines)-1; i < j; i, j = i+1, j-1 {
		lines[i], lines[j] = lines[j], lines[i]
	}
	return strings.Join(lines, "\n")
}

type jobWriter struct {
	s *Service
	j *agentJob
}

func (w *jobWriter) Write(p []byte) (int, error) {
	w.s.mu.Lock()
	defer w.s.mu.Unlock()
	w.j.Log = append(w.j.Log, p...)
	if over := len(w.j.Log) - 16<<10; over > 0 {
		w.j.Log = append([]byte(nil), w.j.Log[over:]...)
	}
	return len(p), nil
}

// ---- sign-in sessions ----

type loginSession struct {
	id, agent string
	cmd       *guestlife.Command
	stdin     io.WriteCloser
	cancel    context.CancelFunc
	mu        sync.Mutex
	out       []byte
	base      int // bytes dropped from the front of out
	done      bool
	err       string
	started   time.Time
}

func (l *loginSession) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.out = append(l.out, p...)
	if over := len(l.out) - 512<<10; over > 0 {
		l.out = append([]byte(nil), l.out[over:]...)
		l.base += over
	}
	return len(p), nil
}

func (s *Service) startLogin(ctx context.Context, id string) (*loginSession, error) {
	a, ok := guestwork.AgentByID(id)
	if !ok || len(a.Login) == 0 {
		return nil, errors.New("这个助手不支持在这里登录")
	}
	args, err := s.wsArgs(ctx)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	for k, l := range s.logins {
		if l.agent == id || time.Since(l.started) > 30*time.Minute {
			l.cancel()
			delete(s.logins, k)
		}
	}
	s.mu.Unlock()
	run, cancel := context.WithTimeout(context.Background(), 25*time.Minute)
	cmd := s.command(run, append([]string{"ws", "login", id}, args...)...)
	l := &loginSession{id: ids.New(), agent: id, cmd: cmd, cancel: cancel, started: time.Now()}
	cmd.Stdout, cmd.Stderr = l, l
	if l.stdin, err = cmd.StdinPipe(); err != nil {
		cancel()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		cancel()
		return nil, err
	}
	go func() {
		err := cmd.Wait()
		cancel()
		l.mu.Lock()
		l.done = true
		if err != nil && run.Err() == nil {
			l.err = "登录命令已结束：" + err.Error()
		}
		l.mu.Unlock()
		s.mu.Lock()
		s.checked = time.Time{}
		s.mu.Unlock()
	}()
	s.mu.Lock()
	s.logins[l.id] = l
	s.mu.Unlock()
	return l, nil
}

func (s *Service) login(id string) *loginSession {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.logins[id]
}

// ---- views and routes ----

// AgentView is one agent as the settings page shows it.
type AgentView struct {
	ID        string   `json:"id"`
	Name      string   `json:"name"`
	Installed bool     `json:"installed"`
	Busy      string   `json:"busy,omitempty"` // install / uninstall
	Error     string   `json:"error,omitempty"`
	Log       string   `json:"log,omitempty"`
	Sources   []string `json:"sources"`
	Source    string   `json:"source"`
	Model     string   `json:"model,omitempty"`
	HasKey    bool     `json:"has_key"`
	KeyEnv    string   `json:"key_env,omitempty"`
	CanLogin  bool     `json:"can_login"`
}

// HelpersView is GET /api/v1/helpers.
type HelpersView struct {
	Agents    []AgentView `json:"agents"`
	Default   string      `json:"default"`
	Network   string      `json:"network"`
	AutoMerge bool        `json:"auto_merge"`
	Known     bool        `json:"known"`
	Problem   string      `json:"problem,omitempty"`
}

func (s *Service) helpersView(ctx context.Context) HelpersView {
	set := s.Settings(ctx)
	keys := s.keys()
	installed, known := s.installedAgents()
	v := HelpersView{Default: set.Default, Network: set.Network, AutoMerge: set.AutoMerge, Known: known}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, a := range guestwork.Agents {
		av := AgentView{ID: a.ID, Name: a.Name, Installed: installed[a.ID], Sources: a.Sources(), Source: s.sourceFor(set, a.ID), Model: set.Agents[a.ID].Model,
			HasKey: keys[a.ID] != "", KeyEnv: a.KeyEnv, CanLogin: len(a.Login) > 0}
		if j := s.jobs[a.ID]; j != nil {
			if !j.Done {
				av.Busy = j.Op
			}
			av.Error = j.Error
			av.Log = strings.ToValidUTF8(string(j.Log[max(0, len(j.Log)-4096):]), "")
		}
		v.Agents = append(v.Agents, av)
	}
	return v
}

func fail(w http.ResponseWriter, status int, code, msg string) {
	respond(w, status, map[string]any{"error": map[string]string{"code": code, "message": msg}})
}

func decode(r *http.Request, v any) error {
	d := json.NewDecoder(io.LimitReader(r.Body, 64<<10))
	d.DisallowUnknownFields()
	return d.Decode(v)
}

func (s *Service) helperRoutes(protect func(string, http.HandlerFunc)) {
	protect("POST /api/v1/helper-install-todos/{source}/retry", func(w http.ResponseWriter, r *http.Request) {
		if _, tunnel := auth.TunnelOf(r.Context()); tunnel {
			fail(w, 404, "not_found", "没有这条安装待办")
			return
		}
		a, ok := store.HelperInstallTodoAgent(r.PathValue("source"))
		if !ok {
			fail(w, 404, "not_found", "没有这条安装待办")
			return
		}
		var in struct {
			Revision int64 `json:"revision"`
		}
		if err := decode(r, &in); err != nil || in.Revision <= 0 {
			fail(w, 400, "invalid", "请求无效")
			return
		}
		err := s.runInstallJob(r.Context(), a.ID, "", false, in.Revision)
		switch {
		case errors.Is(err, errInstallBusy), errors.Is(err, errInstallStale):
			fail(w, 409, "state", err.Error())
		case errors.Is(err, errInstallNotice):
			fail(w, 500, "unknown", errInstallNotice.Error())
		default:
			// An attempted install publishes its authoritative outcome via
			// bot.todo.changed. Keep the renderer on that same read path.
			respond(w, 200, map[string]bool{"installed": err == nil})
		}
	})
	protect("GET /api/v1/helpers", func(w http.ResponseWriter, r *http.Request) {
		v := s.helpersView(r.Context())
		if r.URL.Query().Get("refresh") == "1" || !v.Known {
			if err := s.refreshInstalled(r.Context()); err != nil {
				v = s.helpersView(r.Context())
				v.Problem = err.Error()
				respond(w, 200, v)
				return
			}
			v = s.helpersView(r.Context())
		}
		respond(w, 200, v)
	})
	protect("PUT /api/v1/helpers", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Default   *string `json:"default"`
			Network   *string `json:"network"`
			AutoMerge *bool   `json:"auto_merge"`
		}
		if err := decode(r, &in); err != nil {
			fail(w, 400, "invalid", "请求无效")
			return
		}
		set := s.Settings(r.Context())
		if in.Default != nil {
			if !guestwork.Helper(*in.Default) {
				fail(w, 400, "invalid", "未知的助手")
				return
			}
			set.Default = *in.Default
		}
		if in.Network != nil {
			if *in.Network != "open" && *in.Network != "limited" {
				fail(w, 400, "invalid", "联网设置无效")
				return
			}
			set.Network = *in.Network
		}
		if in.AutoMerge != nil {
			set.AutoMerge = *in.AutoMerge
		}
		if err := s.saveSettings(r.Context(), set); err != nil {
			fail(w, 500, "unknown", "无法保存")
			return
		}
		respond(w, 200, s.helpersView(r.Context()))
	})
	agent := func(w http.ResponseWriter, r *http.Request) (guestwork.Agent, bool) {
		a, ok := guestwork.AgentByID(r.PathValue("id"))
		if !ok {
			fail(w, 404, "not_found", "没有这个助手")
		}
		return a, ok
	}
	protect("PUT /api/v1/helpers/{id}", func(w http.ResponseWriter, r *http.Request) {
		a, ok := agent(w, r)
		if !ok {
			return
		}
		var in AgentSetting
		if err := decode(r, &in); err != nil || len(in.Model) > 200 || strings.ContainsAny(in.Model, "\"\\\n\r") {
			fail(w, 400, "invalid", "请求无效")
			return
		}
		valid := false
		for _, x := range a.Sources() {
			valid = valid || x == in.Source
		}
		if !valid {
			fail(w, 400, "invalid", a.Name+" 不支持这种模型来源")
			return
		}
		set := s.Settings(r.Context())
		set.Agents[a.ID] = AgentSetting{Source: in.Source, Model: strings.TrimSpace(in.Model)}
		if err := s.saveSettings(r.Context(), set); err != nil {
			fail(w, 500, "unknown", "无法保存")
			return
		}
		respond(w, 200, s.helpersView(r.Context()))
	})
	protect("PUT /api/v1/helpers/{id}/key", func(w http.ResponseWriter, r *http.Request) {
		a, ok := agent(w, r)
		if !ok {
			return
		}
		var in struct {
			Key string `json:"key"`
		}
		if err := decode(r, &in); err != nil {
			fail(w, 400, "invalid", "请求无效")
			return
		}
		in.Key = strings.TrimSpace(in.Key)
		if a.KeyEnv == "" || in.Key != "" && !guestwork.ValidKey(in.Key) {
			fail(w, 400, "invalid", "Key 无效")
			return
		}
		if err := s.setKey(a.ID, in.Key); err != nil {
			fail(w, 500, "unknown", "无法保存")
			return
		}
		respond(w, 200, s.helpersView(r.Context()))
	})
	for _, op := range []string{"install", "uninstall"} {
		remove := op == "uninstall"
		protect("POST /api/v1/helpers/{id}/"+op, func(w http.ResponseWriter, r *http.Request) {
			a, ok := agent(w, r)
			if !ok {
				return
			}
			s.mu.Lock()
			busy := s.jobs[a.ID] != nil && !s.jobs[a.ID].Done
			s.mu.Unlock()
			if busy {
				fail(w, 409, "busy", "这个助手正在安装或卸载")
				return
			}
			go func() {
				if err := s.runInstall(context.Background(), a.ID, remove); err != nil {
					slog.Warn("auto-work: agent "+op+" failed", "agent", a.ID, "err", err)
				}
			}()
			time.Sleep(50 * time.Millisecond)
			respond(w, 202, s.helpersView(r.Context()))
		})
	}
	protect("POST /api/v1/helpers/{id}/login", func(w http.ResponseWriter, r *http.Request) {
		a, ok := agent(w, r)
		if !ok {
			return
		}
		l, err := s.startLogin(r.Context(), a.ID)
		if err != nil {
			fail(w, 409, "state", err.Error())
			return
		}
		respond(w, 200, map[string]string{"session": l.id})
	})
	protect("GET /api/v1/helpers/login/{sid}", func(w http.ResponseWriter, r *http.Request) {
		l := s.login(r.PathValue("sid"))
		if l == nil {
			fail(w, 404, "not_found", "登录已结束")
			return
		}
		var after int
		_ = json.Unmarshal([]byte(r.URL.Query().Get("after")), &after)
		l.mu.Lock()
		from := max(0, after-l.base)
		if from > len(l.out) {
			from = len(l.out)
		}
		data := base64.StdEncoding.EncodeToString(l.out[from:])
		v := map[string]any{"data": data, "offset": l.base + len(l.out), "done": l.done, "error": l.err}
		l.mu.Unlock()
		respond(w, 200, v)
	})
	protect("POST /api/v1/helpers/login/{sid}/input", func(w http.ResponseWriter, r *http.Request) {
		l := s.login(r.PathValue("sid"))
		if l == nil {
			fail(w, 404, "not_found", "登录已结束")
			return
		}
		var in struct {
			Data string `json:"data"`
		}
		if decode(r, &in) != nil {
			fail(w, 400, "invalid", "请求无效")
			return
		}
		b, err := base64.StdEncoding.DecodeString(in.Data)
		if err != nil || len(b) > 8192 {
			fail(w, 400, "invalid", "输入无效")
			return
		}
		if _, err := l.stdin.Write(b); err != nil {
			fail(w, 409, "state", "登录已结束")
			return
		}
		respond(w, 200, map[string]bool{"ok": true})
	})
	protect("DELETE /api/v1/helpers/login/{sid}", func(w http.ResponseWriter, r *http.Request) {
		if l := s.login(r.PathValue("sid")); l != nil {
			l.cancel()
			s.mu.Lock()
			delete(s.logins, l.id)
			s.mu.Unlock()
		}
		respond(w, 200, map[string]bool{"ok": true})
	})
}
