//go:build cgo && sous_rework_live_test

package localrun

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	msb "github.com/superradcompany/microsandbox/sdk/go"
	"golang.org/x/sys/unix"
)

// This test binds exactly the managed work leaf, like the dedicated workspace
// path. It deliberately keeps the original static mount and Guest boot; there
// is no SDK live attach and replacing the leaf inode is not a valid substitute.
func TestLiveReworkSameLeafReplayCanary(t *testing.T) {
	if os.Getenv("SOUS_TEST_REWORK_CANARY") != "1" {
		t.Skip("requires explicitly provisioned Apple Silicon Guest canary fixtures")
	}
	fixture := os.Getenv("SOUS_TEST_REWORK_CODEX_FIXTURE")
	if clean, err := filepath.EvalSymlinks(fixture); !filepath.IsAbs(fixture) || err != nil || clean != fixture {
		t.Fatal("set an absolute, canonical, trusted offline Codex fixture directory")
	}
	for _, name := range []string{"MSB_PATH", "MSB_LIBKRUNFW_PATH", "SOUS_TEST_HELPER_IMAGE", "SOUS_TEST_DRIVER"} {
		if !filepath.IsAbs(os.Getenv(name)) {
			t.Fatalf("set %s to the pinned local artifact", name)
		}
	}
	home, err := os.MkdirTemp("/private/tmp", "sous-rework-")
	if err != nil {
		t.Fatal(err)
	}
	preserveRuntime := false
	t.Cleanup(func() {
		if !preserveRuntime {
			if err := os.RemoveAll(home); err != nil {
				t.Error(err)
			}
		}
	})
	w := Workstation{Home: home, RuntimePath: os.Getenv("MSB_PATH"), FirmwarePath: os.Getenv("MSB_LIBKRUNFW_PATH"), ImageArchive: os.Getenv("SOUS_TEST_HELPER_IMAGE"), Driver: os.Getenv("SOUS_TEST_DRIVER")}
	for _, name := range []string{"MSB_HOME", "MSB_PATH", "MSB_LIBKRUNFW_PATH"} {
		t.Setenv(name, os.Getenv(name))
	}
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	if err := w.runtimeEnv(); err != nil {
		t.Fatal(err)
	}
	if err := importHelperImage(ctx, home, w.ImageArchive); err != nil {
		t.Fatal(err)
	}
	spec := agentCopyTestRepo(t)
	spec.Home = home
	pin, err := ResolveAgentCopyPin(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	unlock, err := LockWorkstationDelivery(ctx, home, pin.PhysicalKey, false)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	a, err := PrepareAgentCopy(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	a.spec.PhysicalKey = a.Baseline().PhysicalKey
	x := &AgentWorkspace{Copy: a, user: agentGuestUser(spec.Project, spec.Agent)}
	x.physical, err = lockWorkspacePhysical(ctx, home, a.spec.PhysicalKey, unix.LOCK_EX)
	if err != nil {
		t.Fatal(err)
	}
	defer x.Release()
	x.copyLock, err = lockFile(home, ".ws-agent-"+x.user+".lock")
	if err != nil {
		t.Fatal(err)
	}
	if err := unix.Flock(int(x.copyLock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	x.marker = filepath.Join(home, ".ws-session-"+x.user)
	const adapterRoot = "/opt/rework-codex"
	box, err := msb.CreateSandbox(ctx, "rework-leaf-canary", msb.WithImage(helperImage), msb.WithPullPolicy(msb.PullPolicyNever), msb.WithRegistryAnonymous(),
		msb.WithCPUs(2), msb.WithMemory(2048), msb.WithNetwork(&msb.NetworkConfig{DefaultEgress: msb.PolicyActionDeny}),
		msb.WithMounts(map[string]msb.MountConfig{
			a.writableGuestPath(): msb.Mount.Bind(a.work, msb.MountOptions{Nosuid: true, Nodev: true, Owner: &msb.MountOwner{UID: 0, GID: 0}}),
			adapterRoot:           msb.Mount.Bind(fixture, msb.MountOptions{Readonly: true, Nosuid: true, Nodev: true, Owner: &msb.MountOwner{UID: 0, GID: 0}}),
		}))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		clean, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := box.Destroy(clean, msb.WithDestroyForce()); err != nil {
			preserveRuntime = true
			t.Errorf("destroy isolated canary Guest (runtime retained for cleanup in %s): %v", home, err)
		}
	}()
	x.s = &Session{Box: box, privateCopies: true}
	if err := x.s.setup(ctx, w.Driver); err != nil {
		t.Fatal(err)
	}
	boot, err := x.s.privateAgentBootID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	admit := func() {
		t.Helper()
		fence := a.fenceRecord(boot, "mounting")
		if err := writeAgentFence(x.marker, fence); err != nil {
			t.Fatal(err)
		}
		// The switched test files came from the host, so apply the same ownership
		// setup used on fresh files, without changing the Guest user, cwd or HOME.
		if err := x.setup(ctx, true); err != nil {
			t.Fatal(err)
		}
		fence.Phase = "active"
		if err := writeAgentFence(x.marker, fence); err != nil {
			t.Fatal(err)
		}
		x.drained = false
	}
	checkWorkspace := func(script string) {
		t.Helper()
		code, _, err := x.s.Run(ctx, x.user, x.cwd, nil, "set -eu\n"+script, nil)
		if err != nil || code != 0 {
			t.Fatalf("Guest leaf check exit=%d: %v", code, err)
		}
	}
	admit()
	originalCWD, originalHome := x.cwd, x.home
	checkWorkspace(`test "$(cat a.txt)" = clean; test ! -e next.txt; test -x /opt/rework-codex/bin/codex-acp`)
	prompt := "Remember this canary: " + rand.Text()
	var session string
	var original []reworkReplayEntry
	if err := runReworkGuestACP(ctx, x, true, func(p *reworkReplayPeer) error {
		var created struct{ SessionID string }
		if _, err := p.call("session/new", map[string]any{"cwd": x.cwd, "mcpServers": []any{}}, &created); err != nil || created.SessionID == "" {
			return errors.Join(errors.New("could not seed original ACP session"), err)
		}
		session = created.SessionID
		var done struct{ StopReason string }
		seen, err := p.call("session/prompt", map[string]any{"sessionId": session, "prompt": []map[string]string{{"type": "text", "text": prompt}}}, &done)
		if err != nil || done.StopReason != "end_turn" {
			return errors.Join(errors.New("original ACP turn did not complete"), err)
		}
		original = []reworkReplayEntry{{session, "user_message_chunk", prompt}}
		for _, e := range seen {
			if e.Session != session {
				return errors.New("original prompt produced another session's text")
			}
			if e.Kind == "agent_message_chunk" {
				original = append(original, e)
			}
		}
		if len(original) != 2 || original[1].Text == "" {
			return errors.New("original ACP turn did not produce a text witness")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := x.Drain(ctx); err != nil {
		t.Fatal(err)
	}
	staged := stageReworkCanary(t, ctx, a)
	journal := filepath.Join(t.TempDir(), "switch.json")
	if err := switchReworkLeaf(ctx, a, staged, journal, "synced"); err != nil {
		t.Fatal(err)
	}
	if observeReworkLeaf(ctx, a.work, journal) != "new_unreceipted" {
		t.Fatal("new private leaf input was not observed")
	}
	reopened, err := OpenAgentCopy(a.spec, a.Baseline())
	if err != nil {
		t.Fatal(err)
	}
	prior, err := readAgentFence(x.marker)
	if err != nil || prior.Phase != "drained" || prior.BootID != boot || !prior.matches(reopened) {
		t.Fatalf("original drained copy fence was not retained: %v", err)
	}
	x.Copy = reopened
	if after, err := x.s.privateAgentBootID(ctx); err != nil || after != boot {
		t.Fatalf("original Guest boot not retained: %v", err)
	}
	admit()
	if x.cwd != originalCWD || x.home != originalHome {
		t.Fatal("rebind changed the ACP workspace or home")
	}
	checkWorkspace(`test "$(cat next.txt)" = 'new input'; test "$(cat candidate.txt)" = candidate`)
	if err := runReworkGuestACP(ctx, x, false, func(p *reworkReplayPeer) error { return p.load(session, x.cwd, original) }); err != nil {
		t.Fatal(err)
	}
	if err := x.Drain(ctx); err != nil {
		t.Fatal(err)
	}
}

func runReworkGuestACP(ctx context.Context, x *AgentWorkspace, seed bool, run func(*reworkReplayPeer) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	mode := "load"
	if seed {
		mode = "seed"
	}
	h, err := x.s.Box.ExecStream(ctx, "/bin/sh", []string{"-c", reworkACPLauncher, "sh", mode}, msb.WithExecCwd(x.cwd), msb.WithExecUser(x.user), msb.WithExecStdinPipe(),
		msb.WithExecEnv(map[string]string{"HOME": x.home, "PATH": "/opt/rework-codex/bin:/usr/local/bin:/usr/bin:/bin", "LANG": "C.UTF-8"}))
	if err != nil {
		return err
	}
	defer h.Close()
	sink := h.TakeStdin()
	if sink == nil {
		return errors.New("Guest ACP stdin missing")
	}
	defer sink.Close()
	r, w := io.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer w.Close()
		for {
			ev, err := h.Recv(ctx)
			if err != nil {
				_ = w.CloseWithError(err)
				return
			}
			if ev == nil {
				return
			}
			switch ev.Kind {
			case msb.ExecEventStdout:
				if _, err := w.Write(ev.Data); err != nil {
					return
				}
			case msb.ExecEventDone, msb.ExecEventExited, msb.ExecEventFailed, msb.ExecEventStdinError:
				return
			}
		}
	}()
	defer func() { cancel(); _ = r.Close(); <-done }()
	p := newReworkReplayPeer(botWire{Reader: r, write: func(b []byte) (int, error) {
		n, err := sink.WriteCtx(ctx, b)
		if err == nil && n != len(b) {
			err = io.ErrShortWrite
		}
		return n, err
	}})
	var init struct {
		ProtocolVersion   int
		AgentCapabilities struct{ LoadSession bool }
	}
	if _, err := p.call("initialize", map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{}}, &init); err != nil || init.ProtocolVersion != 1 || !init.AgentCapabilities.LoadSession {
		return errors.Join(errors.New("Guest adapter does not advertise compatible session/load"), err)
	}
	return run(p)
}

// Seed only uses a deterministic Guest-loopback response. No key, login or
// host-home mount. Load starts solely the adapter against retained data.
var reworkACPLauncher = fmt.Sprintf(`set -eu
export CODEX_HOME="$HOME/.rework-codex"
if [ "$1" = seed ]; then
 mkdir -m 700 "$CODEX_HOME"
 cat >"$CODEX_HOME/config.toml" <<'CONFIG'
model = "gpt-5.1-codex"
model_provider = "canary"
approval_policy = "never"
check_for_update_on_startup = false
[model_providers.canary]
name = "Canary"
base_url = "http://127.0.0.1:18763/v1"
wire_api = "responses"
request_max_retries = 0
stream_max_retries = 0
CONFIG
 python3 -c %s </dev/null >/dev/null 2>&1 &
 python3 -c 'import socket,time
for _ in range(100):
 try:
  socket.create_connection(("127.0.0.1",18763),0.1).close()
  break
 except OSError: time.sleep(0.05)
else: raise SystemExit("loopback unavailable")'
fi
exec /opt/rework-codex/bin/codex-acp
`, "'"+strings.ReplaceAll(reworkACPSeedModel, "'", "'\"'\"'")+"'")

const reworkACPSeedModel = `import http.server,json
class Seed(http.server.BaseHTTPRequestHandler):
 def do_POST(self):
  if self.path != '/v1/responses':
   self.send_error(404)
   return
  self.rfile.read(int(self.headers['Content-Length']))
  self.send_response(200)
  self.send_header('Content-Type','text/event-stream')
  self.end_headers()
  text='original guest canary response'
  item=dict(type='message',id='msg_canary',role='assistant',status='completed',content=[dict(type='output_text',text=text,annotations=[])])
  for event in [dict(type='response.output_text.delta',delta=text),dict(type='response.output_item.done',item=item),dict(type='response.completed',response=dict(id='resp_canary',usage=dict(input_tokens=10,output_tokens=2)))]:
   self.wfile.write(('data: '+json.dumps(event)+'\n\n').encode())
http.server.HTTPServer(('127.0.0.1',18763),Seed).serve_forever()
`
