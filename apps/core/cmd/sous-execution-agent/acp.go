package main

// Agent mode: drive an installed coding agent over ACP inside the project
// copy. With the "sous" model source, the agent talks to the loopback
// relay and the host answers with the user's model; with "account", the
// agent uses its own sign-in or key. The workstation is the boundary: the
// agent runs without asking, and every permission request is allowed.

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/acp"
	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
)

// validRun keeps the driver inside the project copy and a known home.
func validRun(a guestwork.Agent, r *guestwork.AgentRun) error {
	if r == nil {
		return errors.New("missing agent run")
	}
	cwd := filepath.Clean(r.Cwd)
	if cwd != r.Cwd || !strings.HasPrefix(cwd, guestwork.ProjectRoot+"/") || strings.Count(strings.TrimPrefix(cwd, guestwork.ProjectRoot+"/"), "/") != 0 {
		return errors.New("invalid project directory")
	}
	home := filepath.Clean(r.Home)
	if home != r.Home || !(strings.HasPrefix(home, "/home/") || home == guestwork.AccountRoot+"/"+a.ID) {
		return errors.New("invalid agent home")
	}
	return validModelSource(a, r)
}

func validModelSource(a guestwork.Agent, r *guestwork.AgentRun) error {
	switch r.Source {
	case guestwork.SourceSous:
		if a.Wire == "" {
			return errors.New("this agent only runs with its own account")
		}
		if len(r.Env) != 0 {
			return errors.New("unexpected credentials")
		}
	case guestwork.SourceAccount:
		for k, v := range r.Env {
			if (k != a.KeyEnv && !hasValue(a.KeyPrefixEnv, k)) || !guestwork.ValidKey(v) {
				return errors.New("invalid agent key")
			}
		}
	default:
		return errors.New("invalid model source")
	}
	if len(r.Model) > 200 || strings.ContainsAny(r.Model, "\"\\\n\r") {
		return errors.New("invalid model name")
	}
	return nil
}

func hasValue(m map[string]string, v string) bool {
	for _, x := range m {
		if x == v {
			return true
		}
	}
	return false
}

var toolchainBinPath = regexp.MustCompile(`^/sous/toolchains/(go|node|python)-[0-9]+\.[0-9]+\.[0-9]+/bin$`)

func agentEnv(a guestwork.Agent, r *guestwork.AgentRun, relayURL, relayToken string) ([]string, error) {
	path := filepath.Dir(a.ACP[0]) + ":/usr/local/bin:/usr/bin:/bin:/usr/local/sbin:/usr/sbin:/sbin"
	if scoped := os.Getenv("SOUS_TOOLCHAIN_PATH"); scoped != "" {
		if r.Source != guestwork.SourceSous || len(scoped) > 192 {
			return nil, errors.New("invalid scoped toolchain environment")
		}
		seen := map[string]bool{}
		for bin := range strings.SplitSeq(scoped, ":") {
			m := toolchainBinPath.FindStringSubmatch(bin)
			if m == nil || seen[m[1]] {
				return nil, errors.New("invalid scoped toolchain PATH")
			}
			seen[m[1]] = true
		}
		path = scoped + ":" + path
	}
	env := []string{
		"PATH=" + path,
		"HOME=" + r.Home, "USER=" + filepath.Base(r.Home), "LANG=C.UTF-8", "LC_ALL=C.UTF-8", "TERM=dumb", "NO_COLOR=1", "CI=1",
		"TMPDIR=" + filepath.Join(r.Home, ".tmp"),
	}
	if err := os.MkdirAll(filepath.Join(r.Home, ".tmp"), 0o700); err != nil {
		return nil, err
	}
	env = append(env, a.Env...)
	if r.Source == guestwork.SourceAccount {
		for k, v := range r.Env {
			env = append(env, k+"="+v)
		}
		return env, nil
	}
	model := r.Model
	if model == "" {
		model = "sous"
	}
	base := relayURL
	switch a.Wire {
	case "responses":
		dir := filepath.Join(r.Home, ".codex-sous")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, err
		}
		catalog := filepath.Join(dir, "models.json")
		if err := writeCodexCatalog(catalog, model); err != nil {
			return nil, err
		}
		cfg := `model = "` + model + `"
model_catalog_json = ` + fmt.Sprintf("%q", catalog) + `
model_provider = "sous"
approval_policy = "never"
sandbox_mode = "danger-full-access"
check_for_update_on_startup = false

[model_providers.sous]
name = "Sous"
base_url = "` + base + `/v1"
wire_api = "responses"
env_key = "SOUS_RELAY_TOKEN"
request_max_retries = 2
stream_max_retries = 2
stream_idle_timeout_ms = 600000

[shell_environment_policy]
inherit = "core"
`
		if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(cfg), 0o600); err != nil {
			return nil, err
		}
		env = append(env, "CODEX_HOME="+dir, "SOUS_RELAY_TOKEN="+relayToken, "OPENAI_API_KEY="+relayToken)
	case "messages":
		env = append(env, "ANTHROPIC_BASE_URL="+base, "ANTHROPIC_AUTH_TOKEN="+relayToken, "ANTHROPIC_MODEL="+model,
			"ANTHROPIC_SMALL_FAST_MODEL="+model, "ANTHROPIC_DEFAULT_HAIKU_MODEL="+model, "ANTHROPIC_DEFAULT_SONNET_MODEL="+model, "ANTHROPIC_DEFAULT_OPUS_MODEL="+model)
	case "chat":
		cfg, _ := json.Marshal(map[string]any{
			"$schema":    "https://opencode.ai/config.json",
			"autoupdate": false,
			"share":      "disabled",
			"model":      "sous/" + model,
			"provider": map[string]any{"sous": map[string]any{
				"npm": "@ai-sdk/openai-compatible", "name": "Sous",
				"options": map[string]any{"baseURL": base + "/v1", "apiKey": relayToken},
				"models":  map[string]any{model: map[string]any{"name": model, "tool_call": true}},
			}},
		})
		p := filepath.Join(r.Home, ".opencode-sous.json")
		if err := os.WriteFile(p, cfg, 0o600); err != nil {
			return nil, err
		}
		env = append(env, "OPENCODE_CONFIG="+p)
	}
	return env, nil
}

// writeCodexCatalog declares the relay's actual model slug instead of relying
// on Codex's unknown-model fallback. Match the pinned Codex ModelsResponse
// schema and keep its generic tool capabilities for the custom provider.
func writeCodexCatalog(path, model string) error {
	catalog := map[string]any{"models": []map[string]any{{
		"slug": model, "display_name": model, "visibility": "list", "supported_in_api": true, "priority": 99,
		"supported_reasoning_levels": []string{}, "shell_type": "unified_exec",
		"default_reasoning_summary": "auto", "support_verbosity": false, "include_apps_usage_instructions": false,
		"context_window": 272000, "max_context_window": 272000,
		"truncation_policy": map[string]any{"mode": "bytes", "limit": 10000}, "experimental_supported_tools": []string{},
		"base_instructions": "You are a coding agent working with the user in a shared workspace. Follow the task instructions, verify your work, and report the result accurately.",
	}}}
	raw, err := json.Marshal(catalog)
	if err != nil {
		return err
	}
	return os.WriteFile(path, raw, 0o600)
}

func agentPrompt(goal, cwd string) string {
	return goal + "\n\n" + workInstructions(cwd)
}

// workInstructions is shared by run mode and the session launch turn.
func workInstructions(cwd string) string {
	return `How to work:
- The project is in ` + cwd + `. You have internet access for installing dependencies and reading documentation. You have no root access; install tools in the project or your home directory.
- Make the change, install what you need, and run the project's tests or the stated acceptance checks yourself.
- Do not push, publish or deploy anything. Sous collects the changed files when you finish.
- Finish with a short summary in the user's language: what you changed, how you verified it, and anything left undone. Never claim a check passed unless you ran it.`
}

// gitBaseline gives the agent a clean git status for the synced files. The
// repository is the Guest's own; the host never reads it.
func gitBaseline(cwd string, env []string) {
	git := func(args ...string) error {
		c := exec.Command("git", args...)
		c.Dir, c.Env = cwd, env
		return c.Run()
	}
	if _, err := os.Stat(filepath.Join(cwd, ".git")); err != nil {
		_ = git("init", "-q")
	}
	_ = git("add", "-A")
	_ = git("-c", "user.name=Sous", "-c", "user.email=sous@local", "commit", "-q", "--allow-empty", "-m", "Sous: project snapshot")
}

type transcript struct {
	mu      sync.Mutex
	current strings.Builder // the message after the last tool call
	last    string
	tools   []string
}

func (t *transcript) update(u acp.Update) {
	t.mu.Lock()
	defer t.mu.Unlock()
	switch u.Kind {
	case "agent_message_chunk":
		t.current.WriteString(u.Text)
	case "tool_call":
		if s := strings.TrimSpace(t.current.String()); s != "" {
			t.last = s
		}
		t.current.Reset()
		if u.Title != "" {
			t.tools = append(t.tools, u.Title)
		}
	}
}

func (t *transcript) summary() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if s := strings.TrimSpace(t.current.String()); s != "" {
		return s
	}
	if t.last != "" {
		return t.last
	}
	if n := len(t.tools); n > 0 {
		tools := t.tools[max(0, n-4):]
		return "助手没有写总结。最后的操作：\n" + strings.Join(tools, "\n")
	}
	return ""
}

func allow(req acp.PermissionRequest) acp.Decision {
	for _, kind := range []string{"allow_always", "allow_once"} {
		for _, o := range req.Options {
			if o.Kind == kind {
				return acp.Decision{OptionID: o.OptionID}
			}
		}
	}
	return acp.Decision{}
}

// fail ends the run with a reason the host shows to the user.
func fail(out io.Writer, reason string) error {
	if r := []rune(reason); len(r) > 600 {
		reason = string(r[:600])
	}
	if err := guestwork.Encode(out, guestwork.Request{Kind: "fail", Summary: reason}); err != nil {
		return err
	}
	return errors.New(reason)
}

func runAgent(in *bufio.Scanner, out io.Writer, initial guestwork.Reply) error {
	a, ok := guestwork.AgentByID(initial.Helper)
	if !ok {
		return errors.New("unknown agent")
	}
	r := initial.Agent
	if err := validRun(a, r); err != nil {
		return fail(out, err.Error())
	}
	if _, err := os.Stat(a.Check); err != nil {
		return fail(out, a.Name+" 还没有安装")
	}
	if r.Source == guestwork.SourceAccount {
		syscall.Umask(0o007) // the account directory is shared by the agent group
	}
	var relayURL, relayToken string
	if r.Source == guestwork.SourceSous {
		r := &relay{in: in, out: out}
		var stop func()
		var err error
		relayURL, relayToken, stop, err = serveRelay(a.Wire, r.roundTrip)
		if err != nil {
			return fail(out, "无法启动模型转发")
		}
		defer stop()
	}
	env, err := agentEnv(a, r, relayURL, relayToken)
	if err != nil {
		return fail(out, "无法准备助手环境")
	}
	gitBaseline(r.Cwd, env)
	ctx, cancel := context.WithTimeout(context.Background(), 55*time.Minute)
	defer cancel()
	var t transcript
	cl, err := acp.Start(ctx, acp.Command{Path: a.ACP[0], Args: a.ACP[1:], Dir: r.Cwd, Env: env, IsolatedEnv: true, Lifetime: ctx}, acp.Callbacks{
		OnUpdate:     func(_ string, u acp.Update) { t.update(u) },
		OnPermission: func(_ context.Context, req acp.PermissionRequest) acp.Decision { return allow(req) },
	})
	if err != nil {
		return fail(out, a.Name+" 没能启动："+err.Error())
	}
	defer cl.Close()
	sess, err := cl.NewSession(ctx, r.Cwd)
	if errors.Is(err, acp.ErrNotLoggedIn) {
		return fail(out, a.Name+" 需要登录：请在设置的「助手」里登录或填写 Key，或改用 Sous 的模型")
	}
	if err != nil {
		return fail(out, a.Name+" 没能开始："+err.Error())
	}
	chooseMode(ctx, cl, a, sess)
	stop, err := cl.Prompt(ctx, sess.ID, agentPrompt(initial.Goal, r.Cwd))
	if errors.Is(err, acp.ErrNotLoggedIn) {
		return fail(out, a.Name+" 需要登录：请在设置的「助手」里登录或填写 Key")
	}
	if err != nil {
		return fail(out, a.Name+" 中途出错："+err.Error())
	}
	text := t.summary()
	if text == "" {
		if stop != "end_turn" {
			return fail(out, fmt.Sprintf("%s 没有完成（%s）", a.Name, stop))
		}
		text = "助手已结束，但没有留下总结。"
	}
	if r := []rune(text); len(r) > 1500 {
		text = string(r[:1500])
	}
	return guestwork.Encode(out, guestwork.Request{Kind: "done", Summary: text})
}

func chooseMode(ctx context.Context, cl *acp.Client, a guestwork.Agent, sess acp.Session) {
	for _, want := range a.Modes {
		if want == sess.CurrentMode {
			break
		}
		found := false
		for _, m := range sess.Modes {
			found = found || m.ID == want
		}
		if found && cl.SetMode(ctx, sess.ID, want) == nil {
			break
		}
	}
}
