//go:build cgo && darwin && arm64

package localrun

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/ids"
	"golang.org/x/sys/unix"
)

func TestLivePrivateAgentIsolation(t *testing.T) {
	if os.Getenv("SOUS_TEST_WORKSTATION") != "1" {
		t.Skip("requires pinned Apple Silicon workstation fixtures")
	}
	spec := agentCopyTestRepo(t)
	spec.Project, spec.Agent = ids.New(), ids.New()
	runtimeHome, err := os.MkdirTemp("/private/tmp", "sous-p3-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(runtimeHome) })
	w := Workstation{Home: runtimeHome, RuntimePath: os.Getenv("MSB_PATH"), FirmwarePath: os.Getenv("MSB_LIBKRUNFW_PATH"), ImageArchive: os.Getenv("SOUS_TEST_HELPER_IMAGE"), Projects: filepath.Join(spec.Home, "projects"), Driver: os.Getenv("SOUS_TEST_DRIVER")}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = w.Stop(cleanup)
	})
	open := func(spec AgentCopySpec) *AgentWorkspace {
		t.Helper()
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
		return x
	}
	fenceWithoutGrant := func(x *AgentWorkspace) {
		t.Helper()
		retained := x.Copy.spec
		retained.Source, retained.SourceIdentity = "", ""
		for range 2 {
			if err := w.FenceAgentWorkspace(ctx, retained, x.Copy.Baseline()); err != nil {
				t.Fatalf("cannot verify drain from persisted copy pin: %v", err)
			}
		}
	}
	a := open(spec)
	spec.Agent = ids.New()
	b := open(spec) // must not wait on a's project write lease
	guestCheck := func(x *AgentWorkspace, script string) {
		t.Helper()
		code, out, err := x.s.Run(ctx, x.user, x.cwd, nil, "set -eu\n"+script, nil)
		if err != nil || code != 0 {
			t.Fatalf("user %s: %d %v %s", x.user, code, err, out)
		}
	}
	guestCheck(a, `test "$(cat a.txt)" = clean; printf one > a.txt; test ! -r "`+b.cwd+`/a.txt"; test ! -x '`+b.home+`'; (sleep 300 </dev/null >/dev/null 2>&1 & echo $! > "$HOME/pid")`)
	guestCheck(b, `test "$(cat a.txt)" = clean; printf two > a.txt; test ! -r "`+a.cwd+`/a.txt"; (sleep 300 </dev/null >/dev/null 2>&1 & echo $! > "$HOME/pid")`)
	if err = a.Drain(ctx); err != nil {
		t.Fatal(err)
	}
	guestCheck(b, `kill -0 "$(cat "$HOME/pid")"; test "$(cat a.txt)" = two`)
	if code, out, err := b.s.Run(ctx, "root", "/", nil, `p=$(cat '`+a.home+`/pid'); ! ps -o stat= -p "$p" | grep -Eq '^[^Z[:space:]]'`, nil); err != nil || code != 0 {
		t.Fatalf("cancel did not drain first UID: %d %v %s", code, err, out)
	}
	a.Release()
	fenceWithoutGrant(a)
	spec.Agent, spec.Mode = "roone", AgentCopyReadOnly
	r := open(spec)
	spec.Agent = "rotwo"
	r2 := open(spec)
	if r.Copy.readOnly != r2.Copy.readOnly {
		t.Fatal("readers did not share a fixed read-only version")
	}
	for _, x := range []*AgentWorkspace{r, r2} {
		guestCheck(x, `test "$(cat a.txt)" = clean; ! (printf denied > a.txt); ! (touch injected); ! test -x /sous/readonly; touch "$HOME/private"`)
	}
	if os.Getenv("SOUS_TEST_P3_HANDSHAKE") == "1" {
		guestCheck(r, `(sleep 300 </dev/null >/dev/null 2>&1 & echo $! > "$HOME/pid")`)
		parent, runner := net.Pipe()
		peer := guestwork.NewSessionPeer(guestwork.ParentSide, parent, parent, func() { _ = parent.Close() })
		defer peer.Close()
		ended := make(chan error, 1)
		go func() { ended <- r.Drive(ctx, runner, runner) }()
		call, err := peer.Begin(guestwork.SessionStart, guestwork.StartSession{
			Helper: "fixture-unsupported", Version: "not-qualified", Run: guestwork.AgentRun{Source: guestwork.SourceSous},
		})
		if err != nil {
			t.Fatal(err)
		}
		var ready guestwork.ReadySession
		if err = call.Wait(ctx, &ready); err != nil || ready.Code != "unsupported_profile" || ready.SessionID != "" {
			t.Fatalf("Guest --session did not fail closed: %+v (%v)", ready, err)
		}
		select {
		case err = <-ended:
			if err == nil || r.drained {
				t.Fatal("driver refusal proved a clean exit or a UID drain")
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		if err := r.Drain(ctx); err != nil {
			t.Fatal(err)
		}
		r.Release()
		fenceWithoutGrant(r)
		if code, out, err := b.s.Run(ctx, "root", "/", nil, `p=$(cat '`+r.home+`/pid'); ! ps -o stat= -p "$p" | grep -Eq '^[^Z[:space:]]'`, nil); err != nil || code != 0 {
			t.Fatalf("Drive error did not drain the whole UID: %d %v %s", code, err, out)
		}
	}
	if relay := os.Getenv("SOUS_TEST_RELAY_DRIVER"); relay != "" {
		// Use D's unchanged Linux test binary inside this VM under both
		// registered private UIDs, with offline local-loopback brokers.
		in, err := os.Open(relay)
		if err != nil {
			t.Fatal(err)
		}
		defer in.Close()
		const probe = "/opt/sous/driver/relay-probe"
		out, err := b.s.Box.FS().WriteStream(ctx, probe)
		if err != nil {
			t.Fatal(err)
		}
		_, err = io.Copy(out, io.LimitReader(in, 64<<20))
		if err = errors.Join(err, out.Close(ctx)); err != nil {
			t.Fatal(err)
		}
		if code, out, err := b.s.Run(ctx, "root", "/", nil, "chmod 755 "+probe, nil); err != nil || code != 0 {
			t.Fatalf("relay test install: %v %s", err, out)
		}
		for _, x := range []*AgentWorkspace{b, r2} {
			guestCheck(x, probe+" -test.run=^TestTwoRelayInstancesDoNotShareCredentialOrRequests$ -test.v")
		}
	}
	// Losing the runner with a live descendant is not a drain. A separate
	// fence must reconnect to the saved boot, stop the UID and seal a receipt.
	b.Release()
	fenceWithoutGrant(b)
	if code, out, err := r2.s.Run(ctx, "root", "/", nil, `p=$(cat '`+b.home+`/pid'); ! ps -o stat= -p "$p" | grep -Eq '^[^Z[:space:]]'`, nil); err != nil || code != 0 {
		t.Fatalf("independent fence did not drain the orphan UID: %d %v %s", code, err, out)
	}
	if binary := os.Getenv("SOUS_TEST_SANDBOX"); binary != "" {
		spec.Agent = "orphan"
		probeKilledAgentRunner(t, ctx, w, spec, r2.s, binary)
	}
	for _, x := range []*AgentWorkspace{r, r2} {
		if x.closed {
			continue
		}
		if err = x.Drain(ctx); err != nil {
			t.Fatal(err)
		}
		x.Release()
	}
}

// probeKilledAgentRunner exercises the CLI with its production pipe and
// lifecycle. The sibling session is only used to observe the orphaned UID.
func probeKilledAgentRunner(t *testing.T, ctx context.Context, w Workstation, spec AgentCopySpec, sibling *Session, binary string) {
	t.Helper()
	pin, err := ResolveAgentCopyPin(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	out := realTemp(t)
	flags := []string{"--sous-home", spec.Home, "--runtime-home", w.Home, "--msb", w.RuntimePath, "--firmware", w.FirmwarePath,
		"--image-archive", w.ImageArchive, "--project", spec.Project, "--agent", spec.Agent, "--copy-mode", string(spec.Mode),
		"--physical-key", pin.PhysicalKey, "--target-ref", pin.TargetRef, "--base-oid", pin.BaseOID}
	cmd := exec.CommandContext(ctx, binary, append(append([]string{"agent-session"}, flags...), "--source", spec.Source, "--source-identity", spec.SourceIdentity, "--output", out)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	wire, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer wire.Close()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	wait := make(chan error, 1)
	go func() { wait <- cmd.Wait(); close(wait) }()
	defer func() { _ = cmd.Process.Kill(); <-wait }()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	var ready AgentCopyBaseline
	for ready.ManifestDigest == "" {
		select {
		case err := <-wait:
			t.Fatalf("agent runner exited before ready: %v %s", err, stderr.String())
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-tick.C:
			raw, err := os.ReadFile(filepath.Join(out, "copy-ready.json"))
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil || json.Unmarshal(raw, &ready) != nil || ready.PhysicalKey != pin.PhysicalKey || ready.TargetRef != pin.TargetRef || ready.BaseOID != pin.BaseOID {
				t.Fatalf("invalid ready pin: %+v %v", ready, err)
			}
		}
	}
	user := agentGuestUser(spec.Project, spec.Agent)
	mount := "/var/lib/sous/readonly-agents/" + user + "/project"
	if code, out, err := sibling.Run(ctx, user, mount, nil, `(sleep 300 </dev/null >/dev/null 2>&1 & echo $! > "$HOME/orphan-pid")`, nil); err != nil || code != 0 {
		t.Fatalf("cannot create synthetic orphan: %d %v %s", code, err, out)
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := <-wait; err == nil {
		t.Fatal("runner was not killed")
	}
	if _, err := os.Stat(filepath.Join(out, "copy-result.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("killed runner unexpectedly produced a result receipt")
	}
	flags = append(flags, "--base-manifest", ready.ManifestDigest)
	for range 2 {
		fence := exec.CommandContext(ctx, binary, append([]string{"agent-fence"}, flags...)...)
		if out, err := fence.CombinedOutput(); err != nil {
			t.Fatalf("independent CLI fence after runner loss and without grant: %v %s", err, out)
		}
	}
	script := `set -eu; p=$(cat /home/` + user + `/orphan-pid); if ps -o stat= -p "$p" | grep -Eq '^[^Z[:space:]]' || mountpoint -q ` + mount + `; then exit 1; fi`
	if code, out, err := sibling.Run(ctx, "root", "/", nil, script, nil); err != nil || code != 0 {
		t.Fatalf("fence left a process or read-only mount on the original boot: %d %v %s", code, err, out)
	}
}

func TestPrivateAgentVersionRefusalBeforeGuestExec(t *testing.T) {
	for _, readReply := range []bool{true, false} {
		runner, parent := net.Pipe()
		t.Cleanup(func() { _ = parent.Close() })
		if err := parent.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		x := &AgentWorkspace{}
		done := make(chan error, 1)
		go func() {
			done <- x.Drive(ctx, io.NopCloser(strings.NewReader("{\"version\":999}\n")), runner)
		}()
		if readReply {
			wire, err := io.ReadAll(parent)
			var frame guestwork.SessionFrame
			var refusal guestwork.ProtocolErrorNotice
			if err != nil || guestwork.StrictObject(bytes.TrimSpace(wire), &frame) != nil || frame.Type != guestwork.ProtocolError || frame.Decode(&refusal) != nil || refusal.SupportedVersion != guestwork.SessionVersion {
				t.Fatalf("missing terminal protocol error: %s (%v)", wire, err)
			}
		}
		select {
		case err := <-done:
			if !errors.Is(err, guestwork.ErrUnsupportedSessionVersion) || !readReply && !errors.Is(err, os.ErrDeadlineExceeded) || x.started {
				t.Fatalf("unexpected version-refusal result: %v", err)
			}
		case <-ctx.Done():
			t.Fatal("version refusal blocked on a parent that did not read")
		}
	}
}

func TestPrivateAgentTransportCancellationUnblocksParentRead(t *testing.T) {
	runner, parent := net.Pipe()
	defer parent.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- (&AgentWorkspace{}).Drive(ctx, runner, runner) }()
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("cancel did not unblock the start reader")
	}
}

func TestRetirePrivateCopyChecksLiveFenceAndEvidence(t *testing.T) {
	s := agentCopyTestRepo(t)
	a, err := PrepareAgentCopy(t.Context(), s)
	if err != nil {
		t.Fatal(err)
	}
	w := Workstation{Home: realTemp(t), Projects: filepath.Join(s.Home, "projects")}
	state := CopyRetentionState{TerminalAt: time.Now().AddDate(0, 0, -8), Drained: true, UnconsumedEvidence: true}
	calls := 0
	permit := func(remove func(CopyRetentionState) error) error { calls++; return remove(state) }
	user := agentGuestUser(s.Project, s.Agent)
	marker := filepath.Join(w.Home, ".ws-session-"+user)
	fence := a.fenceRecord("00000000-0000-4000-8000-000000000001", "active")
	if err = writeAgentFence(marker, fence); err != nil {
		t.Fatal(err)
	}
	if err = w.RetireAgentCopy(t.Context(), s, a.Baseline(), permit); !errors.Is(err, ErrAgentFenceUnproven) || calls != 0 {
		t.Fatal("retirement passed a live process fence")
	}
	fence.Phase = "drained"
	if err = writeAgentFence(marker, fence); err != nil {
		t.Fatal(err)
	}
	if err = w.RetireAgentCopy(t.Context(), s, a.Baseline(), permit); err == nil {
		t.Fatal("retired unconsumed work")
	}
	if _, err = os.Lstat(a.work); err != nil {
		t.Fatal(err)
	}
	state.UnconsumedEvidence = false
	state.OpenDelegation = true
	if err = w.RetireAgentCopy(t.Context(), s, a.Baseline(), permit); err == nil {
		t.Fatal("retired a copy with an open delegation")
	}
	state.OpenDelegation = false
	state.Days = 14
	if err = w.RetireAgentCopy(t.Context(), s, a.Baseline(), permit); err == nil {
		t.Fatal("retired before the configured deadline")
	}
	state.Days = 0
	if err = w.RetireAgentCopy(t.Context(), s, a.Baseline(), permit); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{a.work, a.receipt, marker} {
		if _, err = os.Lstat(p); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("private asset remains after retirement: %v", err)
		}
	}
	if _, err = os.Lstat(a.base); err != nil {
		t.Fatal("retired base may be shared by a sibling", err)
	}
}

func TestAgentFenceRetainedReceiptAndPartialMount(t *testing.T) {
	s := agentCopyTestRepo(t)
	a, err := PrepareAgentCopy(t.Context(), s)
	if err != nil {
		t.Fatal(err)
	}
	s.PhysicalKey = a.Baseline().PhysicalKey
	s.Source, s.SourceIdentity = "", ""
	// No runtime at all: a confirmed drain is independently verifiable.
	w := Workstation{Home: realTemp(t), Projects: filepath.Join(s.Home, "projects")}
	fence := func(p AgentCopyBaseline) error { return w.FenceAgentWorkspace(t.Context(), s, p) }
	b := a.Baseline()
	if err := fence(b); !errors.Is(err, ErrAgentFenceUnproven) {
		t.Fatalf("missing process fence authorized release: %v", err)
	}
	marker := filepath.Join(w.Home, ".ws-session-"+agentGuestUser(s.Project, s.Agent))
	r := a.fenceRecord("00000000-0000-4000-8000-000000000001", "mounting")
	if err := writeAgentFence(marker, r); err != nil {
		t.Fatal(err)
	}
	for _, p := range []AgentCopyBaseline{b, {PhysicalKey: b.PhysicalKey, BaseOID: b.BaseOID, TargetRef: b.TargetRef}} {
		if err := fence(p); !errors.Is(err, ErrAgentFenceUnproven) {
			t.Fatalf("half-mounted workspace authorized release: %v", err)
		}
	}
	if got, err := readAgentFence(marker); err != nil || got != r {
		t.Fatalf("fence removed or advanced incomplete mount: %+v %v", got, err)
	}
	r.Phase = "drained"
	if err := writeAgentFence(marker, r); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(marker)
	if err != nil || before.Mode().Perm() != 0o400 {
		t.Fatalf("drain receipt is not read-only: %v", err)
	}
	wrong := b
	wrong.ManifestDigest = strings.Repeat("0", 64)
	if err := fence(wrong); !errors.Is(err, ErrAgentFenceUnproven) {
		t.Fatalf("wrong manifest replayed drain: %v", err)
	}
	for range 2 {
		if err := fence(b); err != nil {
			t.Fatal(err)
		}
	}
	after, err := os.Stat(marker)
	if err != nil || !os.SameFile(before, after) {
		t.Fatalf("idempotent fence rewrote the receipt: %v", err)
	}
}

func TestDetachedLegacyCopyCanBeFencedButNotLaunched(t *testing.T) {
	ctx := t.Context()
	s := agentCopyTestRepo(t)
	a, err := PrepareAgentCopy(ctx, s)
	if err != nil {
		t.Fatal(err)
	}
	w := Workstation{Home: realTemp(t), Projects: filepath.Join(s.Home, "projects"), Driver: "unused"}
	b := a.Baseline()
	s.PhysicalKey = b.PhysicalKey
	agentCopyGit(t, s.Source, "checkout", "--detach", "-q", s.BaseOID)
	if _, err := w.OpenAgentWorkspace(ctx, s, &b); !errors.Is(err, ErrAgentDetachedHead) {
		t.Fatalf("resumed execution in a detached checkout: %v", err)
	}
	agentCopyGit(t, s.Source, "checkout", "-q", "main")

	// Model a retained receipt written before detached copies were rejected.
	s.TargetRef, a.manifest.Baseline.TargetRef = AgentCopyDetachedTarget, AgentCopyDetachedTarget
	b = a.Baseline()
	if err := os.Remove(a.receipt); err != nil {
		t.Fatal(err)
	}
	if err := writeCloneReceipt(a.receipt, a.manifest); err != nil {
		t.Fatal(err)
	}
	if _, err := w.OpenAgentWorkspace(ctx, s, &b); !errors.Is(err, ErrAgentDetachedHead) {
		t.Fatalf("resumed execution with the detached sentinel: %v", err)
	}
	marker := filepath.Join(w.Home, ".ws-session-"+agentGuestUser(s.Project, s.Agent))
	if err := writeAgentFence(marker, a.fenceRecord("00000000-0000-4000-8000-000000000001", "drained")); err != nil {
		t.Fatal(err)
	}
	s.Source, s.SourceIdentity = "", ""
	if err := w.FenceAgentWorkspace(ctx, s, b); err != nil {
		t.Fatalf("could not fence the original copy without a live grant: %v", err)
	}
}

func TestPhysicalWriterLockRejectsProjectAliases(t *testing.T) {
	src := realTemp(t)
	identity, err := IdentifySource(src)
	if err != nil {
		t.Fatal(err)
	}
	key, git, err := ProjectPhysicalKey(t.Context(), src, identity)
	if err != nil || git {
		t.Fatalf("plain folder identity: %s %v", key, err)
	}
	home := realTemp(t)
	one, err := lockWorkspacePhysical(t.Context(), home, key, unix.LOCK_EX)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Millisecond)
	defer cancel()
	if unlock, err := LockWorkstationDelivery(ctx, home, key, true); err == nil {
		unlock()
		t.Fatal("plain write-back acquired the same physical writer")
	}
	marker := activeWriterMarker(home, key)
	if err = newProcessMarker(marker, "retained-writer"); err != nil {
		t.Fatal(err)
	}
	if err = one.Close(); err != nil {
		t.Fatal(err)
	}
	if unlock, err := LockWorkstationDelivery(t.Context(), home, key, true); err == nil {
		unlock()
		t.Fatal("plain write-back crossed the undrained writer marker")
	}
	if err = os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	unlock, err := LockWorkstationDelivery(t.Context(), home, key, true)
	if err != nil {
		t.Fatal(err)
	}
	unlock()
}
