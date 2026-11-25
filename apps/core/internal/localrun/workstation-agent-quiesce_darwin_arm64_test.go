//go:build cgo && darwin && arm64

package localrun

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
)

func TestLiveAgentQuiesceKernel(t *testing.T) {
	if os.Getenv("SOUS_TEST_WORKSTATION") != "1" || os.Getenv("SOUS_TEST_QUOTA_DRIVER") == "" {
		t.Skip("requires pinned Apple Silicon workstation and offline quota driver")
	}
	spec := agentCopyTestRepo(t)
	home, err := os.MkdirTemp("/private/tmp", "sous-quiesce-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(home) })
	w := Workstation{Home: home, RuntimePath: os.Getenv("MSB_PATH"), FirmwarePath: os.Getenv("MSB_LIBKRUNFW_PATH"),
		ImageArchive: os.Getenv("SOUS_TEST_HELPER_IMAGE"), Projects: filepath.Join(spec.Home, "projects"), Driver: os.Getenv("SOUS_TEST_QUOTA_DRIVER")}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = w.Stop(cleanup)
	})
	x, err := w.OpenAgentWorkspace(ctx, spec, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = x.Drain(cleanup)
		x.Release()
	})
	b := AgentQuotaBinding{TaskID: "task", AgentID: spec.Agent, LeaseID: "one", RuntimeEpoch: 2, SessionIncarnation: 3}
	if err := x.EnableAgentQuota(ctx, b); err != nil {
		t.Fatal(err)
	}
	parent, runner := net.Pipe()
	peer := guestwork.NewSessionPeer(guestwork.ParentSide, parent, parent, func() { _ = parent.Close() })
	defer peer.Close()
	drive := make(chan error, 1)
	go func() { defer close(drive); drive <- x.Drive(ctx, runner, runner) }()
	quotaParent, quotaRunner := net.Pipe()
	defer quotaParent.Close()
	served := make(chan error, 1)
	go func() { defer close(served); served <- x.ServeAgentQuota(ctx, quotaRunner) }()
	defer func() { cancel(); <-drive; <-served }()
	deadline, _ := ctx.Deadline()
	_ = quotaParent.SetDeadline(deadline)
	control := func(req AgentQuotaRequest) (out AgentQuotaReply) {
		t.Helper()
		req.Version = AgentQuotaProtocol
		if err := json.NewEncoder(quotaParent).Encode(req); err != nil {
			t.Fatal(err)
		}
		if err := json.NewDecoder(quotaParent).Decode(&out); err != nil {
			t.Fatal(err)
		}
		if out.Version != AgentQuotaProtocol {
			t.Fatalf("wrong host protocol: %+v", out)
		}
		return out
	}
	begin := func(kind guestwork.FrameType, payload, reply any) {
		t.Helper()
		call, err := peer.Begin(kind, payload)
		if err != nil {
			t.Fatal(err)
		}
		if err := call.Wait(ctx, reply); err != nil {
			t.Fatalf("%s: %v", kind, err)
		}
	}
	var ready guestwork.ReadySession
	begin(guestwork.SessionStart, guestwork.StartSession{Helper: "fixture-quota", Version: "offline", Run: guestwork.AgentRun{Source: guestwork.SourceSous}}, &ready)
	if ready.SessionID != "fixture-quota-session" {
		t.Fatalf("session did not start: %+v", ready)
	}
	prompt := func() (acp, count, child int) {
		t.Helper()
		var turn guestwork.TurnOutput
		begin(guestwork.Prompt, guestwork.PromptInput{Text: "run a tool"}, &turn)
		if _, err := fmt.Sscan(turn.Summary, &acp, &count, &child); err != nil || turn.Evidence != "acp_response" || acp <= 0 || child <= 0 {
			t.Fatalf("invalid probe turn: %+v (%v)", turn, err)
		}
		return
	}
	guest := func(user, script string) {
		t.Helper()
		if code, out, err := x.s.Run(ctx, user, x.cwd, nil, "set -eu\n"+script, nil); code != 0 || err != nil {
			t.Fatalf("Guest assertion as %s: %d %v %s", user, code, err, out)
		}
	}
	quiesce := func() AgentQuotaReceipt {
		t.Helper()
		out := control(AgentQuotaRequest{Action: "quiesce", Binding: &b})
		if out.Code != "" || out.Receipt == nil || out.Receipt.AgentQuotaBinding != b || out.Receipt.ID == "" {
			t.Fatalf("no matching quota receipt: %+v", out)
		}
		return *out.Receipt
	}
	cont := func(r AgentQuotaReceipt, lease, code string) {
		t.Helper()
		got := control(AgentQuotaRequest{Action: "continue", Receipt: &r, NextLeaseID: lease})
		if got.Code != code || got.Receipt != nil {
			t.Fatalf("continue = %+v, want %q", got, code)
		}
		if code == "" {
			b.LeaseID = lease
		}
	}
	acp, turn, child := prompt()
	guest("root", fmt.Sprintf("kill -0 %d; kill -0 %d", acp, child))
	first := quiesce()
	guest("root", fmt.Sprintf("kill -0 %d; ! ps -o stat= -p %d | grep -Eq '^[^Z[:space:]]'", acp, child))
	guest(x.user, `if touch "$PWD/denied"; then exit 1; fi; test "$(cat "$PWD/quota-progress")" = 1`)
	wrong := first
	wrong.Seq++
	cont(wrong, "two", "quota_stale_receipt")
	cont(first, "two", "")
	acp2, turn2, _ := prompt()
	if acp2 != acp || turn2 != turn+1 {
		t.Fatalf("continuation recreated the ACP process: %d/%d -> %d/%d", acp, turn, acp2, turn2)
	}
	guest(x.user, `test "$(cat "$PWD/quota-progress")" = 2`)
	second := quiesce()
	if second.Seq <= first.Seq || second.ID == first.ID {
		t.Fatalf("non-monotonic receipt: %v -> %v", first, second)
	}
	cont(first, "three", "quota_stale_receipt")
	cont(second, "three", "")
	// A process outside the admitted workload cannot be covered by the
	// freezer. Force this failure after the freezer actually took effect.
	guest(x.user, `sleep 600 </dev/null >/dev/null 2>&1 &`)
	out := control(AgentQuotaRequest{Action: "quiesce", Binding: &b})
	if out.Code != "quota_unproven" || out.Receipt != nil {
		t.Fatalf("partial freeze reported success: %+v", out)
	}
	if err := <-served; err == nil || !strings.Contains(err.Error(), "private UID escaped workload scope") {
		t.Fatalf("failed fence did not close its control channel: %v", err)
	}
	cancel()
	if err := <-drive; err == nil {
		t.Fatal("quota failure looked like a clean completed Drive")
	}
	clean, stop := context.WithTimeout(context.Background(), 30*time.Second)
	defer stop()
	if err := x.Drain(clean); err != nil {
		t.Fatalf("terminating drain after partial freeze: %v", err)
	}
	// A root-side prepare that was delayed past a lost runner cannot reopen
	// the drained mount even when no cgroup is left and the VM is still live.
	k := x.quota.kernel.(guestQuotaKernel)
	if _, err := k.run(clean, "prepare", ""); err == nil || !strings.Contains(err.Error(), "quota scope already sealed") {
		t.Fatalf("drained nonce allowed stale kernel admission: %v", err)
	}
}

type quotaKernelFixture struct{ freezes, thaws int }

func (k *quotaKernelFixture) freeze(context.Context, uint32) (string, error) {
	k.freezes++
	return "anchor", nil
}

func (k *quotaKernelFixture) thaw(context.Context, string) error {
	k.thaws++
	return errors.New("unable to thaw")
}

func TestAgentQuotaGateRefusesLiveTurnAndPoisonedContinue(t *testing.T) {
	k := &quotaKernelFixture{}
	b := AgentQuotaBinding{TaskID: "task", AgentID: "agent", LeaseID: "old", RuntimeEpoch: 1, SessionIncarnation: 1}
	q := &agentQuotaState{kernel: k, binding: b, pid: 1, ready: true}
	prompt := []byte(`{"version":1,"type":"prompt","id":2,"payload":{"text":"work"}}`)
	if err := q.ingest(prompt, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	request := AgentQuotaRequest{Version: AgentQuotaProtocol, Action: "quiesce", Binding: &b}
	if got := q.request(t.Context(), request); got.Code != "quota_not_idle" || got.Receipt != nil || k.freezes != 0 {
		t.Fatalf("live prompt reached freezer: %+v", got)
	}
	turn := []byte(`{"version":1,"type":"turn_end","id":2,"payload":{"outcome":"normal_end","evidence":"acp_response"}}`)
	if err := q.emit(turn, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	paused := q.request(t.Context(), request)
	if paused.Code != "" || paused.Receipt == nil {
		t.Fatalf("quiesce = %+v", paused)
	}
	if err := q.ingest(prompt, func() error { t.Fatal("paused prompt forwarded"); return nil }); err == nil {
		t.Fatal("did not refuse paused prompt")
	}
	resume := AgentQuotaRequest{Version: AgentQuotaProtocol, Action: "continue", Receipt: paused.Receipt, NextLeaseID: "new"}
	for range 2 {
		if got := q.request(t.Context(), resume); got.Code != "quota_unproven" || got.Receipt != nil {
			t.Fatalf("uncertain thaw = %+v", got)
		}
	}
	if k.thaws != 1 {
		t.Fatal("thaw was repeated after uncertain effect")
	}
}
