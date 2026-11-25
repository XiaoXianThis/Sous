package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/autowork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/localrun"
)

func TestAgentProfileRequiresExactSupportedSousBuild(t *testing.T) {
	a, ok := guestwork.AgentByID(guestwork.HelperCodex)
	if !ok {
		t.Fatal("missing fixture helper")
	}
	caps := guestwork.SessionCapabilities{MCP: true, MultiTurn: true, Cancel: true, AcceptResponse: true, FreshRecovery: true}
	accountOnly := func(_, _, source string) (guestwork.SessionCapabilities, bool) {
		return caps, source == guestwork.SourceAccount
	}
	if hasAgentProfile(accountOnly) {
		t.Fatal("account credentials cannot be admitted by the desktop runner")
	}
	fixture := func(_, _, _ string) (guestwork.SessionCapabilities, bool) { return caps, true }
	if _, ok := qualifiedAgentProfile(fixture, a.ID, a.Version); !ok {
		t.Fatal("qualified exact build was rejected")
	}
	for _, tc := range []struct{ helper, version string }{{a.ID, a.Version + "-different"}, {guestwork.HelperLite, a.Version}} {
		if _, ok := qualifiedAgentProfile(fixture, tc.helper, tc.version); ok {
			t.Fatalf("unqualified build accepted: %+v", tc)
		}
	}
}

func TestAgentRunnerProtocolDeadline(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses a shell runner")
	}
	home := t.TempDir()
	runner := filepath.Join(home, "runner")
	script := fmt.Sprintf(`#!/bin/sh
[ "$1" = agent-protocol ] || exit 2
[ -f ready ] || exec sleep 60
printf '%%s\n' '{"version":%d}'
`, guestwork.SessionVersion)
	if err := os.WriteFile(runner, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	r := agentRunner{cfg: autowork.Config{Home: home, Runner: runner}}
	if err := r.checkProtocol(t.Context(), 100*time.Millisecond); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("missing attestation: got %v, want deadline exceeded", err)
	}
	if err := os.WriteFile(filepath.Join(home, "ready"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := r.checkProtocol(t.Context(), 10*time.Second); err != nil {
		t.Fatalf("valid attestation rejected: %v", err)
	}
}

func TestAgentRunnerReceiptUsesExactHostSchema(t *testing.T) {
	p := agentRunnerProcess{out: t.TempDir()}
	baseline := localrun.AgentCopyBaseline{PhysicalKey: "copy", TargetRef: "refs/heads/main", BaseOID: "oid", ManifestDigest: "digest"}
	write := func(name string, raw []byte) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(p.out, name), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := json.Marshal(baseline)
	if err != nil {
		t.Fatal(err)
	}
	write("copy-ready.json", raw)
	var got agentBaselineReceipt
	if err := p.receipt("copy-ready.json", &got); err != nil || localrun.AgentCopyBaseline(got) != baseline {
		t.Fatalf("could not read host baseline: %+v %v", got, err)
	}
	write("copy-ready.json", []byte(`{"PhysicalKey":"first","PhysicalKey":"second"}`))
	if err := p.receipt("copy-ready.json", &got); err == nil {
		t.Fatal("duplicate receipt pin accepted")
	}
	write("copy-ready.json", []byte(`{"physicalKey":"alias"}`))
	if err := p.receipt("copy-ready.json", &got); err == nil {
		t.Fatal("receipt alias accepted")
	}
}

func TestAgentRunnerStartFrameHasNoCredentialEnvironment(t *testing.T) {
	ctx := t.Context()
	a, b := net.Pipe()
	p := agentRunnerProcess{peer: guestwork.NewOrderedParentSessionPeer(a, a, func() { _ = a.Close() })}
	guest := guestwork.NewSessionPeer(guestwork.GuestSide, b, b, func() { _ = b.Close() })
	defer p.peer.Close()
	defer guest.Close()
	checked := make(chan error, 1)
	go func() {
		f, err := guest.Receive(ctx)
		if err != nil {
			checked <- err
			return
		}
		var start guestwork.StartSession
		if err := f.Decode(&start); err != nil {
			checked <- err
			return
		}
		if f.Type != guestwork.SessionStart || start.Helper != "codex" || start.Version != "fixture-version" || start.LoadSessionID != "" ||
			start.Run.Source != guestwork.SourceSous || start.Run.Model != "fixture-model" || len(start.Run.Env) != 0 || start.Run.Cwd != "" || start.Run.Home != "" {
			checked <- errors.New("incorrect session_start binding")
			guest.Close()
			return
		}
		checked <- guest.Reply(f.ID, guestwork.SessionReady, guestwork.ReadySession{SessionID: "fixture-session"})
	}()
	called := false
	ready, err := p.open(ctx, "codex", "fixture-version", "fixture-model", "", func(send func() error) error {
		called = true
		return send()
	})
	if guestErr := <-checked; guestErr != nil {
		t.Fatal(guestErr)
	}
	if err != nil || !called || ready.SessionID != "fixture-session" {
		t.Fatalf("ready frame: %+v, authorized=%v, err=%v", ready, called, err)
	}
}
