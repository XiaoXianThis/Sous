package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/acp"
	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/sousmcp"
)

const (
	setupTimeout    = 90 * time.Second
	promptTimeout   = 55 * time.Minute
	drainTimeout    = 10 * time.Second
	guestDriverPath = "/opt/sous/driver/sous-execution-agent"
)

type promptSession interface {
	PromptTurn(context.Context, string, string, func()) (string, error)
	Cancel(string) error
	Close() error
	Exited() <-chan struct{}
}

type activePrompt struct {
	id           uint64
	ctx          context.Context
	closeSide    context.CancelFunc
	sent         chan struct{}
	finished     chan struct{}
	out          guestwork.TurnOutput // published by closing finished
	err          error
	text         responseText
	receipts     toolReceipts
	models       atomic.Int32
	lastActivity atomic.Int64
	activity     chan struct{}
	asks         atomic.Bool
	// Update counts for the acp_turn diagnostic; no text is kept.
	messages, thoughts, tools, updates atomic.Int32
}

const maxResponseText = 16 << 10 // TurnOutput wire limit

// ACP text is a diagnostic transcript, never a report. Keep only a bounded
// tail. Tool boundaries prevent adjacent prose blocks from running together.
type responseText struct {
	mu       sync.Mutex
	text     string
	boundary bool
}

func (b *responseText) update(u acp.Update) {
	b.mu.Lock()
	defer b.mu.Unlock()
	switch u.Kind {
	case "agent_message_chunk":
		if u.Text == "" {
			return
		}
		if b.boundary && b.text != "" {
			b.text += "\n\n"
		}
		b.boundary = false
		s := b.text + u.Text
		b.text = strings.ToValidUTF8(s[max(0, len(s)-maxResponseText):], "")
	case "tool_call", "tool_call_update", "agent_thought_chunk", "plan":
		b.boundary = true
	}
}

func (b *responseText) tail(stopReason string) string {
	if stopReason != "end_turn" {
		return ""
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.TrimSpace(b.text)
}

// sessionDriver is one ACP incarnation, bound to one trusted peer and copy.
// The event loop owns controls and state transitions. The ACP notification
// reader and private relay/MCP handlers only take the short state lock.
type sessionDriver struct {
	peer        *guestwork.SessionPeer
	receipts    chan guestwork.MCPReceipt
	receiptPath toolReceiptPath
	cwd         string // the copy; named by the launch turn's work instructions
	mu          sync.Mutex
	sessionID   string
	active      *activePrompt
}

func (d *sessionDriver) current() *activePrompt {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.active
}
func (d *sessionDriver) replace(turn *activePrompt) { d.mu.Lock(); d.active = turn; d.mu.Unlock() }

func (d *sessionDriver) update(id string, u acp.Update) {
	d.mu.Lock()
	turn, sid := d.active, d.sessionID
	d.mu.Unlock()
	// New/Load have no active prompt. Ignore history and foreign sessions.
	if turn == nil || id != sid {
		return
	}
	turn.updates.Add(1)
	switch u.Kind {
	case "agent_message_chunk":
		turn.messages.Add(1)
	case "agent_thought_chunk":
		turn.thoughts.Add(1)
	case "tool_call":
		turn.tools.Add(1)
	}
	if turn.ctx.Err() == nil {
		turn.text.update(u)
	}
	if turn.ctx.Err() == nil && (u.Kind == "agent_message_chunk" || u.Kind == "agent_thought_chunk" || u.Kind == "tool_call" || u.Kind == "tool_call_update") {
		now := time.Now().UnixMilli()
		prior := turn.lastActivity.Load()
		if now-prior >= int64(time.Second/time.Millisecond) && turn.lastActivity.CompareAndSwap(prior, now) {
			select {
			case turn.activity <- struct{}{}:
			default:
			}
		}
	}
	// In-flight ACP tool results can finish while cancelling. They still
	// need the private marker of this turn and the independent shim write.
	if marker := acpToolReceipt(u, d.receiptPath); marker != "" {
		d.signalToolReceipt(turn, marker, false)
	}
}

func (d *sessionDriver) roundTrip(ctx context.Context, path string, body []byte) (*guestwork.HTTPReply, error) {
	turn := d.current()
	if turn == nil || turn.ctx.Err() != nil || turn.models.Add(1) > guestwork.MaxHTTPRequests {
		return nil, errors.New("no live model relay budget")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(turn.ctx, cancel)()
	if err := turn.ctx.Err(); err != nil {
		return nil, err
	}
	c, err := d.peer.Begin(guestwork.ModelRequest, guestwork.ModelInput{PromptID: turn.id, Path: path, Body: string(body)})
	if err != nil {
		return nil, err
	}
	var res guestwork.ModelOutput
	if err := c.Wait(ctx, &res); err != nil {
		return nil, err
	}
	if err := turn.ctx.Err(); err != nil {
		return nil, err
	}
	// Quota state belongs to the parent that observed the upstream response.
	return &guestwork.HTTPReply{Status: res.Status, Type: res.Type, Body: res.Body}, nil
}

func (d *sessionDriver) invokeMCP(ctx context.Context, call guestwork.GuestCall) (sousmcp.GuestToolResult, error) {
	turn := d.current()
	if turn == nil || turn.ctx.Err() != nil {
		return sousmcp.GuestToolResult{}, errors.New("no live ACP prompt")
	}
	args, err := call.Parse()
	if err != nil {
		return sousmcp.GuestToolResult{}, err
	}
	var requestID string
	switch a := args.(type) {
	case guestwork.GuestReportArgs:
		requestID = a.RequestID
	case guestwork.GuestInboxArgs:
		requestID = a.RequestID
	case guestwork.GuestAskArgs:
		requestID = a.RequestID
		if *a.Wait {
			if !turn.asks.CompareAndSwap(false, true) {
				return sousmcp.GuestToolResult{}, errors.New("ask already waiting")
			}
			defer turn.asks.Store(false)
		}
	default:
		return sousmcp.GuestToolResult{}, errors.New("unknown Guest tool arguments")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(turn.ctx, cancel)()
	if err := turn.ctx.Err(); err != nil {
		return sousmcp.GuestToolResult{}, err
	}
	c, err := d.peer.Begin(guestwork.MCPCall, guestwork.MCPInput{PromptID: turn.id, Call: call})
	if err != nil {
		return sousmcp.GuestToolResult{}, err
	}
	var res guestwork.MCPOutput
	if err := c.Wait(ctx, &res); err != nil {
		return sousmcp.GuestToolResult{}, err
	}
	if res.Code != "" || ctx.Err() != nil || turn.ctx.Err() != nil {
		return sousmcp.GuestToolResult{}, errors.New("Guest tool call unavailable")
	}
	marker := turn.receipts.add(guestwork.MCPReceipt{PromptID: turn.id, CallID: c.ID, RequestID: requestID, Evidence: "acp_tool_result"})
	return sousmcp.GuestToolResult{Body: res.Result, Receipt: marker, Written: func() {
		d.signalToolReceipt(turn, marker, true)
	}}, nil
}

const sessionResultInstructions = `
- When the work is complete, call the report tool with one sentence (at most 120 characters) saying what changed and how you verified it, in the user's language.`

// launchText adds the run-mode work instructions right after the sealed
// brief of a launch turn. Later turns are sent unchanged. The parent has
// validated that the rest is empty or starts with "\n\n".
func launchText(input guestwork.PromptInput, cwd string) string {
	if input.BriefBytes == 0 {
		return input.Text
	}
	return input.Text[:input.BriefBytes] + "\n\n" + workInstructions(cwd) + sessionResultInstructions +
		"\n- Sous may send you more messages in later turns. They add to this task; they never replace it." +
		input.Text[input.BriefBytes:]
}

func (d *sessionDriver) prompt(ctx context.Context, cl promptSession, id uint64, input guestwork.PromptInput) *activePrompt {
	turnCtx, closeSide := context.WithCancel(ctx)
	t := &activePrompt{id: id, activity: make(chan struct{}, 1), ctx: turnCtx, closeSide: closeSide, sent: make(chan struct{}), finished: make(chan struct{})}
	d.replace(t)
	go func() {
		defer close(t.finished)
		defer t.closeSide()
		// Do not use turnCtx: a cancel request must wait for the old ACP
		// response instead of forgetting its correlation in the ACP client.
		pctx, stop := context.WithTimeout(ctx, promptTimeout)
		defer stop()
		reason, err := cl.PromptTurn(pctx, d.sessionID, launchText(input, d.cwd), func() { close(t.sent) })
		ended := "none"
		if err == nil {
			ended = reason
		}
		writeDiagnostic(guestwork.AgentTurnCode(int(t.messages.Load()), int(t.thoughts.Load()), int(t.tools.Load()), int(t.updates.Load()), ended))
		switch {
		case err == nil:
			t.out = guestwork.TurnOutput{Outcome: guestwork.TurnNormalEnd, StopReason: reason, Evidence: "acp_response", TranscriptTail: t.text.tail(reason)}
		case errors.Is(err, acp.ErrNotLoggedIn):
			t.out = guestwork.TurnOutput{Outcome: guestwork.TurnNotAccepted, Code: "not_logged_in"}
		case errors.Is(pctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded):
			t.err = errors.New("ACP prompt timed out without terminal evidence")
		default:
			t.err = errors.New("ACP prompt completion could not be established")
		}
	}()
	return t
}

type drainState struct {
	id      uint64
	stop    bool
	stopID  uint64
	written <-chan error
	timer   *time.Timer
}

func startDrain(cl promptSession, sid string, t *activePrompt, id uint64, stop bool) *drainState {
	t.closeSide()
	done := make(chan error, 1)
	go func() {
		select {
		case <-t.finished:
			done <- nil
			return
		case <-t.sent:
		}
		select {
		case <-t.finished:
			done <- nil
		default:
			done <- cl.Cancel(sid)
		}
	}()
	return &drainState{id: id, stop: stop, written: done, timer: time.NewTimer(drainTimeout)}
}

func (d *sessionDriver) run(ctx context.Context, cl promptSession) (bool, error) {
	ctx, stopReceive := context.WithCancel(ctx)
	defer stopReceive()
	incoming := make(chan guestwork.SessionFrame)
	go func() {
		defer close(incoming)
		for {
			f, err := d.peer.Receive(ctx)
			if err != nil {
				return
			}
			select {
			case incoming <- f:
			case <-ctx.Done():
				return
			}
		}
	}()
	var turn *activePrompt
	var finished <-chan struct{}
	var drain *drainState
	defer func() {
		if turn != nil {
			turn.closeSide()
		}
		if drain != nil {
			drain.timer.Stop()
		}
	}()
	flushReceipts := func() error {
		// Send already queued evidence before publishing a terminal boundary.
		for range len(d.receipts) {
			if err := d.peer.Notify(guestwork.MCPReturned, <-d.receipts); err != nil {
				return err
			}
		}
		return nil
	}
	var last uint64
	end := func() error {
		d.replace(nil)
		select {
		case <-turn.activity:
			if err := d.peer.Notify(guestwork.Checkpoint, guestwork.CheckpointNotice{PromptID: turn.id}); err != nil {
				return err
			}
		default:
		}
		last = turn.id
		if err := flushReceipts(); err != nil {
			return err
		}
		if turn.err != nil {
			return turn.err // no turn_end: we cannot tell whether ACP accepted it
		}
		out := turn.out
		if out.Outcome == guestwork.TurnNormalEnd && (drain != nil || out.StopReason == "cancelled") {
			out.Outcome, out.Cancelled, out.TranscriptTail = guestwork.TurnCancelDrained, true, ""
		}
		if err := d.peer.Reply(turn.id, guestwork.TurnEnd, out); err != nil {
			return err
		}
		if out.Outcome == guestwork.TurnNotAccepted {
			return nil
		}
		return d.peer.Notify(guestwork.Checkpoint, guestwork.CheckpointNotice{PromptID: turn.id})
	}
	replyDrain := func(out guestwork.ControlOutput) error {
		if err := d.peer.Reply(drain.id, guestwork.ControlResult, out); err != nil {
			return err
		}
		if drain.stopID != 0 {
			return d.peer.Reply(drain.stopID, guestwork.ControlResult, out)
		}
		return nil
	}
	for {
		var activity <-chan struct{}
		if turn != nil && finished != nil {
			activity = turn.activity
		}
		var written <-chan error
		var timeout <-chan time.Time
		if drain != nil {
			written, timeout = drain.written, drain.timer.C
			if written == nil && finished == nil {
				if err := end(); err != nil {
					return false, err
				}
				if drain.stop {
					if err := flushReceipts(); err != nil {
						return false, err
					}
				}
				if err := replyDrain(guestwork.ControlOutput{Drained: true}); err != nil {
					return false, err
				}
				if drain.stop {
					return true, nil
				}
				drain.timer.Stop()
				drain = nil
				turn = nil
			}
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-d.peer.Done():
			return false, d.peer.Err()
		case <-cl.Exited():
			return false, errors.New("ACP child exited")
		case <-activity:
			if err := d.peer.Notify(guestwork.Checkpoint, guestwork.CheckpointNotice{PromptID: turn.id}); err != nil {
				return false, err
			}
		case proof := <-d.receipts:
			if err := d.peer.Notify(guestwork.MCPReturned, proof); err != nil {
				return false, err
			}
		case <-timeout:
			_ = replyDrain(guestwork.ControlOutput{Code: "drain_timeout"})
			return false, errors.New("ACP drain timed out")
		case err := <-written:
			if err != nil {
				_ = replyDrain(guestwork.ControlOutput{Code: "cancel_failed"})
				return false, err
			}
			drain.written = nil
		case <-finished:
			finished = nil
			if drain == nil {
				if err := end(); err != nil {
					return false, err
				}
				turn = nil
			}
		case f, ok := <-incoming:
			if !ok {
				return false, d.peer.Err()
			}
			switch f.Type {
			case guestwork.Prompt:
				if turn != nil {
					if err := d.peer.Reply(f.ID, guestwork.TurnEnd, guestwork.TurnOutput{Outcome: guestwork.TurnNotAccepted, Code: "prompt_active"}); err != nil {
						return false, err
					}
					continue
				}
				var input guestwork.PromptInput
				if err := f.Decode(&input); err != nil {
					return false, err
				}
				turn = d.prompt(ctx, cl, f.ID, input)
				finished = turn.finished
			case guestwork.Control:
				var input guestwork.ControlInput
				if err := f.Decode(&input); err != nil {
					return false, err
				}
				stop := input.Action == "stop"
				switch {
				case drain != nil:
					// A second control can't start another cancel. A stop for
					// the current prompt still fences the whole incarnation.
					if stop && !drain.stop && input.PromptID == turn.id {
						drain.stop, drain.stopID = true, f.ID
					} else if err := d.peer.Reply(f.ID, guestwork.ControlResult, guestwork.ControlOutput{Code: "control_active"}); err != nil {
						return false, err
					}
				case stop && turn == nil && (input.PromptID == 0 || input.PromptID == last):
					if err := flushReceipts(); err != nil {
						return false, err
					}
					return true, d.peer.Reply(f.ID, guestwork.ControlResult, guestwork.ControlOutput{Drained: true})
				case turn == nil || input.PromptID != turn.id:
					if err := d.peer.Reply(f.ID, guestwork.ControlResult, guestwork.ControlOutput{Code: "stale_prompt"}); err != nil {
						return false, err
					}
				default:
					drain = startDrain(cl, d.sessionID, turn, f.ID, stop)
				}
			default:
				return false, errors.New("unexpected frame after Guest session setup")
			}
		}
	}
}

type sessionAdapter struct {
	agent guestwork.Agent
	caps  guestwork.SessionCapabilities
}

func verifiedSessionAdapter(start guestwork.StartSession) (sessionAdapter, string) {
	caps, enabled := guestwork.SessionProfile(start.Helper, start.Version, start.Run.Source)
	if !enabled {
		return sessionAdapter{}, "unsupported_profile"
	}
	a, _ := guestwork.AgentByID(start.Helper)
	if !a.HasInstalledVersion(start.Version) {
		return sessionAdapter{}, "adapter_unavailable"
	}
	return sessionAdapter{a, caps}, ""
}

func serveSession(ctx context.Context, peer *guestwork.SessionPeer) error {
	return serveSessionWithAdapter(ctx, peer, verifiedSessionAdapter)
}

func serveSessionWithAdapter(ctx context.Context, peer *guestwork.SessionPeer, resolve func(guestwork.StartSession) (sessionAdapter, string)) error {
	defer peer.Close()
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	go func() {
		select {
		case <-peer.Done():
			stop()
		case <-ctx.Done():
		}
	}()
	setup, cancelSetup := context.WithTimeout(ctx, setupTimeout)
	defer cancelSetup()
	frame, err := peer.Receive(setup)
	if err != nil {
		return err
	}
	if frame.Type != guestwork.SessionStart {
		return errors.New("expected Guest session start")
	}
	var start guestwork.StartSession
	if err := frame.Decode(&start); err != nil {
		return err
	}
	return startSession(ctx, setup, peer, frame.ID, start, resolve)
}

func startSession(ctx, setup context.Context, peer *guestwork.SessionPeer, id uint64, start guestwork.StartSession, resolve func(guestwork.StartSession) (sessionAdapter, string)) error {
	fail := func(code string) error {
		_ = peer.Reply(id, guestwork.SessionReady, guestwork.ReadySession{Code: code})
		return errors.New(code)
	}
	adapter, code := resolve(start)
	if code != "" {
		return fail(code)
	}
	a, caps := adapter.agent, adapter.caps
	r := &start.Run
	if err := validModelSource(a, r); err != nil || !validSessionScope(r) {
		return fail("invalid_scope")
	}
	if start.LoadSessionID != "" && !caps.Load {
		return fail("load_unsupported")
	}
	var relayURL, relayToken string
	d := &sessionDriver{peer: peer, receipts: make(chan guestwork.MCPReceipt, maxToolReceipts), receiptPath: receiptPath(a.ID, a.Version), cwd: r.Cwd}
	if r.Source == guestwork.SourceSous {
		var stop func()
		var err error
		relayURL, relayToken, stop, err = serveRelay(a.Wire, d.roundTrip)
		if err != nil {
			return fail("relay_failed")
		}
		defer stop()
	}
	// The Hub pins the real upstream model. Do not use its external name
	// as a local Codex tool profile: catalog entries such as gpt-6.2-sol
	// require a separate Code Mode host and expose no tools without it.
	// The opaque relay alias uses Codex's direct-tool fallback instead.
	localRun := *r
	if a.ID == guestwork.HelperCodex && r.Source == guestwork.SourceSous {
		localRun.Model = "sous"
	}
	env, err := agentEnv(a, &localRun, relayURL, relayToken)
	if err != nil {
		return fail("environment_failed")
	}
	ipc, err := sousmcp.ListenGuestIPC(ctx, r.Home, d.invokeMCP)
	if err != nil {
		return fail("mcp_failed")
	}
	defer ipc.Close()
	mcpEnv := []acp.EnvVar{{Name: sousmcp.GuestSocketEnv, Value: ipc.Path}, {Name: sousmcp.GuestTokenEnv, Value: ipc.Token}}
	servers := []acp.MCPServer{{Name: "sous", Command: guestDriverPath, Args: []string{"--guest-mcp"}, Env: mcpEnv}}
	if a.ID == guestwork.HelperCodex && r.Source == guestwork.SourceSous {
		if err := configureTaskCodexMCP(r.Home); err != nil {
			return fail("mcp_failed")
		}
		for _, v := range mcpEnv {
			env = append(env, v.Name+"="+v.Value)
		}
		// The native config owns this server. Do not also pass a competing
		// ACP declaration with Codex's default MCP approval mode.
		servers = nil
	}
	cl, err := acp.Start(setup, acp.Command{Path: a.ACP[0], Args: a.ACP[1:], Dir: r.Cwd, Env: env, IsolatedEnv: true, Lifetime: ctx}, acp.Callbacks{
		OnUpdate: d.update,
		OnPermission: func(_ context.Context, req acp.PermissionRequest) acp.Decision {
			d.mu.Lock()
			defer d.mu.Unlock()
			if d.active == nil || d.active.ctx.Err() != nil || d.sessionID != req.SessionID {
				return acp.Decision{}
			}
			return allow(req)
		},
	})
	if err != nil {
		writeACPDiagnostic(err.Error())
		return fail("adapter_start_failed")
	}
	closed := false
	defer func() {
		_ = cl.Close()
		writeACPDiagnostic(cl.Stderr())
		select {
		case <-cl.Exited():
			code := "lost"
			if closed {
				code = "closed"
			}
			_ = peer.Notify(guestwork.ProcessExit, guestwork.ExitNotice{Code: code})
		default:
		}
	}()
	cl.SetMCPServers(servers)
	var sess acp.Session
	if start.LoadSessionID != "" {
		sess, err = cl.LoadSession(setup, start.LoadSessionID, r.Cwd)
	} else {
		sess, err = cl.NewSession(setup, r.Cwd)
	}
	if err != nil {
		if errors.Is(err, acp.ErrNotLoggedIn) || acp.IsAuthRequired(err) {
			return fail("not_logged_in")
		}
		var rpc *acp.Error
		if start.LoadSessionID != "" && errors.As(err, &rpc) && rpc.Code == acp.CodeMethodNotFound {
			return fail("load_unsupported")
		}
		if start.LoadSessionID != "" {
			return fail("load_uncertain")
		}
		return fail("session_failed")
	}
	if !guestwork.ValidACPSessionID(sess.ID) {
		return fail("session_failed")
	}
	chooseMode(setup, cl, a, sess)
	if setup.Err() != nil {
		return fail("setup_timeout")
	}
	d.mu.Lock()
	d.sessionID = sess.ID
	d.mu.Unlock()
	if err := peer.Reply(id, guestwork.SessionReady, guestwork.ReadySession{SessionID: sess.ID, Loaded: start.LoadSessionID != ""}); err != nil {
		return err
	}
	closed, err = d.run(ctx, cl)
	return err
}

func writeACPDiagnostic(stderr string) { writeDiagnostic(acpStderrCode(stderr)) }

// writeDiagnostic emits one record only if the host allowlist accepts it.
func writeDiagnostic(code string) {
	var tail guestwork.AgentDiagnosticTail
	tail.Record(code)
	_, _ = os.Stderr.WriteString(tail.String())
}

func acpStderrCode(stderr string) string {
	text := strings.ToLower(stderr)
	switch {
	case text == "":
		return ""
	case strings.Contains(text, "unauthorized"), strings.Contains(text, "authentication"), strings.Contains(text, "not logged in"):
		return "acp_stderr_auth"
	case strings.Contains(text, "connection refused"), strings.Contains(text, "connection reset"), strings.Contains(text, "timed out"):
		return "acp_stderr_network"
	case strings.Contains(text, "permission denied"), strings.Contains(text, "operation not permitted"):
		return "acp_stderr_permission"
	default:
		return "acp_stderr_unclassified"
	}
}

var (
	agentHome = regexp.MustCompile(`^/home/sousa[0-9a-f]{24}$`)
)

func sessionCopyPath(cwd, home string) bool {
	return agentHome.MatchString(home) && (guestwork.IsWritablePrivateCopyPath(cwd) ||
		cwd == filepath.Join("/var/lib/sous/readonly-agents", filepath.Base(home), "project"))
}

func validSessionScope(r *guestwork.AgentRun) bool {
	// The trusted runner chooses both before exec; a Start payload cannot
	// move the ACP child to a different copy or credential directory.
	cwd, err := os.Getwd()
	if err != nil || r.Cwd != cwd || r.Home != os.Getenv("HOME") || !sessionCopyPath(cwd, r.Home) {
		return false
	}
	info, err := os.Lstat(r.Home)
	return err == nil && info.IsDir() && info.Mode().Perm() == 0o700
}

func runGuestMCP(ctx context.Context) error {
	path, token := os.Getenv(sousmcp.GuestSocketEnv), os.Getenv(sousmcp.GuestTokenEnv)
	if !filepath.IsAbs(path) || len(token) != 64 {
		return errors.New("missing private MCP endpoint")
	}
	return sousmcp.ServeGuest(ctx, os.Stdin, os.Stdout, sousmcp.GuestIPCClient(path, token))
}
