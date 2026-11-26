package guestwork

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"slices"
	"strings"
	"testing"
	"time"
)

func peers(t *testing.T) (*SessionPeer, *SessionPeer) {
	t.Helper()
	a, b := net.Pipe()
	parent := NewSessionPeer(ParentSide, a, a, func() { a.Close() })
	guest := NewSessionPeer(GuestSide, b, b, func() { b.Close() })
	t.Cleanup(parent.Close)
	t.Cleanup(guest.Close)
	return parent, guest
}

func orderedPeers(t *testing.T) (*SessionPeer, *SessionPeer) {
	t.Helper()
	a, b := net.Pipe()
	deadline := time.Now().Add(5 * time.Second)
	if err := a.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	if err := b.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	parent := NewOrderedParentSessionPeer(a, a, func() { a.Close() })
	guest := NewSessionPeer(GuestSide, b, b, func() { b.Close() })
	t.Cleanup(parent.Close)
	t.Cleanup(guest.Close)
	return parent, guest
}

func TestOrderedParentReceivesReceiptsAndTurnBoundariesInWireOrder(t *testing.T) {
	t.Run("normal", func(t *testing.T) { testOrderedParentReceiptOrder(t, false) })
	t.Run("cancelled", func(t *testing.T) { testOrderedParentReceiptOrder(t, true) })
}

func testOrderedParentReceiptOrder(t *testing.T, cancelled bool) {
	t.Helper()
	p, g := orderedPeers(t)
	ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	begin := func(peer *SessionPeer, kind FrameType, payload any) *SessionCall {
		t.Helper()
		c, err := peer.Begin(kind, payload)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	receive := func(peer *SessionPeer, kind FrameType, id uint64) {
		t.Helper()
		f, err := peer.Receive(ctx)
		if err != nil || f.Type != kind || f.ID != id {
			t.Fatalf("receive %s/%d: got %+v, %v", kind, id, f, err)
		}
	}
	start := begin(p, SessionStart, StartSession{Helper: "codex", Version: "2.10.0", Run: AgentRun{Source: SourceSous}})
	receive(g, SessionStart, start.ID)
	if err := g.Reply(start.ID, SessionReady, ReadySession{SessionID: "acp-session"}); err != nil {
		t.Fatal(err)
	}
	var ready ReadySession
	if err := start.Wait(ctx, &ready); err != nil || ready.SessionID != "acp-session" {
		t.Fatalf("ordered parent startup no longer supports Wait: %+v, %v", ready, err)
	}
	prompt := begin(p, Prompt, PromptInput{Text: "one"})
	receive(g, Prompt, prompt.ID)
	control := begin(p, Control, ControlInput{Action: "cancel", PromptID: prompt.ID})
	receive(g, Control, control.ID)
	tool := func(id string) *SessionCall {
		t.Helper()
		c := begin(g, MCPCall, MCPInput{PromptID: prompt.ID, Call: GuestCall{Name: "inbox", Args: json.RawMessage(`{"request_id":"` + id + `"}`)}})
		receive(p, MCPCall, c.ID)
		return c
	}
	first, middle, late, failed := tool("first"), tool("middle"), tool("late"), tool("failed")
	proof := MCPReceipt{PromptID: prompt.ID, CallID: first.ID, RequestID: "first", Evidence: "acp_tool_result"}
	notify := func(value MCPReceipt) {
		t.Helper()
		if err := g.Notify(MCPReturned, value); err != nil {
			t.Fatal(err)
		}
	}
	notify(proof) // No result has been sent yet.
	for _, c := range []*SessionCall{first, middle, late, failed} {
		result := MCPOutput{Result: json.RawMessage(`{"items":[]}`)}
		if c == failed {
			result = MCPOutput{Code: "unavailable"}
		}
		if err := p.Reply(c.ID, MCPResult, result); err != nil {
			t.Fatal(err)
		}
		if err := c.Wait(ctx, new(MCPOutput)); err != nil {
			t.Fatal(err)
		}
	}
	for _, wrong := range []MCPReceipt{
		{PromptID: control.ID, CallID: first.ID, RequestID: "first", Evidence: "acp_tool_result"},
		{PromptID: prompt.ID, CallID: 100, RequestID: "first", Evidence: "acp_tool_result"},
		{PromptID: prompt.ID, CallID: first.ID, RequestID: "wrong", Evidence: "acp_tool_result"},
		{PromptID: prompt.ID, CallID: failed.ID, RequestID: "failed", Evidence: "acp_tool_result"},
	} {
		notify(wrong)
	}
	notify(proof)
	notify(proof) // The transport accepts the original proof only once.
	terminal := TurnOutput{Outcome: TurnNormalEnd, StopReason: "end_turn", Evidence: "acp_response"}
	drain := ControlOutput{Code: "stale_prompt"}
	if cancelled {
		terminal.Outcome, terminal.Cancelled = TurnCancelDrained, true
		drain = ControlOutput{Drained: true}
	}
	if err := g.Reply(prompt.ID, TurnEnd, terminal); err != nil {
		t.Fatal(err)
	}
	middleProof := MCPReceipt{PromptID: prompt.ID, CallID: middle.ID, RequestID: "middle", Evidence: "acp_tool_result"}
	notify(middleProof)
	if err := g.Reply(control.ID, ControlResult, drain); err != nil {
		t.Fatal(err)
	}
	if err := prompt.Wait(ctx, new(TurnOutput)); err == nil || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Wait on an ordered TurnEnd should fail immediately, got %v", err)
	}
	if err := control.Wait(ctx, new(ControlOutput)); err == nil || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Wait on an ordered ControlResult should fail immediately, got %v", err)
	}
	want := []struct {
		kind  FrameType
		id    uint64
		proof MCPReceipt
	}{
		{kind: MCPReturned, proof: proof},
		{kind: TurnEnd, id: prompt.ID},
		{kind: MCPReturned, proof: middleProof},
		{kind: ControlResult, id: control.ID},
	}
	for _, step := range want {
		f, err := p.Receive(ctx)
		if err != nil || f.Type != step.kind || f.ID != step.id {
			t.Fatalf("receive %s/%d: got %+v, %v", step.kind, step.id, f, err)
		}
		if f.Type == MCPReturned {
			var got MCPReceipt
			if err := f.Decode(&got); err != nil || got != step.proof {
				t.Fatalf("got unmatched receipt %+v, %v", got, err)
			}
		}
	}
	next := begin(p, Prompt, PromptInput{Text: "next"})
	receive(g, Prompt, next.ID)
	proof.CallID, proof.RequestID = late.ID, "late"
	notify(proof) // Still belongs to the previous turn, not the active one.
	f, err := p.Receive(ctx)
	var got MCPReceipt
	if err != nil || f.Type != MCPReturned || f.Decode(&got) != nil || got != proof {
		t.Fatalf("lost late receipt: %+v, %v", f, err)
	}
	if err := g.Reply(next.ID, TurnEnd, TurnOutput{Outcome: TurnNormalEnd, StopReason: "end_turn", Evidence: "acp_response"}); err != nil {
		t.Fatal(err)
	}
	g.Close()
	select {
	case <-p.Done():
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	receive(p, TurnEnd, next.ID) // Clean EOF must not discard a queued terminal.
	if _, err := p.Receive(ctx); !errors.Is(err, io.EOF) {
		t.Fatalf("expected EOF after the terminal frame, got %v", err)
	}
}

func TestOrderedParentRejectsMismatchedReplies(t *testing.T) {
	for _, tc := range []struct {
		name    string
		kind    FrameType
		id      uint64
		payload any
	}{
		{"unknown-prompt-id", TurnEnd, 2, TurnOutput{Outcome: TurnNormalEnd, StopReason: "end_turn", Evidence: "acp_response"}},
		{"wrong-reply-type", ControlResult, 1, ControlOutput{Drained: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, g := orderedPeers(t)
			if c, err := p.Begin(Prompt, PromptInput{Text: "test"}); err != nil || c.ID != 1 {
				t.Fatalf("begin prompt: %v, %v", c, err)
			}
			f, err := makeSessionFrame(tc.kind, tc.id, tc.payload)
			if err != nil {
				t.Fatal(err)
			}
			if err := Encode(g.w, f); err != nil { // bypass the sender's correlation guard
				t.Fatal(err)
			}
			ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
			defer stop()
			if f, err := p.Receive(ctx); err == nil || !strings.Contains(err.Error(), "unexpected Guest correlation ID") {
				t.Fatalf("mismatched frame reached ordered receive: %+v, %v", f, err)
			}
		})
	}
}

func TestSessionPeerTransportCloseReleasesWaiters(t *testing.T) {
	for name, open := range map[string]func(*testing.T) (*SessionPeer, *SessionPeer){"legacy": peers, "ordered": orderedPeers} {
		t.Run(name, func(t *testing.T) {
			p, g := open(t)
			ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
			defer stop()
			started, results := make(chan struct{}, 3), make(chan error, 3)
			waits := 1 // The Receive loop.
			beginWait := func(kind FrameType, payload, out any) uint64 {
				t.Helper()
				call, err := p.Begin(kind, payload)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := g.Receive(ctx); err != nil {
					t.Fatal(err)
				}
				waits++
				go func() {
					started <- struct{}{}
					results <- call.Wait(ctx, out)
				}()
				return call.ID
			}
			if name == "legacy" {
				id := beginWait(Prompt, PromptInput{Text: "test"}, new(TurnOutput))
				beginWait(Control, ControlInput{Action: "cancel", PromptID: id}, new(ControlOutput))
			} else {
				beginWait(SessionStart, StartSession{Helper: "codex", Version: "2.10.0", Run: AgentRun{Source: SourceSous}}, new(ReadySession))
			}
			go func() {
				started <- struct{}{}
				_, err := p.Receive(ctx)
				results <- err
			}()
			for range waits {
				<-started
			}
			g.Close() // Terminate the transport without replying or cancelling ctx.
			for range waits {
				select {
				case err := <-results:
					if !errors.Is(err, io.EOF) {
						t.Fatalf("waiter did not return the transport error: %v", err)
					}
				case <-ctx.Done():
					t.Fatal("waiter did not return after transport close")
				}
			}
		})
	}
}

func TestOrderedParentRejectsUnknownFrame(t *testing.T) {
	p, g := orderedPeers(t)
	if err := Encode(g.w, SessionFrame{Version: SessionVersion, Type: "unknown", Payload: json.RawMessage(`{}`)}); err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	if f, err := p.Receive(ctx); err == nil || !strings.Contains(err.Error(), "invalid Guest frame type") {
		t.Fatalf("unknown frame reached ordered receive: %+v, %v", f, err)
	}
	select {
	case <-p.Done():
	case <-ctx.Done():
		t.Fatal("unknown frame did not close the transport")
	}
}

func TestSessionPeerCorrelatesOutOfOrderAndAcrossDirections(t *testing.T) {
	p, g := peers(t)
	ctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	prompt, err := p.Begin(Prompt, PromptInput{Text: "test"})
	if err != nil {
		t.Fatal(err)
	}
	call, err := g.Begin(MCPCall, MCPInput{PromptID: prompt.ID, Call: GuestCall{Name: "ask", Args: json.RawMessage(`{"request_id":"one","question":"test?","wait":true,"deadline":1234,"on_expire":"close"}`)}})
	if err != nil {
		t.Fatal(err)
	}
	if call.ID != prompt.ID {
		t.Fatal("fixture expected equal IDs in opposite directions")
	}
	model, err := g.Begin(ModelRequest, ModelInput{PromptID: prompt.ID, Path: "/v1/models"})
	if err != nil {
		t.Fatal(err)
	}
	f, err := g.Receive(ctx)
	if err != nil || f.Type != Prompt {
		t.Fatalf("guest: %+v %v", f, err)
	}
	for _, want := range []FrameType{MCPCall, ModelRequest} {
		f, err := p.Receive(ctx)
		if err != nil || f.Type != want {
			t.Fatalf("parent: %+v %v", f, err)
		}
	}
	if err := p.Reply(model.ID, ModelReply, ModelOutput{Status: 200, Body: "model"}); err != nil {
		t.Fatal(err)
	}
	if err := g.Reply(prompt.ID, TurnEnd, TurnOutput{Outcome: TurnNormalEnd, StopReason: "end_turn", Evidence: "acp_response"}); err != nil {
		t.Fatal(err)
	}
	var out ModelOutput
	if err := model.Wait(ctx, &out); err != nil || out.Body != "model" {
		t.Fatalf("model: %+v %v", out, err)
	}
	var turn TurnOutput
	if err := prompt.Wait(ctx, &turn); err != nil || turn.Evidence != "acp_response" {
		t.Fatalf("prompt: %+v %v", turn, err)
	}
	if err := p.Reply(call.ID, MCPResult, MCPOutput{Result: json.RawMessage(`{"state":"answered"}`)}); err != nil {
		t.Fatal(err)
	}
	var ans MCPOutput
	if err := call.Wait(ctx, &ans); err != nil || !strings.Contains(string(ans.Result), "answered") {
		t.Fatalf("ask: %+v %v", ans, err)
	}
}

func TestBeginBoundRegistersBeforeAnyGuestCallback(t *testing.T) {
	p, g := peers(t)
	ctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	denied := errors.New("stale runtime epoch")
	if call, err := p.BeginBound(Prompt, PromptInput{Text: "must not send"}, func(uint64) error { return denied }); call != nil || !errors.Is(err, denied) {
		t.Fatalf("rejected binding sent a frame: %v %v", call, err)
	}
	bound := make(chan uint64, 1)
	checked := make(chan bool, 1)
	go func() {
		f, err := g.Receive(ctx)
		if err != nil {
			checked <- false
			return
		}
		select {
		case id := <-bound:
			checked <- f.Type == Prompt && f.ID == id && id == 2
		default:
			checked <- false
		}
	}()
	call, err := p.BeginBound(Prompt, PromptInput{Text: "send"}, func(id uint64) error { bound <- id; return nil })
	if err != nil {
		t.Fatal(err)
	}
	select {
	case ok := <-checked:
		if !ok || call.ID != 2 {
			t.Fatalf("Guest observed an unbound prompt: ID=%d, registered=%t", call.ID, ok)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func TestWaitTimeoutDoesNotRebindLateReply(t *testing.T) {
	p, g := peers(t)
	ctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	first, err := p.Begin(Prompt, PromptInput{Text: "old"})
	if err != nil {
		t.Fatal(err)
	}
	expired, cancel := context.WithCancel(ctx)
	cancel()
	if err := first.Wait(expired, new(TurnOutput)); err == nil {
		t.Fatal("expected local timeout")
	}
	second, err := p.Begin(Prompt, PromptInput{Text: "new"})
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := g.Receive(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if err := g.Reply(first.ID, TurnEnd, TurnOutput{Outcome: TurnNormalEnd, StopReason: "end_turn", Evidence: "acp_response", Summary: "old"}); err != nil {
		t.Fatal(err)
	}
	if err := g.Reply(second.ID, TurnEnd, TurnOutput{Outcome: TurnNormalEnd, StopReason: "end_turn", Evidence: "acp_response", Summary: "new"}); err != nil {
		t.Fatal(err)
	}
	var out TurnOutput
	if err := second.Wait(ctx, &out); err != nil || out.Summary != "new" {
		t.Fatalf("second: %+v %v", out, err)
	}
}

func TestSessionPeerRejectsMalformedFramesAndCloses(t *testing.T) {
	for name, wire := range map[string]string{
		"version":           `{"version":2,"type":"prompt","id":1,"payload":{"text":"x"}}` + "\n",
		"unknown-type":      `{"version":1,"type":"execute","id":1,"payload":{}}` + "\n",
		"wrong-direction":   `{"version":1,"type":"checkpoint","id":0,"payload":{"prompt_id":1}}` + "\n",
		"unknown-field":     `{"version":1,"type":"prompt","id":1,"payload":{"text":"x","project":"cross"}}` + "\n",
		"wrong-case":        `{"version":1,"type":"prompt","id":1,"payload":{"Text":"x"}}` + "\n",
		"duplicate":         `{"version":1,"type":"prompt","id":1,"payload":{"text":"x","text":"y"}}` + "\n",
		"trailing":          `{"version":1,"type":"prompt","id":1,"payload":{"text":"x"}} {}` + "\n",
		"unsolicited-reply": `{"version":1,"type":"model_reply","id":1,"payload":{"status":200,"type":"text/plain","body":"ok"}}` + "\n",
		"unterminated":      `{"version":1,"type":"prompt","id":1,"payload":{"text":"x"}}`,
		"oversize":          strings.Repeat(" ", MaxSessionFrame) + "\n",
	} {
		t.Run(name, func(t *testing.T) {
			a, b := net.Pipe()
			p := NewSessionPeer(GuestSide, a, a, func() { a.Close() })
			defer p.Close()
			go func() { _, _ = b.Write([]byte(wire)); b.Close() }()
			select {
			case <-p.Done():
				if p.Err() == nil || p.Err().Error() == "EOF" {
					t.Fatalf("should reject, got %v", p.Err())
				}
			case <-time.After(5 * time.Second):
				t.Fatal("invalid frame did not close peer")
			}
		})
	}
}

func TestUnknownVersionWritesRefusalThenCloses(t *testing.T) {
	for _, side := range []SessionSide{ParentSide, GuestSide} {
		a, b := net.Pipe()
		p := NewSessionPeer(side, a, a, func() { a.Close() })
		t.Cleanup(p.Close)
		t.Cleanup(func() { b.Close() })
		if err := b.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
			t.Fatal(err)
		}
		// A new envelope may have fields that v1 cannot interpret.
		if _, err := io.WriteString(b, `{"version":50,"type":"future","id":1,"payload":{},"added":true}`+"\n"); err != nil {
			t.Fatal(err)
		}
		s := SessionScanner(b)
		if !s.Scan() {
			t.Fatalf("missing terminal refusal: %v", s.Err())
		}
		var f SessionFrame
		var notice ProtocolErrorNotice
		if err := StrictObject(s.Bytes(), &f); err != nil {
			t.Fatal(err)
		}
		if err := f.Decode(&notice); err != nil {
			t.Fatal(err)
		}
		if f.Type != ProtocolError || f.Version != versionErrorWire || f.ID != 0 || notice.Code != "unsupported_version" || notice.SupportedVersion != SessionVersion {
			t.Fatalf("unexpected refusal: %+v %+v", f, notice)
		}
		if s.Scan() || s.Err() != nil || !errors.Is(p.Err(), ErrUnsupportedSessionVersion) {
			t.Fatalf("refusal did not end stream: %v %v", s.Err(), p.Err())
		}
	}
}

func TestVersionRefusalWithoutReaderStillCloses(t *testing.T) {
	a, b := net.Pipe()
	p := NewSessionPeer(GuestSide, a, a, func() { a.Close() })
	defer p.Close()
	defer b.Close()
	if _, err := io.WriteString(b, `{"version":2,"type":"start","id":1,"payload":{}}`+"\n"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-p.Done():
		if !errors.Is(p.Err(), ErrUnsupportedSessionVersion) {
			t.Fatal(p.Err())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("version refusal blocked on a non-reading peer")
	}
}

func TestReceivingVersionRefusalDoesNotReply(t *testing.T) {
	a, b := net.Pipe()
	p := NewSessionPeer(ParentSide, a, a, func() { a.Close() })
	defer p.Close()
	defer b.Close()
	if err := b.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := WriteSessionVersionError(b); err != nil {
		t.Fatal(err)
	}
	var buf [1]byte
	if n, err := b.Read(buf[:]); n != 0 || !errors.Is(err, io.EOF) || !errors.Is(p.Err(), ErrUnsupportedSessionVersion) {
		t.Fatalf("terminal refusal unexpectedly received a response: %d %v %v", n, err, p.Err())
	}
}

func TestModelReplyCarriesRawHTTPAndNoQuotaInstruction(t *testing.T) {
	f, err := makeSessionFrame(ModelReply, 1, ModelOutput{Status: 429, Type: "application/json", Body: `{"error":{"message":"429 retry after 500"}}`})
	if err != nil {
		t.Fatal(err)
	}
	if validSessionFrame(f, ParentSide) != nil || validSessionFrame(f, GuestSide) == nil {
		t.Fatal("only the parent can relay an HTTP reply")
	}
	f.Payload = json.RawMessage(`{"status":429,"type":"application/json","body":"{}","throttle":{"retry_after_ms":500}}`)
	if validSessionFrame(f, ParentSide) == nil {
		t.Fatal("admitted a quota instruction into the Guest protocol")
	}
}

func TestACPSessionIDMustBePersistableInV1Ledger(t *testing.T) {
	for _, id := range []string{"private:opaque/1", strings.Repeat("x", 256), "embedded space", "tab\t", "nonbreaking space", strings.Repeat("x", 257)} {
		start, err := makeSessionFrame(SessionStart, 1, StartSession{Helper: "codex", Version: "2.10.0", Run: AgentRun{Source: SourceSous}, LoadSessionID: id})
		if err != nil {
			t.Fatal(err)
		}
		ready, err := makeSessionFrame(SessionReady, 1, ReadySession{SessionID: id, Loaded: true})
		if err != nil {
			t.Fatal(err)
		}
		want := id == "private:opaque/1" || id == strings.Repeat("x", 256)
		if (validSessionFrame(start, ParentSide) == nil) != want || (validSessionFrame(ready, GuestSide) == nil) != want {
			t.Fatalf("ledger-incompatible ACP ID admitted or valid ID rejected (length=%d, want=%t)", len(id), want)
		}
	}
}

func TestTurnEndRequiresExplicitAndConsistentEvidence(t *testing.T) {
	for _, tc := range []struct {
		payload string
		valid   bool
	}{
		{`{"outcome":"normal_end","stop_reason":"end_turn","evidence":"acp_response"}`, true},
		{`{"outcome":"cancel_drained","stop_reason":"end_turn","evidence":"acp_response","cancelled":true}`, true},
		{`{"outcome":"not_accepted","code":"not_logged_in"}`, true},
		{`{"stop_reason":"end_turn","evidence":"acp_response"}`, false},
		{`{"outcome":"not_accepted","code":"timeout"}`, false},
		{`{"outcome":"not_accepted","code":"prompt_active","evidence":"acp_response"}`, false},
		{`{"outcome":"normal_end","stop_reason":"end_turn"}`, false},
		{`{"outcome":"normal_end","stop_reason":"cancelled","evidence":"acp_response"}`, false},
		{`{"outcome":"cancel_drained","stop_reason":"cancelled","evidence":"acp_response"}`, false},
	} {
		f := SessionFrame{Version: SessionVersion, Type: TurnEnd, ID: 1, Payload: json.RawMessage(tc.payload)}
		if err := validSessionFrame(f, GuestSide); (err == nil) != tc.valid {
			t.Errorf("turn_end %s: %v", tc.payload, err)
		}
	}
}

func TestMCPReturnedRequiresCorrelatedResultEvidence(t *testing.T) {
	for _, tc := range []struct {
		payload string
		valid   bool
	}{
		{`{"prompt_id":1,"call_id":2,"request_id":"inbox-one","evidence":"acp_tool_result"}`, true},
		{`{"prompt_id":1,"call_id":2}`, false},
		{`{"call_id":2,"request_id":"inbox-one","evidence":"acp_tool_result"}`, false},
		{`{"prompt_id":1,"request_id":"inbox-one","evidence":"acp_tool_result"}`, false},
		{`{"prompt_id":1,"call_id":2,"evidence":"acp_tool_result"}`, false},
		{`{"prompt_id":1,"call_id":2,"request_id":"inbox-one","evidence":"shim_write"}`, false},
		{`{"prompt_id":1,"call_id":2,"request_id":"inbox one","evidence":"acp_tool_result"}`, false},
		{`{"prompt_id":1,"call_id":2,"request_id":"inbox-one","evidence":"acp_tool_result","agent":"other"}`, false},
	} {
		f := SessionFrame{Version: SessionVersion, Type: MCPReturned, Payload: json.RawMessage(tc.payload)}
		if err := validSessionFrame(f, GuestSide); (err == nil) != tc.valid {
			t.Errorf("mcp_returned %s: %v", tc.payload, err)
		}
	}
}

func TestSessionCapabilitiesFailClosed(t *testing.T) {
	c := SessionCapabilities{MCP: true, MultiTurn: true, Cancel: true, Load: true, AcceptResponse: true}
	if !c.Enabled() || !slices.Equal(c.DeliveryModes(), []string{"queue", "interrupt"}) {
		t.Fatalf("base capability should enable queue and interrupt only: %+v", c.DeliveryModes())
	}
	c.MCPReceipt = true
	if !c.Enabled() || !slices.Equal(c.DeliveryModes(), []string{"queue", "piggyback", "interrupt"}) {
		t.Fatalf("receipt capability should add piggyback: %+v", c.DeliveryModes())
	}
	c.Load = false
	c.FreshRecovery = true
	if !c.Enabled() {
		t.Fatal("fresh recovery should satisfy the base recovery gate")
	}
	c.MCP = false
	if c.Enabled() || len(c.DeliveryModes()) != 0 {
		t.Fatal("missing base capability must close every mode")
	}
}

func TestSessionProfileOnlyEnablesQualifiedCodex(t *testing.T) {
	want := SessionCapabilities{MCP: true, MCPReceipt: true, MultiTurn: true, Cancel: true, Load: true, AcceptResponse: true}
	got, ok := SessionProfile("codex", "2.10.0", SourceSous)
	if !ok || got != want || !slices.Equal(got.DeliveryModes(), []string{"queue", "piggyback", "interrupt"}) {
		t.Fatalf("qualified profile: %+v, enabled=%t", got, ok)
	}
	if len(verifiedSessionProfiles) != 1 {
		t.Fatal("unexpected qualified profiles; update the test with the qualification evidence")
	}
	for _, p := range []adapterProfile{
		{"codex", "2.10.1", SourceSous},
		{"codex", "", SourceSous},
		{"codex", "2.10.0", SourceAccount},
		{"codex", "2.10.0", "fake"},
		{"claude", claudeVersion, SourceSous},
	} {
		if caps, ok := SessionProfile(p.helper, p.version, p.source); ok || len(caps.DeliveryModes()) != 0 {
			t.Errorf("unverified profile %+v admitted: %+v", p, caps)
		}
	}
}

func TestGuestToolIdentityAndValidation(t *testing.T) {
	for name, cases := range map[string][]string{
		"report": {`{"request_id":"one","summary":"test","authority":"instruction"}`, `{"request_id":"one","summary":"test","from":"sup"}`, `{"request_id":"one","summary":"a","summary":"b"}`},
		"ask":    {`{"request_id":"one","question":"test","deadline":1,"on_expire":"close"}`, `{"request_id":"one","question":"test","wait":false,"deadline":1,"on_expire":"close","to":"user"}`, `{"request_id":"one","question":"test","wait":false,"deadline":1,"on_expire":"close","options":["yes"," yes "]}`},
		"inbox":  {`{"request_id":"one","cwd":"/"}`, `{"request_id":"one","ack_ids":["id","id"]}`, `{"request_id":"one","limit":51}`},
	} {
		for _, args := range cases {
			if (GuestCall{Name: name, Args: json.RawMessage(args)}).Validate() == nil {
				t.Errorf("accepted %s: %s", name, args)
			}
		}
	}
}

func TestPromptInputBriefBytes(t *testing.T) {
	for raw, ok := range map[string]bool{
		`{"text":"简报"}`:                              true,
		`{"text":"简报","brief_bytes":6}`:              true,
		`{"text":"简报\n\n消息","brief_bytes":6}`:        true,
		`{"text":"简报\n\n消息","brief_bytes":3}`:        false, // rest does not start with the separator
		`{"text":"简报\n\n消息","brief_bytes":2}`:        false, // splits a rune
		`{"text":"简报","brief_bytes":7}`:              false,
		`{"text":"简报","brief_bytes":-1}`:             false,
		`{"text":"  \n\n简报","brief_bytes":2}`:        false, // blank brief
		`{"text":"简报","brief_bytes":6,"extra":true}`: false,
	} {
		f, err := makeSessionFrame(Prompt, 1, PromptInput{Text: "x"})
		if err != nil {
			t.Fatal(err)
		}
		f.Payload = json.RawMessage(raw)
		if err := validSessionFrame(f, ParentSide); (err == nil) != ok {
			t.Errorf("prompt %s err = %v, want ok=%t", raw, err, ok)
		}
	}
}
