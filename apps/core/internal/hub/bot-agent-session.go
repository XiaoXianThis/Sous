package hub

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/autowork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/botwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/eventlog"
	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

// Keep room for the peer's receipt history and for outstanding calls that
// finish writing while a receipt is already queued for the ordered consumer.
const agentMCPHistory = 2 * guestwork.MaxHTTPRequests

// The parent owns the binding and wire-to-durable associations. Calls may wait
// outside mu (notably blocking asks); sends, observations and control serialize
// here before touching the writer. Never authorize using a Guest-supplied ID.
type agentSession struct {
	peer        *guestwork.SessionPeer
	mcp         botwork.AgentMCP
	ref         store.AgentRef
	receiveDone chan struct{}
	receiveErr  error // published by closing receiveDone

	mu             sync.Mutex
	modelMu        sync.Mutex // do not begin more inference after observing a throttle
	leaseID        string
	turn           store.PromptIntent
	wireID         uint64
	pending        map[uint64]botwork.PendingAgentMCP
	mcpHistory     []uint64 // recent result IDs, including confirmed results
	mcpNext        int
	sent           map[string]int64 // request IDs with a possibly written result in this turn
	control        map[uint64]agentControl
	active         *agentWireTurn
	diagnosticsDir string
}

func newAgentSession(peer *guestwork.SessionPeer, router *botchat.Router, ref store.AgentRef, leaseID string) *agentSession {
	return &agentSession{peer: peer, ref: ref, leaseID: leaseID, receiveDone: make(chan struct{}),
		mcp:     botwork.AgentMCP{Router: router, Binding: botchat.AgentBinding{AgentID: ref.ID, RuntimeEpoch: ref.RuntimeEpoch, SessionIncarnation: ref.SessionIncarnation}},
		pending: make(map[uint64]botwork.PendingAgentMCP), sent: make(map[string]int64), control: make(map[uint64]agentControl)}
}

func (s *agentSession) authorize(ctx context.Context, w *store.Writer, action botchat.AgentAction, turn store.PromptIntent) error {
	if s.mcp.Router.Agents == nil || s.mcp.Router.Agents.Authorize == nil {
		return botchat.ErrDenied
	}
	live, err := w.ActiveAgentPrompt(s.ref.ID)
	if err != nil {
		return err
	}
	if live.TurnNo != turn.TurnNo || live.RuntimeEpoch != s.ref.RuntimeEpoch || live.SessionIncarnation != s.ref.SessionIncarnation || live.Key != turn.Key {
		return botchat.ErrStaleVersion
	}
	deadline, err := s.mcp.Router.Agents.Authorize(ctx, w, s.ref, action)
	if err == nil && !deadline.After(time.Now()) {
		err = botchat.ErrDenied
	}
	return err
}

func (s *agentSession) beginPrompt(ctx context.Context, intent store.PromptIntent, fresh bool, text string, briefBytes int) (active *agentWireTurn, err error) {
	if !fresh {
		return nil, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.wireID != 0 || intent.TurnNo <= 0 || intent.AgentID != s.ref.ID || intent.State != "intended" {
		return nil, botchat.ErrStaleVersion
	}
	err = autowork.WithAgentEffect(ctx, s.mcp.Router.Log, autowork.AgentPromptSend, s.ref, s.leaseID,
		func(w *store.Writer) error { return s.authorize(ctx, w, botchat.AgentPrompt, intent) }, func() error {
			_, err := s.peer.BeginBound(guestwork.Prompt, guestwork.PromptInput{Text: text, BriefBytes: briefBytes}, func(id uint64) error {
				s.wireID, s.turn = id, intent
				active = newAgentWireTurn(ctx)
				s.active = active
				return nil
			})
			return err
		})
	return active, err
}

// Run a potentially blocking MCP call without holding the session or eventlog
// lock, so a user answer, revocation or disconnect can progress independently.
func (s *agentSession) callMCP(ctx context.Context, f guestwork.SessionFrame) error {
	var in guestwork.MCPInput
	if err := f.Decode(&in); err != nil {
		return err
	}
	s.mu.Lock()
	if in.PromptID != s.wireID || s.turn.TurnNo == 0 {
		s.mu.Unlock()
		return botchat.ErrStaleVersion
	}
	turn := s.turn
	s.mu.Unlock()
	parsed, _ := botchat.ParseAgentMCPCall(in.Call)
	p := botwork.PendingAgentMCP{TurnNo: turn.TurnNo, PromptID: in.PromptID, CallID: f.ID, RequestID: parsed.RequestID}
	result := s.mcp.Call(ctx, turn.TurnNo, in.Call)
	return s.replyMCP(ctx, turn, p, result)
}

func (s *agentSession) replyMCP(ctx context.Context, turn store.PromptIntent, p botwork.PendingAgentMCP, result guestwork.MCPOutput) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	// CheckReturn opens its own writer. The second check and the actual write
	// share the effect writer so a committed stop cannot slip between them.
	err := s.mcp.CheckReturn(ctx, p.TurnNo)
	if err == nil && (s.wireID != p.PromptID || s.turn.TurnNo != p.TurnNo) {
		err = botchat.ErrStaleVersion
	}
	attempted := false
	if err == nil {
		err = autowork.WithAgentEffect(ctx, s.mcp.Router.Log, autowork.AgentMCPReturn, s.ref, s.leaseID,
			func(w *store.Writer) error { return s.authorize(ctx, w, botchat.AgentMCP, turn) }, func() error {
				confirmable := result.Code == "" && p.RequestID != ""
				if confirmable {
					s.sent[p.RequestID] = p.TurnNo
					s.rememberMCP(p)
				}
				attempted = true
				if err := s.peer.Reply(p.CallID, guestwork.MCPResult, result); err != nil {
					delete(s.pending, p.CallID) // An ambiguous write cannot confirm delivery.
					return err
				}
				return nil
			})
	}
	// If the transport was attempted, including a short/failed write, there
	// is no "not dispatched" evidence. Likewise don't retire an earlier
	// attempt of this idempotency key while it may have a late receipt.
	if err != nil && !attempted && ctx.Err() == nil && s.peer.Err() == nil && p.RequestID != "" && s.sent[p.RequestID] == 0 {
		return errors.Join(err, s.releaseMCP(ctx, p))
	}
	return err
}

func (s *agentSession) releaseMCP(ctx context.Context, p botwork.PendingAgentMCP) error {
	_, err := s.mcp.Router.Log.Write(ctx, func(w *store.Writer) error {
		call, err := w.AgentCall(s.ref.ID, p.RequestID)
		if errors.Is(err, store.ErrNotFound) {
			return nil // No committed call or claim to release.
		}
		if err != nil || call.TurnNo != p.TurnNo || call.RuntimeEpoch != s.ref.RuntimeEpoch || call.State != "committed" {
			return err
		}
		return w.ReleaseAgentMCPDelivery(store.AgentMCPRelease{AgentID: s.ref.ID, RequestID: p.RequestID,
			Reason: "not_dispatched", EvidenceID: fmt.Sprintf("mcp-unsent:%d:%d:%d", s.ref.RuntimeEpoch, p.TurnNo, p.CallID),
			TurnNo: p.TurnNo, RuntimeEpoch: s.ref.RuntimeEpoch, SessionIncarnation: s.ref.SessionIncarnation})
	})
	return err
}

// rememberMCP records the exact association before the pipe write, under mu.
// Forgetting a mapping leaves its durable claim unconfirmed.
func (s *agentSession) rememberMCP(p botwork.PendingAgentMCP) {
	if len(s.mcpHistory) < agentMCPHistory {
		s.mcpHistory = append(s.mcpHistory, p.CallID)
	} else {
		delete(s.pending, s.mcpHistory[s.mcpNext])
		s.mcpHistory[s.mcpNext] = p.CallID
		s.mcpNext = (s.mcpNext + 1) % agentMCPHistory
	}
	s.pending[p.CallID] = p
}

func (s *agentSession) confirmMCP(ctx context.Context, proof guestwork.MCPReceipt) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.pending[proof.CallID]
	if !ok {
		return nil // No host association; never rebuild it from the receipt.
	}
	// This is an observation of a sent response, not a new authorized effect.
	if err := s.mcp.Confirm(ctx, p, proof); err != nil {
		return err
	}
	delete(s.pending, proof.CallID)
	return nil
}

func (s *agentSession) observeTurn(ctx context.Context, id uint64, out guestwork.TurnOutput) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if id == 0 || id != s.wireID {
		return botchat.ErrStaleVersion
	}
	tail, err := s.mcp.ObserveTurn(ctx, s.turn.TurnNo, id, out)
	if err != nil {
		return err
	}
	out.Summary, out.TranscriptTail = "", tail
	if out.Evidence == "acp_response" {
		s.observeStartedLocked(ctx, s.active)
	}
	s.recordProgress(ctx, s.turn, store.AgentProgressTerminal, true)
	s.active.cancel()
	s.active.done <- agentWireOutcome{output: out, upstream: s.active.upstream, throttleID: s.active.throttleID, modelOK: s.active.modelOK, protocolMismatch: s.active.protocolMismatch}
	s.wireID, s.turn, s.active = 0, store.PromptIntent{}, nil
	// A valid late receipt still uses its original durable turn. It may mark
	// delivery observed, but must not rerun the ended turn or mark it read.
	clear(s.sent)
	return nil
}

// Commit the old incarnation's receipt annotations even if the subsequent
// fresh Guest fails to start. No other recovery writer wraps this call.
func markRecoverySessionLost(ctx context.Context, log *eventlog.Log, i autowork.AgentInterruption, in store.ResumeIntent) error {
	_, err := log.Write(ctx, func(w *store.Writer) error {
		return w.MarkRecoverySessionLost(i.Ref, in.RuntimeEpoch, i.Ref.SessionIncarnation, in)
	})
	return err
}
