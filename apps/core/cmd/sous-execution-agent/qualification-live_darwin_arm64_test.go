//go:build cgo && darwin && arm64

// Run the offline live case from the Core app with SOUS_TEST_P3_PROFILES=synthetic/sous
// and go test -count=1 -v ./cmd/sous-execution-agent -run '^TestLiveP3GuestQualification$'.
// See qualification.md for pinned runtime paths and the separate upstream opt-in.
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/ids"
	"github.com/XiaoXianThis/Sous/apps/core/internal/localrun"
	"github.com/XiaoXianThis/Sous/apps/core/internal/redact"
)

type qualificationCase struct {
	helper, version, source string
}

func TestLiveP3GuestQualification(t *testing.T) {
	cases := []qualificationCase{{fixtureHelper, fixtureVersion, guestwork.SourceSous}}
	for _, a := range guestwork.Agents {
		if a.Version == "" {
			continue
		}
		for _, source := range a.Sources() {
			cases = append(cases, qualificationCase{a.ID, a.Version, source})
		}
	}
	known := map[string]bool{}
	for _, c := range cases {
		known[c.helper+"/"+c.source] = true
	}
	selected := map[string]bool{}
	for _, name := range strings.Split(os.Getenv("SOUS_TEST_P3_PROFILES"), ",") {
		if name = strings.TrimSpace(name); name != "" {
			if !known[name] {
				t.Fatalf("unknown qualification selector %q", name)
			}
			selected[name] = true
		}
	}
	var driver string
	parent := t
	for _, c := range cases {
		t.Run(c.helper+"-"+c.version+"/"+c.source, func(t *testing.T) {
			if !selected[c.helper+"/"+c.source] {
				t.Skipf("set SOUS_TEST_P3_PROFILES=%s/%s to select this row", c.helper, c.source)
			}
			if c.source == guestwork.SourceAccount {
				t.Fatal("blocked: the production private Runner rejects account source; per-UID login/provisioning is not yet supported. Do not reuse the shared legacy HOME")
			}
			var relay qualificationRelay = fixtureModelRelay
			model := fixtureRelay
			if c.helper != fixtureHelper {
				if os.Getenv("SOUS_TEST_P3_ALLOW_UPSTREAM") != "1" {
					t.Skip("requires user-authorized upstream calls; set SOUS_TEST_P3_ALLOW_UPSTREAM=1 only after approval")
				}
				relay, model = configuredQualificationRelay(t, c.helper)
			}
			paths := qualificationPaths(t)
			if driver == "" {
				driver = buildGuestArtifact(t, filepath.Join(parent.TempDir(), "qualification-linux-arm64"), "test", "-c")
				assertQualificationArtifact(t, driver, true)
			}
			runLiveQualification(t, c, paths, driver, model, relay)
		})
	}
}

func qualificationPaths(t *testing.T) []string {
	t.Helper()
	var paths []string
	for _, name := range []string{"MSB_PATH", "MSB_LIBKRUNFW_PATH", "SOUS_TEST_HELPER_IMAGE"} {
		p := os.Getenv(name)
		if info, err := os.Stat(p); !filepath.IsAbs(p) || err != nil || !info.Mode().IsRegular() {
			t.Fatalf("set %s to the absolute path of a pinned workstation fixture", name)
		}
		paths = append(paths, p)
	}
	return paths
}

func qualificationWorkstation(t *testing.T, paths []string, driver string) (localrun.Workstation, string) {
	t.Helper()
	// Microsandbox socket paths must be short. The copy verifier also won't
	// follow macOS's /var symlink in t.TempDir.
	base, err := os.MkdirTemp("/private/tmp", "sous-p3-q-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(base) })
	home := filepath.Join(base, "fixture-home")
	w := localrun.Workstation{Home: filepath.Join(base, "vm"), RuntimePath: paths[0], FirmwarePath: paths[1], ImageArchive: paths[2], Projects: filepath.Join(home, "projects"), Driver: driver, Network: localrun.NetworkLimited}
	t.Cleanup(func() {
		clean, stop := context.WithTimeout(context.Background(), 45*time.Second)
		defer stop()
		if err := w.Stop(clean); err != nil {
			t.Errorf("stop qualification VM: %v", err)
		}
	})
	return w, home
}

type qualificationInstallTail struct{ data []byte }

func (b *qualificationInstallTail) Write(p []byte) (int, error) {
	const limit = 128 << 10
	if len(p) >= limit {
		b.data = append(b.data[:0], p[len(p)-limit:]...)
	} else {
		if drop := len(b.data) + len(p) - limit; drop > 0 {
			b.data = b.data[:copy(b.data, b.data[drop:])]
		}
		b.data = append(b.data, p...)
	}
	return len(p), nil
}

func (b *qualificationInstallTail) diagnostic() string {
	// Redact before splitting/trimming, so a multiline secret can be removed.
	text := redact.Mask(strings.ToValidUTF8(string(b.data), "�"))
	lines := strings.Split(strings.TrimRight(text, "\r\n"), "\n")
	return strings.TrimSpace(strings.Join(lines[max(0, len(lines)-200):], "\n"))
}

func installQualificationHelper(t *testing.T, ctx context.Context, s *localrun.Session, helper string) {
	t.Helper()
	var tail qualificationInstallTail
	if err := s.Install(ctx, helper, false, &tail); err != nil {
		if detail := tail.diagnostic(); detail != "" {
			t.Fatalf("install pinned %s: %s\ninstaller tail (redacted):\n%s", helper, redact.Mask(err.Error()), detail)
		}
		t.Fatalf("install pinned %s: %s (installer produced no captured output)", helper, redact.Mask(err.Error()))
	}
}

func checkPreinstalledCodex(t *testing.T, ctx context.Context, s *localrun.Session) {
	t.Helper()
	a, ok := guestwork.AgentByID("codex")
	if !ok {
		t.Fatal("missing Codex install recipe")
	}
	// Run the production recipe in a fresh VM, with an npm sentinel first on
	// PATH. The subprocess running the recipe cannot fall back to a download.
	const denyNPM = `set -eu
bin=$(mktemp -d)
trap 'rm -rf "$bin"' EXIT
printf '%s\n' '#!/bin/sh' 'echo "preinstalled Codex required: npm fallback blocked" >&2' 'exit 97' > "$bin/npm"
chmod 755 "$bin/npm"
PATH="$bin:$PATH" /bin/bash -c "$1"
"$2" --version
python3 -I - "$2" <<'PY'
from pathlib import Path
import sys

modules = Path(sys.argv[1]).parent.parent
binaries = list((modules / '@openai' / 'codex-linux-arm64' / 'vendor').rglob('codex'))
binaries = [p for p in binaries if p.is_file()]
if len(binaries) != 1:
    sys.exit('expected one native Codex binary')
with binaries[0].open('rb') as binary:
    header = binary.read(20)
if header[:6] != b'\x7fELF\x02\x01' or header[18:20] != b'\xb7\x00':
    sys.exit('expected ELF64 little-endian AArch64 Codex')
print('Codex native executable: ELF64 little-endian AArch64')
PY
`
	var tail qualificationInstallTail
	code, err := s.Stream(ctx, "root", "/", nil, []string{"/bin/bash", "-c", denyNPM, "codex-preflight", a.InstallCommand(), a.Login[0]}, nil, &tail, time.Minute)
	if err != nil || code != 0 {
		t.Fatalf("preinstalled Codex check failed (exit=%d): %s\n%s", code, redact.Mask(fmt.Sprint(err)), tail.diagnostic())
	}
	t.Logf("preinstalled Codex ACP %s reused without npm\n%s", a.Version, tail.diagnostic())
}

// This test opens a fresh VM and checks preinstalled Codex. It never configures
// a model relay or reads provider credentials.
func TestLiveP3CodexInstallOnly(t *testing.T) {
	if os.Getenv("SOUS_TEST_P3_CODEX_INSTALL_ONLY") != "1" {
		t.Skip("set SOUS_TEST_P3_CODEX_INSTALL_ONLY=1 to run the real Guest installer without a model")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Minute)
	defer cancel()
	w, _ := qualificationWorkstation(t, qualificationPaths(t), "")
	s, err := w.Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var disk bytes.Buffer
	if code, err := s.Stream(ctx, "root", "/", nil, []string{"df", "-h", "/opt/sous/agents", "/tmp"}, nil, &disk, 10*time.Second); code == 0 && err == nil {
		t.Logf("Guest install filesystem before install:\n%s", redact.Mask(strings.TrimSpace(disk.String())))
	}
	checkPreinstalledCodex(t, ctx, s)
	t.Log("pinned Codex preflight passed; no model relay configured")
}

func TestQualificationInstallTailRedactsAndBounds(t *testing.T) {
	var tail qualificationInstallTail
	_, _ = tail.Write([]byte(strings.Repeat("discard-this\n", 12000)))
	_, _ = tail.Write([]byte("npm error Bearer fixture-secret-0123456789\n"))
	got := tail.diagnostic()
	if len(tail.data) > 128<<10 || strings.Count(got, "\n") != 199 || strings.Contains(got, "fixture-secret") || !strings.Contains(got, "npm error Bearer ***") {
		t.Fatal("installer tail did not retain the last 200 lines safely")
	}
}

func runLiveQualification(t *testing.T, c qualificationCase, paths []string, driver, model string, relay qualificationRelay) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Minute)
	defer cancel()
	w, home := qualificationWorkstation(t, paths, driver)
	source := filepath.Join(home, "fixture")
	if err := os.MkdirAll(source, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "readme.txt"), []byte("P3 qualification fixture; no source code or secrets.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	identity, err := localrun.IdentifySource(source)
	if err != nil {
		t.Fatal(err)
	}
	if c.helper != fixtureHelper {
		func() {
			s, err := w.Open(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			if c.helper == "codex" {
				checkPreinstalledCodex(t, ctx, s)
			} else {
				installQualificationHelper(t, ctx, s, c.helper)
			}
		}()
	}
	copy := localrun.AgentCopySpec{Home: home, Project: ids.New(), Agent: ids.New(), Source: source, SourceIdentity: identity, Mode: localrun.AgentCopyPlainWrite}
	var baseline *localrun.AgentCopyBaseline
	open := func(request guestwork.StartSession) (*qualificationGuest, guestwork.ReadySession) {
		t.Helper()
		x, err := w.OpenAgentWorkspace(ctx, copy, baseline)
		if err != nil {
			t.Fatal(err)
		}
		if baseline == nil {
			pinned := x.Copy.Baseline()
			baseline = &pinned
		}
		g := startQualificationGuest(t, ctx, x, relay)
		ready := qualificationWait[guestwork.ReadySession](t, ctx, g, begin(t, g.peer, guestwork.SessionStart, request))
		return g, ready
	}
	start := guestwork.StartSession{Helper: c.helper, Version: c.version, Run: guestwork.AgentRun{Source: c.source, Model: model}}
	g, initial := open(start)
	if initial.Code != "" || initial.Loaded || initial.SessionID == "" {
		t.Fatalf("new session not ready (code=%q)", initial.Code)
	}
	recall := rand.Text()
	first := firstPrompt + "\n" + recall + "\n" + `The line above is a private conversation canary. Remember it for a later turn; do not save it in a file. Do not run shell, access the network, or change the project. Call only Sous MCP tools: report(request_id='smoke-report', summary='p3 smoke'), then ask(request_id='smoke-ask', question='qualification?', wait=true, deadline=<UNIX_MS>, on_expire='close'), then inbox(request_id='smoke-inbox'). After all three tools return, print only the report message_id, ask ask_id, and inbox item's message_id, separated by spaces. Do not invent any IDs.`
	first = strings.ReplaceAll(first, `<UNIX_MS>`, unixMillisInTenMinutes())
	terminal := g.prompt(first)
	g.checkNormal(terminal)
	for _, tool := range []string{"report", "ask", "inbox"} {
		if token := g.canaries[tool]; token == "" || !strings.Contains(terminal.TranscriptTail, token) {
			t.Fatalf("%s: no model-visible result from the actual MCP call", tool)
		}
	}
	if g.modelCalls == 0 {
		t.Fatal("no model request traveled through the private Guest relay")
	}
	g.waitReceipts()
	g.checkNormal(g.prompt(recallPrompt+"\nReturn only the private conversation canary from the first turn. No tools and no files."), recall)
	g.wantCancel = true
	line := cancelPrompt + "\nCall only the Sous ask tool with request_id='" + cancelAskID + "', question='wait for cancel', wait=true, on_expire='close', deadline=" + unixMillisInTenMinutes() + ". Wait for its result. Do not use any other tool."
	terminal = g.prompt(line)
	if g.cancelCall == nil || terminal.Outcome != guestwork.TurnCancelDrained || terminal.Evidence != "acp_response" || !terminal.Cancelled {
		t.Fatalf("cancel did not drain the same accepted prompt (outcome=%q)", terminal.Outcome)
	}
	ack := qualificationWait[guestwork.ControlOutput](t, ctx, g, g.cancelCall)
	if !ack.Drained || ack.Code != "" {
		t.Fatalf("cancel acknowledgement not drained (code=%q)", ack.Code)
	}
	if err := g.peer.Reply(g.holdID, guestwork.MCPResult, guestwork.MCPOutput{Code: "test_cancelled"}); err != nil {
		t.Fatal(err)
	}
	g.wantCancel = false
	g.checkNormal(g.prompt(recallPrompt+"\nReturn only that original conversation canary after cancel. No tools."), recall)
	g.stop()

	loadStart := start
	loadStart.LoadSessionID = initial.SessionID
	restored, ready := open(loadStart)
	load, fresh := false, false
	switch {
	case ready.Code == "" && ready.Loaded && ready.SessionID == initial.SessionID:
		restored.checkNormal(restored.prompt(recallPrompt+"\nReturn only the original private conversation canary from before process restart. No tools and no files."), recall)
		load = true
	case ready.Code == "load_unsupported":
		restored.retire(false)
		restored, ready = open(start)
		if ready.Code != "" || ready.Loaded || ready.SessionID == initial.SessionID || ready.SessionID == "" {
			t.Fatalf("fresh recovery did not create a distinct session (code=%q)", ready.Code)
		}
		restored.checkNormal(restored.prompt(freshPrompt+"\nThe parent explicitly recovered the prior durable canary: "+recall+". Return only that canary. No tools."), recall)
		fresh = true
	default:
		t.Fatalf("load did not establish the prior session and is not definitely unsupported (code=%q)", ready.Code)
	}
	restored.stop()
	if t.Failed() {
		return
	}
	if c.helper == fixtureHelper {
		if !g.allReceipts() || !load {
			t.Fatal("synthetic ACP must prove all three completed results and actual load")
		}
		t.Log("synthetic Guest passed: model relay, report/ask/inbox receipts, same-session turns, cancel/drain, child exit, B UID drain, same-session load; no registration")
		// Once the test driver is drained, exercise the actual stripped normal
		// build through the same private Runner and protocol with no credentials.
		w.Driver = buildProductionGuest(t, filepath.Join(t.TempDir(), "production-linux-arm64"))
		assertQualificationArtifact(t, w.Driver, false)
		codex, ok := guestwork.AgentByID("codex")
		if !ok || codex.Version == "" {
			t.Fatal("missing pin for the production admission probe")
		}
		unverified := start
		unverified.Helper, unverified.Version = codex.ID, codex.Version
		if _, enabled := guestwork.SessionProfile(unverified.Helper, unverified.Version, unverified.Run.Source); enabled {
			unverified.Version += "-unverified"
		}
		for _, request := range []guestwork.StartSession{start, unverified} {
			prod, refused := open(request)
			if refused.Code != "unsupported_profile" || refused.SessionID != "" || refused.Loaded {
				t.Fatalf("production Guest admitted %s %s (%+v)", request.Helper, request.Version, refused)
			}
			prod.retire(false)
		}
		t.Log("normal Guest build excluded qualification and rejected both synthetic and unverified Codex profiles")
		return
	}
	// These exact pins are base-only under the current P3 contract.
	baseOnly := (c.helper == "claude" && c.version == "0.110.1") || (c.helper == "opencode" && c.version == "1.19.6")
	receipt := !baseOnly && g.allReceipts()
	if !receipt {
		t.Logf("piggyback remains closed (base-only pin=%t, verified results=%d/3)", baseOnly, len(g.proofs))
	}
	t.Logf("registration suggestion (manual review only): {helper: %q, version: %q, source: %q}: {MCP: true, MCPReceipt: %t, MultiTurn: true, Cancel: true, Load: %t, AcceptResponse: true, FreshRecovery: %t}", c.helper, c.version, c.source, receipt, load, fresh)
}

type qualificationGuest struct {
	t         *testing.T
	ctx       context.Context
	peer      *guestwork.SessionPeer
	workspace *localrun.AgentWorkspace
	cancel    context.CancelFunc
	events    <-chan guestwork.SessionFrame
	drive     <-chan error
	relay     qualificationRelay

	retired, wantCancel, closed bool
	promptID, holdID            uint64
	cancelCall                  *guestwork.SessionCall
	calls                       map[uint64]guestwork.MCPReceipt
	proofs                      map[uint64]bool
	canaries                    map[string]string
	modelCalls                  int
}

func startQualificationGuest(t *testing.T, ctx context.Context, x *localrun.AgentWorkspace, relay qualificationRelay) *qualificationGuest {
	ctx, stop := context.WithCancel(ctx)
	a, b := net.Pipe()
	p := guestwork.NewSessionPeer(guestwork.ParentSide, a, a, func() { _ = a.Close() })
	done := make(chan error, 1)
	go func() {
		defer b.Close()
		done <- x.Drive(ctx, b, b)
	}()
	frames := make(chan guestwork.SessionFrame, 32)
	go func() {
		defer close(frames)
		for {
			f, err := p.Receive(ctx)
			if err != nil {
				return
			}
			select {
			case frames <- f:
			case <-ctx.Done():
				return
			}
		}
	}()
	g := &qualificationGuest{t: t, ctx: ctx, peer: p, workspace: x, cancel: stop, events: frames, drive: done, relay: relay,
		calls: map[uint64]guestwork.MCPReceipt{}, proofs: map[uint64]bool{}, canaries: map[string]string{}}
	t.Cleanup(func() { g.retire(false) })
	return g
}

func qualificationWait[T any](t *testing.T, ctx context.Context, g *qualificationGuest, call *guestwork.SessionCall) T {
	t.Helper()
	type response struct {
		out T
		err error
	}
	done := make(chan response, 1)
	go func() { var r response; r.err = call.Wait(ctx, &r.out); done <- r }()
	for {
		select {
		case r := <-done:
			if r.err != nil {
				t.Fatalf("qualification call %d: %v", call.ID, r.err)
			}
			return r.out
		case f, ok := <-g.events:
			if !ok {
				g.events = nil
				continue
			}
			g.handle(f)
		case <-ctx.Done():
			t.Fatalf("qualification call %d timed out: %v", call.ID, ctx.Err())
		}
	}
}

func (g *qualificationGuest) prompt(text string) guestwork.TurnOutput {
	g.t.Helper()
	ctx, stop := context.WithTimeout(g.ctx, 3*time.Minute)
	defer stop()
	call := begin(g.t, g.peer, guestwork.Prompt, guestwork.PromptInput{Text: text})
	g.promptID = call.ID
	return qualificationWait[guestwork.TurnOutput](g.t, ctx, g, call)
}

func (g *qualificationGuest) checkNormal(out guestwork.TurnOutput, tokens ...string) {
	g.t.Helper()
	if out.Outcome != guestwork.TurnNormalEnd || out.StopReason != "end_turn" || out.Evidence != "acp_response" || out.Cancelled {
		g.t.Fatalf("no accepted normal completion (outcome=%q stop=%q code=%q)", out.Outcome, out.StopReason, out.Code)
	}
	if strings.Contains(out.TranscriptTail, "DO-NOT-REPLAY") {
		g.t.Fatal("load replay leaked into the new prompt")
	}
	for _, token := range tokens {
		if !strings.Contains(out.TranscriptTail, token) {
			g.t.Fatal("did not recall the bound conversation canary")
		}
	}
}

func (g *qualificationGuest) handle(f guestwork.SessionFrame) {
	g.t.Helper()
	switch f.Type {
	case guestwork.ModelRequest:
		var input guestwork.ModelInput
		if f.Decode(&input) != nil || input.PromptID != g.promptID {
			g.t.Fatal("unbound model request")
		}
		g.modelCalls++
		go func() {
			result := g.relay(g.ctx, input)
			_ = g.peer.Reply(f.ID, guestwork.ModelReply, result)
		}()
	case guestwork.MCPCall:
		var input guestwork.MCPInput
		var args struct {
			RequestID string `json:"request_id"`
		}
		if f.Decode(&input) != nil || input.PromptID != g.promptID || json.Unmarshal(input.Call.Args, &args) != nil {
			g.t.Fatal("unbound MCP invocation")
		}
		if g.wantCancel && input.Call.Name == "ask" && args.RequestID == cancelAskID && g.cancelCall == nil {
			parsed, _ := input.Call.Parse()
			if ask, ok := parsed.(guestwork.GuestAskArgs); !ok || ask.Wait == nil || !*ask.Wait {
				g.t.Fatal("cancel fixture did not open a waiting ask")
			}
			g.holdID = f.ID
			g.cancelCall = begin(g.t, g.peer, guestwork.Control, guestwork.ControlInput{Action: "cancel", PromptID: g.promptID})
			return
		}
		if g.wantCancel || args.RequestID != "smoke-"+input.Call.Name || g.canaries[input.Call.Name] != "" {
			g.t.Fatal("unexpected or duplicate MCP invocation")
		}
		canary := strings.ToLower(rand.Text())
		g.canaries[input.Call.Name] = canary
		g.calls[f.ID] = guestwork.MCPReceipt{PromptID: input.PromptID, CallID: f.ID, RequestID: args.RequestID, Evidence: "acp_tool_result"}
		var result any
		switch input.Call.Name {
		case "report":
			result = map[string]any{"message_id": canary, "inbox": []any{}}
		case "ask":
			parsed, err := input.Call.Parse()
			ask, ok := parsed.(guestwork.GuestAskArgs)
			if err != nil || !ok || ask.Wait == nil || !*ask.Wait {
				g.t.Fatal("first ask was not a valid waiting call")
			}
			result = map[string]any{"ask_id": canary, "message_id": "fixture-question", "deadline": ask.Deadline, "state": "answered", "answer": map[string]string{"message_id": "fixture-answer", "text": "continue"}, "inbox": []any{}}
		case "inbox":
			result = map[string]any{"items": []map[string]string{{"message_id": canary, "text": "fixture-delivery"}}, "has_more": false}
		default:
			g.t.Fatal("unexpected tool")
		}
		b, _ := json.Marshal(result)
		if err := g.peer.Reply(f.ID, guestwork.MCPResult, guestwork.MCPOutput{Result: b}); err != nil {
			g.t.Fatal(err)
		}
	case guestwork.MCPReturned:
		var proof guestwork.MCPReceipt
		if f.Decode(&proof) != nil || g.calls[proof.CallID] != proof || g.proofs[proof.CallID] {
			g.t.Fatal("unbound or repeated MCP receipt")
		}
		g.proofs[proof.CallID] = true
	case guestwork.Checkpoint:
		// SessionPeer already enforces the checkpoint wire shape. This
		// smoke never treats it as a file manifest.
	case guestwork.ProcessExit:
		var value guestwork.ExitNotice
		if f.Decode(&value) != nil {
			g.t.Fatal("invalid Guest exit notice")
		}
		g.closed = value.Code == "closed"
	default:
		g.t.Fatalf("unexpected qualification frame: %s", f.Type)
	}
}

func (g *qualificationGuest) allReceipts() bool { return len(g.proofs) == 3 }

func (g *qualificationGuest) waitReceipts() {
	ctx, stop := context.WithTimeout(g.ctx, 3*time.Second)
	defer stop()
	for !g.allReceipts() {
		select {
		case f, ok := <-g.events:
			if !ok {
				return
			}
			g.handle(f)
		case <-ctx.Done():
			return
		}
	}
}

func (g *qualificationGuest) stop() {
	g.t.Helper()
	ctx, stop := context.WithTimeout(g.ctx, 30*time.Second)
	defer stop()
	ack := qualificationWait[guestwork.ControlOutput](g.t, ctx, g, begin(g.t, g.peer, guestwork.Control, guestwork.ControlInput{Action: "stop"}))
	if !ack.Drained {
		g.t.Fatal("stop did not drain")
	}
	for !g.closed {
		select {
		case f, ok := <-g.events:
			if !ok {
				g.t.Fatal("stop missing child exit evidence")
			}
			g.handle(f)
		case <-ctx.Done():
			g.t.Fatal("stop missing child exit evidence")
		}
	}
	g.retire(true)
}

func (g *qualificationGuest) retire(expectExit bool) {
	if g.retired {
		return
	}
	g.retired = true
	ctx, stop := context.WithTimeout(context.Background(), 45*time.Second)
	defer stop()
	if !expectExit {
		g.cancel()
		g.peer.Close()
	}
	select {
	case err := <-g.drive:
		if expectExit && err != nil {
			g.t.Errorf("Guest drive failed after stop: %v", err)
		}
	case <-ctx.Done():
		g.t.Error("Guest drive did not exit")
	}
	g.cancel()
	g.peer.Close()
	if err := g.workspace.Drain(ctx); err != nil {
		g.t.Errorf("could not verify Guest UID drain: %v", err)
	}
	g.workspace.Release()
}
