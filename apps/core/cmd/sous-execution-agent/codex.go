package main

// Codex mode: run the Codex CLI inside the Guest against a loopback model
// endpoint. Every model request the CLI makes is relayed, as one frame, to
// the host over this process's stdin/stdout, and the host answers with the
// user's chosen model. No key, no upstream address and no host capability
// is ever inside the Guest. Codex's own sandbox and approvals are off: the
// disposable VM is the boundary.

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
)

const (
	shimAddr  = "127.0.0.1:18080"
	codexHome = "/home/helper/.codex-sous"
)

type relay struct {
	mu    sync.Mutex
	in    *bufio.Scanner
	out   io.Writer
	count int
}

func (r *relay) roundTrip(path string, body []byte) (*guestwork.HTTPReply, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.count++
	if r.count > guestwork.MaxHTTPRequests {
		return nil, errors.New("model request budget exhausted")
	}
	if err := guestwork.Encode(r.out, guestwork.Request{Kind: "http", Path: path, Body: string(body)}); err != nil {
		return nil, err
	}
	reply, err := next(r.in)
	if err != nil || reply.HTTP == nil || reply.Message != nil || reply.Goal != "" {
		return nil, errors.New("invalid relay reply")
	}
	return reply.HTTP, nil
}

func (r *relay) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if req.Method == http.MethodGet && req.URL.Path == "/v1/models" {
		resp, err := r.roundTrip("/v1/models", nil)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", resp.Type)
		w.WriteHeader(resp.Status)
		io.WriteString(w, resp.Body)
		return
	}
	if req.Method != http.MethodPost || !guestwork.HTTPPath(req.URL.Path) {
		http.NotFound(w, req)
		return
	}
	body, err := io.ReadAll(io.LimitReader(req.Body, guestwork.MaxFrame/2))
	if err != nil || len(body) >= guestwork.MaxFrame/2 {
		http.Error(w, "request too large", http.StatusRequestEntityTooLarge)
		return
	}
	resp, err := r.roundTrip(req.URL.Path, body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", resp.Type)
	w.WriteHeader(resp.Status)
	io.WriteString(w, resp.Body)
}

func codexConfig() string {
	return `model = "gpt-5.1-codex"
model_provider = "sous"
approval_policy = "never"
sandbox_mode = "danger-full-access"
check_for_update_on_startup = false

[model_providers.sous]
name = "Sous"
base_url = "http://` + shimAddr + `/v1"
wire_api = "responses"
env_key = "SOUS_RELAY_TOKEN"
request_max_retries = 2
stream_max_retries = 2
stream_idle_timeout_ms = 600000

[shell_environment_policy]
inherit = "core"
`
}

func gitBaseline() {
	if _, err := os.Stat(filepath.Join(guestwork.Workspace, ".git")); err == nil {
		return
	}
	for _, args := range [][]string{{"init", "-q"}, {"add", "-A"}, {"commit", "-q", "--allow-empty", "-m", "Sous: project snapshot"}} {
		c := exec.Command("git", args...)
		c.Dir = guestwork.Workspace
		c.Env = helperEnv()
		_ = c.Run()
	}
}

func helperEnv() []string {
	return []string{"PATH=/usr/local/bin:/usr/bin:/bin:/usr/local/sbin:/usr/sbin:/sbin", "HOME=/home/helper", "LANG=C.UTF-8", "CODEX_HOME=" + codexHome, "SOUS_RELAY_TOKEN=guest-local", "CI=1", "NO_COLOR=1"}
}

func codexPrompt(goal string) string {
	return goal + `

How to work:
- The project is in /workspace (a git repository whose first commit is the original snapshot). You have full internet access for installing dependencies and reading documentation.
- Make the change, install what you need, and run the project's tests or the stated acceptance checks yourself.
- Commit your finished work in /workspace with a clear message (git add -A && git commit). Do not push anywhere.
- Finish with a short summary in the user's language: what you changed, how you verified it, and anything left undone. Never claim a check passed unless you ran it.`
}

// lastAgentMessage returns the last agent message in Codex's JSON log, or
// a short account of the last commands when there is none.
func lastAgentMessage(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	var msg string
	var commands []string
	for _, line := range strings.Split(string(b), "\n") {
		var ev struct {
			Type string `json:"type"`
			Item struct {
				Type     string `json:"type"`
				Text     string `json:"text"`
				Command  string `json:"command"`
				ExitCode *int   `json:"exit_code"`
			} `json:"item"`
		}
		if json.Unmarshal([]byte(line), &ev) != nil || ev.Type != "item.completed" {
			continue
		}
		switch ev.Item.Type {
		case "agent_message":
			msg = ev.Item.Text
		case "command_execution":
			msg = "" // a message before more work is not a summary
			if ev.Item.ExitCode != nil {
				commands = append(commands, fmt.Sprintf("`%s` → %d", clipText(ev.Item.Command, 120), *ev.Item.ExitCode))
			}
		}
	}
	if len(commands) > 0 {
		if len(commands) > 4 {
			commands = commands[len(commands)-4:]
		}
		msg = strings.TrimSpace(msg + "\n\n助手没有写总结。最后执行的命令：\n" + strings.Join(commands, "\n"))
	}
	return msg
}

func clipText(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

func runCodex(in *bufio.Scanner, out io.Writer, goal string) error {
	r := &relay{in: in, out: out}
	ln, err := net.Listen("tcp", shimAddr)
	if err != nil {
		return err
	}
	srv := &http.Server{Handler: r, ReadHeaderTimeout: 10 * time.Second}
	go srv.Serve(ln)
	defer srv.Close()
	if err := os.MkdirAll(codexHome, 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(codexHome, "config.toml"), []byte(codexConfig()), 0o600); err != nil {
		return err
	}
	gitBaseline()
	last := filepath.Join(codexHome, "last-message.txt")
	logf, err := os.OpenFile("/tmp/sous-helper.log", os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	defer logf.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 55*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "codex", "exec", "--json", "--skip-git-repo-check", "--dangerously-bypass-approvals-and-sandbox", "-C", guestwork.Workspace, "--output-last-message", last, codexPrompt(goal))
	cmd.Dir = guestwork.Workspace
	cmd.Env = helperEnv()
	cmd.Stdout, cmd.Stderr = logf, logf
	cmd.WaitDelay = 5 * time.Second
	runErr := cmd.Run()
	summary, _ := os.ReadFile(last)
	text := strings.TrimSpace(strings.ToValidUTF8(string(summary), "?"))
	if text == "" {
		text = lastAgentMessage("/tmp/sous-helper.log")
	}
	if text == "" {
		if runErr != nil {
			return fmt.Errorf("helper did not finish: %v", runErr)
		}
		text = "助手已结束，但没有留下总结。"
	}
	if r := []rune(text); len(r) > 1500 {
		text = string(r[:1500])
	}
	// Leave the helper's commits as plain files for the host to collect.
	return guestwork.Encode(out, guestwork.Request{Kind: "done", Summary: text})
}
