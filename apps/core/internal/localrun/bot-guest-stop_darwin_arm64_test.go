//go:build darwin && arm64 && cgo && sous_bot_live_test

package localrun

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	msb "github.com/superradcompany/microsandbox/sdk/go"

	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/eventlog"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
	"github.com/XiaoXianThis/Sous/apps/core/internal/supervisor"
)

func TestBotCodexGuestStopsOffline(t *testing.T) {
	// Use a separate test process from the transport canary: the native
	// runtime caches its backend and does not support changing homes in place.
	if os.Getenv("SOUS_TEST_BOT_CODEX") != "offline-stop" {
		t.Skip("set SOUS_TEST_BOT_CODEX=offline-stop for the isolated cancellation scenario")
	}
	w := prepareBotCodexGuest(t)
	for _, role := range []botchat.Role{botchat.RoleSupervisor, botchat.RoleLead} {
		t.Run(string(role), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
			defer cancel()
			st, err := store.Open(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			g := &observedStopGuest{guest: BotGuest{Workstation: w, BotID: "qualify-stop-" + string(role)}, exited: make(chan error, 1)}
			key := sha256.Sum256([]byte(g.guest.BotID))
			path := journal(filepath.Join(w.Home, fmt.Sprintf("bot-%x", key[:16])))
			var vm string
			err = supervisor.QualifyCodexStop(ctx, eventlog.New(st, event.NewBus()), role, g, func(ctx context.Context) error {
				name, err := os.ReadFile(path)
				if err != nil {
					return fmt.Errorf("read test Guest journal: %w", err)
				}
				vm = string(name)
				if !strings.HasPrefix(vm, namePrefix) || len(vm) != len(namePrefix)+10 || !safeName(vm) {
					return errors.New("invalid test Guest name in the isolated journal")
				}
				if _, err := msb.GetSandbox(ctx, vm); err != nil {
					return fmt.Errorf("find test Guest during stream: %w", err)
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-g.exited:
				// Probe prefers the context cause over this raw transport result.
				if errors.Is(err, ErrCleanupUnconfirmed) {
					t.Fatal(err)
				}
			default:
				t.Fatal("the actual Guest Run has not returned")
			}
			if g.runs.Load() != 1 {
				t.Fatalf("expected one disposable Guest, got %d", g.runs.Load())
			}
			if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("test Guest journal was not cleared: %v", err)
			}
			if _, err := msb.GetSandbox(ctx, vm); !msb.IsKind(err, msb.ErrSandboxNotFound) {
				t.Fatalf("test VM destruction was not confirmed: %v", err)
			}
			t.Log("Hub stop reached the in-flight stream; real Guest destroyed; zero tool calls or published prose; one reservation and one usage record; 0 upstream HTTP requests")
		})
	}
}

type observedStopGuest struct {
	guest  BotGuest
	exited chan error
	runs   atomic.Int32
}

func (g *observedStopGuest) Run(ctx context.Context, withWire func(io.ReadWriter) error) error {
	if g.runs.Add(1) != 1 {
		return errors.New("unexpected second Guest launch")
	}
	err := g.guest.Run(ctx, withWire)
	g.exited <- err
	return err
}
