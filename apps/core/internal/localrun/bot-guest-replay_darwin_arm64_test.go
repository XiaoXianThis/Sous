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
	"testing"
	"time"

	msb "github.com/superradcompany/microsandbox/sdk/go"

	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/supervisor"
)

func TestBotCodexGuestReplaysCommittedReplyOffline(t *testing.T) {
	if os.Getenv("SOUS_TEST_BOT_CODEX") != "offline-replay" {
		t.Skip("set SOUS_TEST_BOT_CODEX=offline-replay to test the real Guest receipt-loss window")
	}
	w := prepareBotCodexGuest(t)
	for _, role := range []botchat.Role{botchat.RoleSupervisor, botchat.RoleLead} {
		t.Run(string(role), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
			defer cancel()
			first := newReplayGuest(w, string(role)+"-before-receipt")
			second := newReplayGuest(w, string(role)+"-after-reopen")
			path := filepath.Join(t.TempDir(), "hub.sqlite")
			if err := supervisor.QualifyCodexReplay(ctx, path, role, first, second, first.destroyBeforeReceipt); err != nil {
				t.Fatal(err)
			}
			if first.name == "" || second.name == "" || first.name == second.name {
				t.Fatal("replay did not use two distinct real Guests")
			}
			for _, g := range []*replayGuest{first, second} {
				if errors.Is(g.runErr, ErrCleanupUnconfirmed) {
					t.Fatal(g.runErr)
				}
				if _, err := os.Lstat(g.journal); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("test Guest journal was not cleared: %v", err)
				}
				if _, err := msb.GetSandbox(ctx, g.name); !msb.IsKind(err, msb.ErrSandboxNotFound) {
					t.Fatalf("test VM still exists or cannot be checked: %v", err)
				}
			}
			t.Log("force-destroyed the first real Guest after commit and before receipt; reopened the disk Hub; a fresh Guest reused the original claim and receipt; one linked reply; 0 upstream HTTP requests")
		})
	}
}

type replayGuest struct {
	guest   BotGuest
	journal string
	name    string
	readErr chan error
	runErr  error
}

func newReplayGuest(w Workstation, id string) *replayGuest {
	key := sha256.Sum256([]byte(id))
	return &replayGuest{guest: BotGuest{Workstation: w, BotID: id},
		journal: journal(filepath.Join(w.Home, fmt.Sprintf("bot-%x", key[:16]))), readErr: make(chan error, 1)}
}

func (g *replayGuest) Run(ctx context.Context, withWire func(io.ReadWriter) error) error {
	g.runErr = g.guest.Run(ctx, func(w io.ReadWriter) error {
		name, err := os.ReadFile(g.journal)
		if err != nil {
			return fmt.Errorf("read test Guest journal: %w", err)
		}
		if s := string(name); strings.HasPrefix(s, namePrefix) && len(s) == len(namePrefix)+10 && safeName(s) {
			g.name = s
		} else {
			return errors.New("invalid VM name in the isolated test Guest journal")
		}
		return withWire(readErrorWire{w, g.readErr})
	})
	return g.runErr
}

func (g *replayGuest) destroyBeforeReceipt(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	// The name can only come from this Guest's own journal under the fresh
	// test runtime. Never enumerate or act on any other VM or process.
	if os.Getenv("MSB_HOME") != g.guest.Workstation.Home || g.name == "" {
		return errors.New("cannot prove ownership of the test VM")
	}
	select {
	case err := <-g.readErr:
		return fmt.Errorf("the real Guest wire closed before force destruction: %w", err)
	default:
	}
	box, err := msb.GetSandbox(ctx, g.name)
	if err != nil {
		return fmt.Errorf("find owned test VM at the commit barrier: %w", err)
	}
	if err := box.Destroy(ctx, msb.WithDestroyForce()); err != nil {
		return fmt.Errorf("force-destroy owned test VM: %w", err)
	}
	if _, err := msb.GetSandbox(ctx, g.name); !msb.IsKind(err, msb.ErrSandboxNotFound) {
		return fmt.Errorf("could not prove absence of the first VM before releasing its receipt: %v", err)
	}
	select {
	case <-g.readErr:
		return nil // real pipe broke while the Hub was still running
	case <-ctx.Done():
		return fmt.Errorf("Guest wire did not break before Hub shutdown: %w", ctx.Err())
	}
}

type readErrorWire struct {
	io.ReadWriter
	err chan<- error
}

func (w readErrorWire) Read(p []byte) (int, error) {
	n, err := w.ReadWriter.Read(p)
	if err != nil {
		select {
		case w.err <- err:
		default:
		}
	}
	return n, err
}
