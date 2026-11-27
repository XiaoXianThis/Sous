package guestwork

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	SessionVersion     = 1
	MaxSessionFrame    = MaxFrame
	versionErrorWire   = 1 // fixed across session versions
	versionErrorBudget = time.Second
	maxPending         = 32
	maxEvents          = 16
	maxEventBytes      = 16 << 20
)

type SessionSide uint8

const (
	ParentSide SessionSide = iota + 1
	GuestSide
)

type FrameType string

const (
	SessionStart  FrameType = "start"
	SessionReady  FrameType = "ready"
	Prompt        FrameType = "prompt"
	Control       FrameType = "control"
	ControlResult FrameType = "control_result"
	TurnEnd       FrameType = "turn_end"
	ModelRequest  FrameType = "model_request"
	ModelReply    FrameType = "model_reply"
	MCPCall       FrameType = "mcp_call"
	MCPResult     FrameType = "mcp_result"
	MCPReturned   FrameType = "mcp_returned"
	Checkpoint    FrameType = "checkpoint"
	ProcessExit   FrameType = "process_exit"
	ProtocolError FrameType = "protocol_error"
)

var ErrUnsupportedSessionVersion = errors.New("unsupported Guest session version")

type ProtocolErrorNotice struct {
	Code             string `json:"code"`
	SupportedVersion int    `json:"supported_version"`
}

// IDs are local to the initiating side; never use them as business keys.
// Payload is one concrete struct from the protocol table below.
type SessionFrame struct {
	Version int             `json:"version"`
	Type    FrameType       `json:"type"`
	ID      uint64          `json:"id"`
	Payload json.RawMessage `json:"payload"`
}

type StartSession struct {
	Helper        string   `json:"helper"`
	Version       string   `json:"adapter_version"`
	Run           AgentRun `json:"run"`
	LoadSessionID string   `json:"load_session_id,omitempty"`
}

type ReadySession struct {
	SessionID string `json:"session_id,omitempty"` // private ACP ID, not a route
	Loaded    bool   `json:"loaded,omitempty"`
	Code      string `json:"code,omitempty"`
}

type PromptInput struct {
	Text string `json:"text"` // authoritative input assembled and validated by parent
	// BriefBytes is set only on the launch turn: Text[:BriefBytes] is the
	// sealed brief, after which the Guest adds its own work instructions.
	BriefBytes int `json:"brief_bytes,omitempty"`
}

type ControlInput struct {
	Action   string `json:"action"`    // cancel|stop
	PromptID uint64 `json:"prompt_id"` // 0 only for idle stop
}

type ControlOutput struct {
	Code    string `json:"code,omitempty"`
	Drained bool   `json:"drained"` // only the ACP prompt, never the copy or process tree
}

type TurnOutcome string

const (
	TurnNormalEnd     TurnOutcome = "normal_end"
	TurnCancelDrained TurnOutcome = "cancel_drained"
	TurnNotAccepted   TurnOutcome = "not_accepted"
)

type TurnOutput struct {
	Outcome        TurnOutcome `json:"outcome"`
	Code           string      `json:"code,omitempty"`
	StopReason     string      `json:"stop_reason,omitempty"`
	Summary        string      `json:"summary,omitempty"` // legacy Guest ACP transcript; not a result
	TranscriptTail string      `json:"transcript_tail,omitempty"`
	Evidence       string      `json:"evidence,omitempty"`  // acp_response, never inferred from a pipe write
	Cancelled      bool        `json:"cancelled,omitempty"` // true only for cancel_drained
}

type ModelInput struct {
	PromptID uint64 `json:"prompt_id"`
	Path     string `json:"path"`
	Body     string `json:"body,omitempty"`
}

// ModelOutput is the HTTP response the Guest relays unchanged. The host
// handles quota accounting and upstream observations before sending this frame.
type ModelOutput struct {
	Status int    `json:"status"`
	Type   string `json:"type"`
	Body   string `json:"body"`
}

type MCPInput struct {
	PromptID uint64    `json:"prompt_id"`
	Call     GuestCall `json:"call"`
}

type MCPOutput struct {
	Result json.RawMessage `json:"result,omitempty"`
	Code   string          `json:"code,omitempty"`
}

type MCPReceipt struct {
	PromptID  uint64 `json:"prompt_id"`  // turn ID on this connection
	CallID    uint64 `json:"call_id"`    // transport ID of mcp_call
	RequestID string `json:"request_id"` // MCP business request ID
	Evidence  string `json:"evidence"`   // acp_tool_result, not a pipe write
}

type CheckpointNotice struct {
	PromptID uint64 `json:"prompt_id"` // active-turn activity or terminal sampling trigger, NOT a manifest
}

type ExitNotice struct {
	Code string `json:"code"` // applies to the immediate ACP child only
}

type frameRule struct {
	side  SessionSide
	reply FrameType
	res   bool
	typ   any
}

var sessionRules = map[FrameType]frameRule{
	SessionStart:  {ParentSide, SessionReady, false, StartSession{}},
	SessionReady:  {GuestSide, "", true, ReadySession{}},
	Prompt:        {ParentSide, TurnEnd, false, PromptInput{}},
	TurnEnd:       {GuestSide, "", true, TurnOutput{}},
	Control:       {ParentSide, ControlResult, false, ControlInput{}},
	ControlResult: {GuestSide, "", true, ControlOutput{}},
	ModelRequest:  {GuestSide, ModelReply, false, ModelInput{}},
	ModelReply:    {ParentSide, "", true, ModelOutput{}},
	MCPCall:       {GuestSide, MCPResult, false, MCPInput{}},
	MCPResult:     {ParentSide, "", true, MCPOutput{}},
	MCPReturned:   {GuestSide, "", false, MCPReceipt{}},
	Checkpoint:    {GuestSide, "", false, CheckpointNotice{}},
	ProcessExit:   {GuestSide, "", false, ExitNotice{}},
}

func (f SessionFrame) Decode(out any) error { return StrictObject(f.Payload, out) }

// SessionFrameVersion extracts only the version to refuse an incompatible
// first frame even if a future envelope has other fields. It is never a
// substitute for strict validation of frames that will actually be accepted.
func SessionFrameVersion(raw []byte) (int, bool) {
	var fields map[string]json.RawMessage
	if len(raw)+1 >= MaxSessionFrame || !utf8.Valid(raw) || json.Unmarshal(raw, &fields) != nil {
		return 0, false
	}
	var v *int
	if json.Unmarshal(fields["version"], &v) != nil || v == nil {
		return 0, false
	}
	return *v, true
}

// WriteSessionVersionError sends the fixed-format terminal refusal. A runner
// rejecting before creating a SessionPeer must serialize the write, bound it
// with its transport deadline and then close. It must never downgrade.
func WriteSessionVersionError(w io.Writer) error {
	f, err := makeSessionFrame(ProtocolError, 0, ProtocolErrorNotice{Code: "unsupported_version", SupportedVersion: SessionVersion})
	if err != nil {
		return err
	}
	f.Version = versionErrorWire
	return Encode(w, f)
}

// StrictObject rejects duplicate, unknown and differently-cased keys, UTF-8
// errors, null in place of typed values, trailing data and excessive nesting.
// RawMessage subtrees are validated for JSON shape, depth and duplicate keys.
func StrictObject(raw []byte, out any) error {
	data := bytes.TrimSpace(raw)
	if len(data) == 0 || data[0] != '{' || !utf8.Valid(raw) {
		return errors.New("expected a UTF-8 JSON object")
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	if err := jsonShape(d, reflect.TypeOf(out), 0); err != nil {
		return err
	}
	if _, err := d.Token(); !errors.Is(err, io.EOF) {
		return errors.New("trailing JSON data")
	}
	return json.Unmarshal(raw, out)
}

var rawType = reflect.TypeFor[json.RawMessage]()

func jsonShape(d *json.Decoder, typ reflect.Type, depth int) error {
	if depth >= 64 {
		return errors.New("JSON nesting limit exceeded")
	}
	tok, err := d.Token()
	if err != nil {
		return err
	}
	if typ != nil && typ.Kind() == reflect.Pointer {
		if tok == nil {
			return errors.New("unexpected null")
		}
		typ = typ.Elem()
	}
	if typ == rawType {
		typ = nil
	}
	if tok == nil && typ != nil {
		return errors.New("unexpected null")
	}
	switch tok {
	case json.Delim('{'):
		seen := map[string]bool{}
		for d.More() {
			k, err := d.Token()
			if err != nil {
				return err
			}
			key := k.(string)
			if seen[key] {
				return errors.New("duplicate JSON key")
			}
			seen[key] = true
			var ft reflect.Type
			if typ != nil {
				switch typ.Kind() {
				case reflect.Map:
					ft = typ.Elem()
				case reflect.Struct:
					for i := 0; i < typ.NumField(); i++ {
						field := typ.Field(i)
						if name, _, _ := strings.Cut(field.Tag.Get("json"), ","); name == key && name != "" && name != "-" {
							ft = field.Type
							break
						}
					}
				}
				if ft == nil {
					return errors.New("unknown JSON field")
				}
			}
			if err := jsonShape(d, ft, depth+1); err != nil {
				return err
			}
		}
		_, err = d.Token()
	case json.Delim('['):
		var et reflect.Type
		if typ != nil && (typ.Kind() == reflect.Slice || typ.Kind() == reflect.Array) {
			et = typ.Elem()
		}
		for d.More() {
			if err := jsonShape(d, et, depth+1); err != nil {
				return err
			}
		}
		_, err = d.Token()
	}
	return err
}

func validSessionFrame(f SessionFrame, sender SessionSide) error {
	if f.Type == ProtocolError && f.Version == versionErrorWire {
		var notice ProtocolErrorNotice
		if f.ID != 0 || f.Decode(&notice) != nil || notice.Code != "unsupported_version" || notice.SupportedVersion <= 0 {
			return errors.New("invalid Guest protocol error")
		}
		return nil
	}
	if f.Version != SessionVersion {
		return ErrUnsupportedSessionVersion
	}
	rule, ok := sessionRules[f.Type]
	if !ok || sender != rule.side || (f.ID != 0) != (rule.res || rule.reply != "") {
		return errors.New("invalid Guest frame type, direction or ID")
	}
	p := reflect.New(reflect.TypeOf(rule.typ)).Interface()
	if err := f.Decode(p); err != nil {
		return err
	}
	valid := true
	switch v := p.(type) {
	case *StartSession:
		valid = toolID(v.Helper) && v.Version != "" && len(v.Version) <= 64 &&
			(v.Run.Source == SourceSous || v.Run.Source == SourceAccount) &&
			((v.Run.Home == "") == (v.Run.Cwd == "")) && len(v.Run.Home) <= 256 && len(v.Run.Cwd) <= 256 &&
			(v.LoadSessionID == "" || ValidACPSessionID(v.LoadSessionID))
	case *ReadySession:
		if v.Code != "" {
			valid = wireCode(v.Code) && v.SessionID == "" && !v.Loaded
		} else {
			valid = ValidACPSessionID(v.SessionID)
		}
	case *PromptInput:
		valid = strings.TrimSpace(v.Text) != "" && len(v.Text) <= 256<<10 && v.BriefBytes >= 0 && v.BriefBytes <= len(v.Text)
		if valid && v.BriefBytes > 0 {
			brief, rest := v.Text[:v.BriefBytes], v.Text[v.BriefBytes:]
			valid = utf8.ValidString(brief) && strings.TrimSpace(brief) != "" && (rest == "" || strings.HasPrefix(rest, "\n\n"))
		}
	case *ControlInput:
		valid = v.Action == "stop" || (v.Action == "cancel" && v.PromptID != 0)
	case *ControlOutput:
		valid = v.Drained != (v.Code != "") && (v.Code == "" || wireCode(v.Code))
	case *TurnOutput:
		switch v.Outcome {
		case TurnNotAccepted:
			valid = (v.Code == "prompt_active" || v.Code == "not_logged_in") && v.StopReason == "" && v.Evidence == "" && v.Summary == "" && v.TranscriptTail == "" && !v.Cancelled
		case TurnNormalEnd, TurnCancelDrained:
			valid = v.Code == "" && stopReason(v.StopReason) && v.Evidence == "acp_response" && len(v.Summary)+len(v.TranscriptTail) <= 16<<10 && (v.Summary == "" || v.TranscriptTail == "") &&
				v.Cancelled == (v.Outcome == TurnCancelDrained) && (v.StopReason != "cancelled" || v.Cancelled)
		default:
			valid = false
		}
	case *ModelInput:
		valid = v.PromptID != 0 && HTTPPath(v.Path) && (v.Path == "/v1/models") == (v.Body == "") &&
			(v.Body == "" || (len(v.Body) <= MaxSessionFrame/2 && bytes.HasPrefix(bytes.TrimSpace([]byte(v.Body)), []byte{'{'}) && json.Valid([]byte(v.Body))))
	case *ModelOutput:
		valid = v.Status >= 200 && v.Status <= 599 && len(v.Type) <= 128 && !strings.ContainsAny(v.Type, "\r\n")
	case *MCPInput:
		valid = v.PromptID != 0 && v.Call.Validate() == nil
	case *MCPOutput:
		valid = (len(v.Result) != 0) != (v.Code != "") && len(v.Result) <= MaxGuestToolResult && (v.Code == "" || wireCode(v.Code))
		if len(v.Result) != 0 {
			valid = valid && bytes.HasPrefix(bytes.TrimSpace(v.Result), []byte{'{'})
		}
	case *MCPReceipt:
		valid = v.PromptID != 0 && v.CallID != 0 && toolID(v.RequestID) && v.Evidence == "acp_tool_result"
	case *CheckpointNotice:
		valid = v.PromptID != 0
	case *ExitNotice:
		valid = v.Code == "closed" || v.Code == "lost"
	}
	if !valid {
		return errors.New("invalid Guest frame payload")
	}
	return nil
}

// ValidACPSessionID checks the private ID format shared with the v1 ledger.
// It does not establish ownership; only the bound parent can validate that.
func ValidACPSessionID(id string) bool {
	return id != "" && len(id) <= 256 && utf8.ValidString(id) &&
		!strings.ContainsFunc(id, unicode.IsSpace) && !strings.ContainsFunc(id, unicode.IsControl)
}

func wireCode(s string) bool {
	if len(s) == 0 || len(s) > 64 {
		return false
	}
	for _, c := range s {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_') {
			return false
		}
	}
	return true
}

func stopReason(s string) bool {
	switch s {
	case "end_turn", "max_tokens", "max_turn_requests", "refusal", "cancelled":
		return true
	}
	return false
}

type sessionRequest struct {
	reply   FrameType
	receipt MCPReceipt // expected receipt, if a successful MCP result is sent
}

// Retain a bounded window across prompt boundaries: the Guest can report a
// result late, and some adapters will never report it. An evicted receipt is
// unconfirmed, not evidence for a subsequent call.
type orderedParent struct {
	results [128]MCPReceipt
	next    int
}

func (o *orderedParent) remember(receipt MCPReceipt) {
	o.results[o.next] = receipt
	o.next = (o.next + 1) % len(o.results)
}

func (o *orderedParent) consume(receipt MCPReceipt) bool {
	for i, want := range o.results {
		if want == receipt {
			o.results[i] = MCPReceipt{}
			return true
		}
	}
	return false
}

// SessionPeer owns both ends of one trusted, already-isolated pipe pair. On
// error it closes both via closeTransport, which must unblock reads and writes.
// Run one Receive loop per peer; by default independent replies bypass it.
type SessionPeer struct {
	side           SessionSide
	w              io.Writer
	closeTransport func()
	done           chan struct{}
	wake           chan struct{}
	once           sync.Once
	wmu            sync.Mutex
	mu             sync.Mutex
	next, remote   uint64
	pending        map[uint64]*SessionCall
	requests       map[uint64]sessionRequest
	ordered        *orderedParent
	events         []SessionFrame
	queuedBytes    int
	err            error
}

func NewSessionPeer(side SessionSide, r io.Reader, w io.Writer, closeTransport func()) *SessionPeer {
	return newSessionPeer(side, r, w, closeTransport, nil)
}

// NewOrderedParentSessionPeer routes correlated TurnEnd and ControlResult to
// Receive in arrival order with MCPReturned. Apply them from a single consumer
// in that order. Prompt and Control calls supply IDs but do not support Wait;
// SessionReady still goes to Wait. The wire frames are unchanged.
func NewOrderedParentSessionPeer(r io.Reader, w io.Writer, closeTransport func()) *SessionPeer {
	return newSessionPeer(ParentSide, r, w, closeTransport, &orderedParent{})
}

func newSessionPeer(side SessionSide, r io.Reader, w io.Writer, closeTransport func(), ordered *orderedParent) *SessionPeer {
	p := &SessionPeer{side: side, w: w, closeTransport: closeTransport, done: make(chan struct{}), wake: make(chan struct{}, 1), pending: map[uint64]*SessionCall{}, requests: map[uint64]sessionRequest{}, ordered: ordered}
	go p.read(r)
	return p
}

func (p *SessionPeer) Done() <-chan struct{} { return p.done }
func (p *SessionPeer) Err() error            { p.mu.Lock(); defer p.mu.Unlock(); return p.err }
func (p *SessionPeer) Close()                { p.close(io.ErrClosedPipe) }

func (p *SessionPeer) close(err error) {
	p.once.Do(func() {
		p.mu.Lock()
		p.err = err
		p.mu.Unlock()
		close(p.done)
		if p.closeTransport != nil {
			p.closeTransport()
		}
	})
}

func sessionLine(data []byte, eof bool) (int, []byte, error) {
	if i := bytes.IndexByte(data, '\n'); i >= 0 {
		if i+1 >= MaxSessionFrame {
			return 0, nil, errors.New("Guest session frame limit exceeded")
		}
		return i + 1, data[:i], nil
	}
	if eof && len(data) != 0 {
		return 0, nil, io.ErrUnexpectedEOF
	}
	return 0, nil, nil
}

// SessionScanner reads bounded newline-terminated frames. Use it when a
// runner must rewrite the trusted start binding rather than relay bytes as-is.
func SessionScanner(r io.Reader) *bufio.Scanner {
	s := bufio.NewScanner(r)
	s.Buffer(make([]byte, 4096), MaxSessionFrame)
	s.Split(sessionLine)
	return s
}

func (p *SessionPeer) read(r io.Reader) {
	side := ParentSide
	if p.side == ParentSide {
		side = GuestSide
	}
	s := SessionScanner(r)
	for s.Scan() {
		var f SessionFrame
		if err := StrictObject(s.Bytes(), &f); err != nil {
			if v, ok := SessionFrameVersion(s.Bytes()); ok && v != SessionVersion {
				p.rejectVersion(v)
			} else {
				p.close(fmt.Errorf("invalid Guest envelope: %w", err))
			}
			return
		}
		if err := validSessionFrame(f, side); err != nil {
			if errors.Is(err, ErrUnsupportedSessionVersion) {
				p.rejectVersion(f.Version)
			} else {
				p.close(fmt.Errorf("invalid Guest frame: %w", err))
			}
			return
		}
		if f.Type == ProtocolError {
			var notice ProtocolErrorNotice
			_ = f.Decode(&notice) // already validated
			p.close(fmt.Errorf("%w (peer supports %d)", ErrUnsupportedSessionVersion, notice.SupportedVersion))
			return
		}
		if !p.dispatch(f) {
			p.close(errors.New("unexpected Guest correlation ID or queue overflow"))
			return
		}
	}
	err := s.Err()
	if err == nil {
		err = io.EOF
	}
	p.close(err)
}

func (p *SessionPeer) rejectVersion(received int) {
	// A bad peer might not read. Give the terminal notice a bounded flush
	// window; do not let it keep the transport or decode any further frames.
	flushed := make(chan struct{})
	timer := time.NewTimer(versionErrorBudget)
	defer timer.Stop()
	go func() {
		p.wmu.Lock()
		defer p.wmu.Unlock()
		defer close(flushed)
		select {
		case <-p.done:
		default:
			_ = WriteSessionVersionError(p.w)
		}
	}()
	select {
	case <-flushed:
	case <-p.done:
	case <-timer.C:
	}
	p.close(fmt.Errorf("%w (received %d, support %d)", ErrUnsupportedSessionVersion, received, SessionVersion))
}

func (p *SessionPeer) dispatch(f SessionFrame) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.err != nil {
		return false
	}
	rule := sessionRules[f.Type]
	if rule.res {
		c := p.pending[f.ID]
		if c == nil || c.expect != f.Type {
			return false
		}
		delete(p.pending, f.ID)
		if c.reply != nil {
			c.reply <- f
			return true
		}
	}
	if p.ordered != nil && f.Type == MCPReturned {
		var proof MCPReceipt
		if json.Unmarshal(f.Payload, &proof) != nil || !p.ordered.consume(proof) {
			// Unmatched, duplicate or expired proof must not reach the ledger.
			return true
		}
	}
	if len(p.events) >= maxEvents || p.queuedBytes+len(f.Payload) > maxEventBytes {
		return false
	}
	if rule.reply != "" {
		if f.ID <= p.remote || len(p.requests) >= maxPending {
			return false
		}
		req := sessionRequest{reply: rule.reply}
		if p.ordered != nil && f.Type == MCPCall {
			var in MCPInput
			var args struct {
				RequestID string `json:"request_id"`
			}
			// The reader already validated both payloads against their schemas.
			if json.Unmarshal(f.Payload, &in) != nil || json.Unmarshal(in.Call.Args, &args) != nil {
				return false
			}
			if c := p.pending[in.PromptID]; c != nil && c.expect == TurnEnd {
				req.receipt = MCPReceipt{PromptID: in.PromptID, CallID: f.ID, RequestID: args.RequestID, Evidence: "acp_tool_result"}
			}
		}
		p.remote = f.ID
		p.requests[f.ID] = req
	}
	p.events = append(p.events, f)
	p.queuedBytes += len(f.Payload)
	select {
	case p.wake <- struct{}{}:
	default:
	}
	return true
}

func (p *SessionPeer) Receive(ctx context.Context) (SessionFrame, error) {
	for {
		p.mu.Lock()
		if p.err != nil && !errors.Is(p.err, io.EOF) {
			err := p.err
			p.mu.Unlock()
			return SessionFrame{}, err
		}
		if len(p.events) != 0 {
			f := p.events[0]
			p.events[0] = SessionFrame{}
			p.events = p.events[1:]
			p.queuedBytes -= len(f.Payload)
			p.mu.Unlock()
			return f, nil
		}
		if err := p.err; err != nil {
			p.mu.Unlock()
			return SessionFrame{}, err
		}
		p.mu.Unlock()
		select {
		case <-p.done:
			// A clean EOF may arrive with final frames still in the queue.
		case <-ctx.Done():
			return SessionFrame{}, ctx.Err()
		case <-p.wake:
		}
	}
}

type SessionCall struct {
	ID     uint64
	peer   *SessionPeer
	expect FrameType
	reply  chan SessionFrame
}

// Wait is single-use. A timeout does not retract the request; its late reply
// is consumed by the same correlation slot, never matched to a later request.
// Calls routed to Receive by an ordered parent return an error immediately.
func (c *SessionCall) Wait(ctx context.Context, out any) error {
	if c.reply == nil {
		return errors.New("Guest reply is routed to Receive")
	}
	select {
	case f := <-c.reply:
		return f.Decode(out)
	case <-c.peer.done:
		select {
		case f := <-c.reply:
			return f.Decode(out)
		default:
			return c.peer.Err()
		}
	case <-ctx.Done():
		return ctx.Err()
	}
}

func makeSessionFrame(kind FrameType, id uint64, payload any) (SessionFrame, error) {
	raw, err := json.Marshal(payload)
	return SessionFrame{Version: SessionVersion, Type: kind, ID: id, Payload: raw}, err
}

// Begin writes a request in order and returns its ID without waiting for its
// reply. Close the transport to interrupt a blocked write.
func (p *SessionPeer) Begin(kind FrameType, payload any) (*SessionCall, error) {
	return p.BeginBound(kind, payload, nil)
}

// BeginBound registers the local association before the peer can read the
// request and send a callback for it. bind is in-memory only and must not call
// back into the peer or wait for I/O. On a later write failure the caller
// still owns the association and must fence any uncertain handoff.
func (p *SessionPeer) BeginBound(kind FrameType, payload any, bind func(id uint64) error) (*SessionCall, error) {
	rule := sessionRules[kind]
	if rule.reply == "" {
		return nil, errors.New("not a Guest request type")
	}
	p.wmu.Lock()
	defer p.wmu.Unlock()
	p.mu.Lock()
	if p.err != nil || len(p.pending) >= maxPending || p.next == ^uint64(0) {
		p.mu.Unlock()
		return nil, errors.New("Guest request window unavailable")
	}
	p.next++
	orderedReply := p.ordered != nil && (kind == Prompt || kind == Control)
	c := &SessionCall{ID: p.next, peer: p, expect: rule.reply}
	if !orderedReply {
		c.reply = make(chan SessionFrame, 1)
	}
	p.pending[c.ID] = c
	p.mu.Unlock()
	var err error
	if bind != nil {
		err = bind(c.ID)
	}
	if err == nil {
		err = p.write(kind, c.ID, payload, MCPReceipt{})
	}
	if err != nil {
		p.mu.Lock()
		delete(p.pending, c.ID)
		p.mu.Unlock()
		return nil, err
	}
	return c, nil
}

func (p *SessionPeer) Reply(id uint64, kind FrameType, payload any) error {
	if id == 0 {
		return errors.New("missing Guest reply ID")
	}
	p.wmu.Lock()
	defer p.wmu.Unlock()
	p.mu.Lock()
	req := p.requests[id]
	if kind != req.reply || req.reply == "" {
		p.mu.Unlock()
		return errors.New("unexpected Guest reply ID or type")
	}
	// Retire before writing: the receiver may immediately send the next request.
	delete(p.requests, id)
	p.mu.Unlock()
	if err := p.write(kind, id, payload, req.receipt); err != nil {
		p.close(err)
		return err
	}
	return nil
}

func (p *SessionPeer) Notify(kind FrameType, payload any) error {
	p.wmu.Lock()
	defer p.wmu.Unlock()
	return p.write(kind, 0, payload, MCPReceipt{})
}

func (p *SessionPeer) write(kind FrameType, id uint64, payload any, receipt MCPReceipt) error {
	if err := p.Err(); err != nil {
		return err
	}
	f, err := makeSessionFrame(kind, id, payload)
	if err != nil {
		return err
	}
	if err := validSessionFrame(f, p.side); err != nil {
		return err
	}
	b, err := json.Marshal(f)
	if err != nil {
		return err
	}
	if len(b)+1 >= MaxSessionFrame {
		return errors.New("Guest session frame limit exceeded")
	}
	if receipt.CallID != 0 {
		var result MCPOutput
		if json.Unmarshal(f.Payload, &result) == nil && result.Code == "" {
			// A receipt can arrive as soon as the Guest reads the result.
			p.mu.Lock()
			p.ordered.remember(receipt)
			p.mu.Unlock()
		}
	}
	n, err := p.w.Write(append(b, '\n'))
	if err == nil && n != len(b)+1 {
		err = io.ErrShortWrite
	}
	if err != nil {
		p.close(err)
	}
	return err
}
