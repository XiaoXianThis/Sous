package hub

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/autowork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/config"
	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

func TestDesktopAgentProbeRetries(t *testing.T) {
	if nativeAgentDeliveryLock == nil {
		t.Skip("native agent delivery requires Apple Silicon with cgo")
	}
	for _, tc := range []struct {
		name    string
		pass    bool
		timeout bool
	}{
		{name: "timeout keeps P3 closed", timeout: true},
		{name: "failed probe then success", pass: true},
		{name: "exhausted keeps P2 worker"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			write := func(name, body string, mode os.FileMode) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(home, name), []byte(body), mode); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Mkdir(filepath.Join(home, "auto-runtime"), 0o700); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"msb", "libkrunfw.dylib", "image.tar"} {
				write("auto-runtime/"+name, "fixture", 0o600)
			}
			probeTimeout := desktopAgentFixtureProbeTimeout
			if tc.timeout {
				probeTimeout = 500 * time.Millisecond
				write("block-probe", "", 0o600)
			}
			write("runner", fmt.Sprintf(`#!/bin/sh
case "$1" in
  agent-protocol)
    if [ -e block-probe ]; then exec sleep 3600; fi
    printf 'attempt\n' >> attempts
    while [ -e wait-for-retry ] && [ ! -e allow-retry ]; do sleep 0.05; done
    if [ -e allow-retry ]; then
      printf '%%s\n' '{"version":%d}'
    else
      printf '%%s\n' "$HOME/private-fixture-id" >&2
      exit 1
    fi ;;
  ws) [ "$2" = stop ] || exit 2; : > legacy-recovered ;;
  *) exit 2 ;;
esac
`, guestwork.SessionVersion), 0o700)
			logFile, err := os.Create(filepath.Join(home, "hub.log"))
			if err != nil {
				t.Fatal(err)
			}
			defer logFile.Close()
			previous := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(logFile, nil)))
			defer slog.SetDefault(previous)
			ln, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			cfg := config.ForLocalWorkspace(home)
			cfg.LocalDesktopAuth = true
			cfg.Listen = ln.Addr().String()
			cfg.PublicURL = fmt.Sprintf("http://localhost:%d", ln.Addr().(*net.TCPAddr).Port)
			var deps AgentDeps
			h, err := OpenLocalWithAgents(cfg, LocalAgents{
				BotChat: true, BotAgents: true, Default: leadChoice,
				AutoWork: &autowork.Config{Home: home, RuntimeHome: filepath.Join(home, "runtime"), Runner: filepath.Join(home, "runner")},
				Choices: map[string]AgentFactory{leadChoice: func(d AgentDeps) (AgentModule, error) {
					deps = d
					m, err := fixtureModule(leadChoice, "lead-fixture")(d)
					m.BotChat = d.Log.Store.BotChatEnabled()
					return m, err
				}},
				AgentModels: func(string, string) (DesktopAgentModel, bool) { return DesktopAgentModel{}, false },
				AgentProfiles: func(string, string, string) (guestwork.SessionCapabilities, bool) {
					return guestwork.SessionCapabilities{MCP: true, MultiTurn: true, AcceptResponse: true, Cancel: true, FreshRecovery: true}, true
				},
				AgentProbeTimeout: probeTimeout,
			})
			if err != nil {
				t.Fatal(err)
			}
			running := false
			defer func() {
				if !running {
					_ = h.Close()
				}
			}()
			if h.botAgents == nil || !h.botAgents.probePending || h.Store.BotAgentsEnabled() {
				t.Fatal("P3 must be dormant after the initial failure")
			}
			if tc.timeout {
				raw, err := os.ReadFile(logFile.Name())
				if err != nil || !strings.Contains(string(raw), "deadline_exceeded=true") {
					t.Fatalf("expected initial probe timeout: %s (%v)", raw, err)
				}
				return
			}
			ctx, cancel := context.WithTimeout(t.Context(), 4*desktopAgentFixtureProbeTimeout)
			defer cancel()
			h.botAgents.retryDelays = [3]time.Duration{}
			if _, err := h.Log.Append(ctx, event.New(event.ProjectPut, event.ActorUser, "", event.ProjectPayload{ProjectID: "fixture", Name: "Fixture"})); err != nil {
				t.Fatal(err)
			}
			bot, err := h.Store.BotForProject(ctx, "fixture")
			if err != nil {
				t.Fatal(err)
			}
			grant, err := h.Auth.DesktopGrant(true)
			if err != nil {
				t.Fatal(err)
			}
			call := func(method, path, body string, cookies []*http.Cookie, status int) *http.Response {
				t.Helper()
				req := httptest.NewRequest(method, cfg.PublicURL+path, strings.NewReader(body)).WithContext(ctx)
				req.RemoteAddr = "127.0.0.1:12345"
				req.Header.Set("Origin", cfg.PublicURL)
				req.Header.Set("Content-Type", "application/json")
				for _, c := range cookies {
					req.AddCookie(c)
				}
				w := httptest.NewRecorder()
				h.HTTP.ServeHTTP(w, req)
				if w.Code != status {
					t.Fatalf("%s %s = %d, want %d: %s", method, path, w.Code, status, w.Body)
				}
				return w.Result()
			}
			cookies := call("POST", "/api/v1/auth/desktop", fmt.Sprintf(`{"grant":%q}`, grant), nil, 200).Cookies()
			call("GET", "/api/v1/quota-pools", "", cookies, 404)
			if specs, err := deps.AgentTools.Specs(ctx, bot, botchat.ModeChat); err != nil || len(specs) != 0 {
				t.Fatalf("dormant P3 published tools: %v (%v)", specs, err)
			}
			if tc.pass {
				write("wait-for-retry", "", 0o600)
			}
			h.Started = make(chan struct{})
			done := make(chan error, 1)
			running = true
			go func() { done <- h.RunOn(ctx, ln) }()
			defer func() {
				cancel()
				if err := <-done; err != nil {
					t.Error(err)
				}
			}()
			select {
			case <-h.Started:
			case <-ctx.Done():
				t.Fatal("Hub did not start")
			}
			if tc.pass {
				req := &http.Request{Header: http.Header{"Origin": {cfg.PublicURL}}}
				for _, c := range cookies {
					req.AddCookie(c)
				}
				ws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(cfg.PublicURL, "http")+"/ws?since=0", &websocket.DialOptions{HTTPHeader: req.Header})
				if err != nil {
					t.Fatal(err)
				}
				defer ws.CloseNow()
				call("GET", "/api/v1/quota-pools", "", cookies, 404)
				write("allow-retry", "", 0o600)
				for {
					var frame event.Event
					if err := wsjson.Read(ctx, ws, &frame); err != nil {
						t.Fatalf("no team invalidation after activation: %v", err)
					}
					var team event.BotTeamChangedPayload
					if frame.Type == event.BotTeamChanged && frame.Decode(&team) == nil && team.BotID == bot.ID && team.Reason == "state" {
						break
					}
				}
				call("GET", "/api/v1/quota-pools", "", cookies, 200)
				select {
				case <-h.botAgents.startupFenced:
				case <-ctx.Done():
					t.Fatal("P3 scheduler did not start")
				}
				if specs, err := deps.AgentTools.Specs(ctx, bot, botchat.ModeChat); err != nil || len(specs) == 0 {
					t.Fatalf("activated P3 did not publish tools: %v (%v)", specs, err)
				}
			} else {
				tick := time.NewTicker(20 * time.Millisecond)
				defer tick.Stop()
				for {
					if _, err := os.Stat(filepath.Join(home, "legacy-recovered")); err == nil {
						break
					}
					select {
					case <-tick.C:
					case <-ctx.Done():
						t.Fatal("P2 worker did not start after retry exhaustion")
					}
				}
				call("GET", "/api/v1/quota-pools", "", cookies, 404)
				raw, err := os.ReadFile(logFile.Name())
				if err != nil {
					t.Fatal(err)
				}
				text := string(raw)
				if strings.Count(text, "protocol retries exhausted") != 1 ||
					strings.Contains(text, home) || strings.Contains(text, "private-fixture-id") {
					t.Fatalf("unexpected probe diagnostics: %s", text)
				}
			}
			raw, err := os.ReadFile(filepath.Join(home, "attempts"))
			want := 4
			if tc.pass {
				want = 2
			}
			if err != nil || strings.Count(string(raw), "attempt\n") != want || h.Store.BotAgentsEnabled() != tc.pass {
				t.Fatalf("probe attempts = %q (%v), P3 enabled = %t", raw, err, h.Store.BotAgentsEnabled())
			}
		})
	}
}
