//go:build darwin && arm64 && cgo && sous_bot_live_test

package localrun

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	msb "github.com/superradcompany/microsandbox/sdk/go"

	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/eventlog"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
	"github.com/XiaoXianThis/Sous/apps/core/internal/supervisor"
)

func TestBotCodexGuestStaysSilentOffline(t *testing.T) {
	if os.Getenv("SOUS_TEST_BOT_CODEX") != "offline-silence" {
		t.Skip("set SOUS_TEST_BOT_CODEX=offline-silence to run the real Guest silence fixture")
	}
	w := prepareBotCodexGuest(t)
	for _, role := range []botchat.Role{botchat.RoleSupervisor, botchat.RoleLead} {
		t.Run(string(role), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
			defer cancel()
			g := newReplayGuest(w, string(role)+"-silence")
			obs, err := supervisor.QualifyCodexSilence(ctx, guestAcceptanceLog(t), role, g)
			if err != nil {
				t.Errorf("silence acceptance: %v", err)
			}
			checkAcceptanceGuestCleanup(t, ctx, g)
			t.Logf("CLI Responses requests reaching the Hub: %d; fenced follow-ups: %d; driver error: %v; 0 real upstream requests", obs.Responses, obs.Fenced, obs.DriverErr)
		})
	}
}

func TestBotCodexGuestSettlesCollaborationOffline(t *testing.T) {
	if os.Getenv("SOUS_TEST_BOT_CODEX") != "offline-collaboration" {
		t.Skip("set SOUS_TEST_BOT_CODEX=offline-collaboration to run the real lead Guest peer collaboration fixture")
	}
	w := prepareBotCodexGuest(t)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	g := newReplayGuest(w, "lead-collaboration")
	if err := supervisor.QualifyCodexCollaboration(ctx, guestAcceptanceLog(t), g); err != nil {
		t.Errorf("collaboration acceptance: %v", err)
	}
	checkAcceptanceGuestCleanup(t, ctx, g)
}

func guestAcceptanceLog(t *testing.T) *eventlog.Log {
	t.Helper()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return eventlog.New(st, event.NewBus())
}

func checkAcceptanceGuestCleanup(t *testing.T, ctx context.Context, g *replayGuest) {
	t.Helper()
	if g.name == "" || errors.Is(g.runErr, ErrCleanupUnconfirmed) {
		t.Fatalf("the isolated Guest did not reach the wire or cleanup was unconfirmed: %v", g.runErr)
	}
	if _, err := os.Lstat(g.journal); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("test Guest journal was not cleared: %v", err)
	}
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if _, err := msb.GetSandbox(cleanup, g.name); !msb.IsKind(err, msb.ErrSandboxNotFound) {
		t.Errorf("test VM destruction was not confirmed: %v", err)
	}
}
