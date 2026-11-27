//go:build darwin && arm64 && cgo && sous_bot_live_test

package localrun

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"

	msb "github.com/superradcompany/microsandbox/sdk/go"

	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/eventlog"
	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
	"github.com/XiaoXianThis/Sous/apps/core/internal/supervisor"
)

func TestBotCodexGuestPreserves429Offline(t *testing.T) {
	if os.Getenv("SOUS_TEST_BOT_CODEX") != "offline-rate-limit" {
		t.Skip("set SOUS_TEST_BOT_CODEX=offline-rate-limit for the real Guest with loopback 429")
	}
	w := prepareBotCodexGuest(t)
	// Keep cold image verification/import out of the shortened Guest lifetime.
	if err := w.runtimeEnv(); err != nil {
		t.Fatal(err)
	}
	setup, stopSetup := context.WithTimeout(t.Context(), 2*time.Minute)
	err := importHelperImage(setup, w.Home, w.ImageArchive)
	stopSetup()
	if err != nil {
		t.Fatal(err)
	}
	for _, role := range []botchat.Role{botchat.RoleSupervisor, botchat.RoleLead} {
		t.Run(string(role), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			var requests, rateLimits atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				if r.Method != http.MethodPost || r.URL.Path != "/v1/responses" {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				rateLimits.Add(1)
				w.Header().Set("Retry-After", "600")
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = io.WriteString(w, `{"error":{"type":"rate_limit_error","message":"synthetic loopback rate limit"}}`)
			}))
			defer upstream.Close()
			tr := &http.Transport{} // no environment proxy
			defer tr.CloseIdleConnections()
			p, err := provider.New(provider.Config{Name: "offline-429", Kind: "openai-responses", BaseURL: upstream.URL + "/v1", APIKey: "loopback-fixture",
				Client: &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}})
			if err != nil {
				t.Fatal(err)
			}
			st, err := store.Open(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			g := &shortRateLimitGuest{guest: newReplayGuest(w, string(role)+"-rate-limit")}
			if err := supervisor.QualifyCodexRateLimit(ctx, eventlog.New(st, event.NewBus()), role, g, p); err != nil {
				t.Fatalf("%v; loopback=%d 429s=%d Guest deadline=%t Guest error=%v", err, requests.Load(), rateLimits.Load(), g.expired, g.guest.runErr)
			}
			if g.runs != 1 || !g.expired || ctx.Err() != nil || errors.Is(g.guest.runErr, ErrCleanupUnconfirmed) {
				t.Fatalf("expected only the test Guest to reach its deadline and clean up: runs=%d expired=%t guest=%v Hub=%v", g.runs, g.expired, g.guest.runErr, ctx.Err())
			}
			if requests.Load() != 1 || rateLimits.Load() != 1 {
				t.Fatalf("expected one loopback request and one 429, got %d/%d", requests.Load(), rateLimits.Load())
			}
			if _, err := os.Lstat(g.guest.journal); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("test Guest journal was not cleared: %v", err)
			}
			if _, err := msb.GetSandbox(ctx, g.guest.name); !msb.IsKind(err, msb.ErrSandboxNotFound) {
				t.Fatalf("test VM destruction was not confirmed: %v", err)
			}
			t.Log("1 loopback 429, 1 reservation, 1 usage entry; original 429 retained, 0 retries, not exhausted; Guest destroyed; 0 real upstream HTTP requests")
		})
	}
}

type shortRateLimitGuest struct {
	guest   *replayGuest
	runs    int
	expired bool
}

func (g *shortRateLimitGuest) Run(ctx context.Context, use func(io.ReadWriter) error) error {
	g.runs++
	// The real BotGuest inherits this earlier deadline. The Hub/driver parent
	// stays live, and neither production Guest timeout nor VM TTL is changed.
	guestCtx, stop := context.WithTimeout(ctx, 15*time.Second)
	defer stop()
	err := g.guest.Run(guestCtx, use)
	g.expired = errors.Is(guestCtx.Err(), context.DeadlineExceeded)
	return err
}
