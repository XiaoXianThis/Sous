package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/autowork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

type agentWireOutcome struct {
	output           guestwork.TurnOutput
	upstream         *provider.UpstreamError
	throttleID       string
	modelOK          bool
	protocolMismatch bool
	interrupted      bool // verified turn_end and ordered control_result
}

type agentWireTurn struct {
	ctx                       context.Context
	cancel                    context.CancelFunc
	done                      chan agentWireOutcome
	upstream                  *provider.UpstreamError
	throttleID                string
	modelOK                   bool
	protocolMismatch          bool
	modelCalls                int
	mcpCalls                  int
	lastActivity              time.Time
	started, working, stalled bool
}

func newAgentWireTurn(ctx context.Context) *agentWireTurn {
	ctx, cancel := context.WithCancel(ctx)
	return &agentWireTurn{ctx: ctx, cancel: cancel, done: make(chan agentWireOutcome, 1), lastActivity: time.Now()}
}

type agentControl struct {
	intent *botchat.AgentInterruptIntent
	done   chan guestwork.ControlOutput
}

func (s *agentSession) sendControl(ctx context.Context, action string, intent *botchat.AgentInterruptIntent) (guestwork.ControlOutput, error) {
	s.mu.Lock()
	if action == "cancel" && s.wireID == 0 {
		s.mu.Unlock()
		return guestwork.ControlOutput{}, nil
	}
	if intent != nil && intent.TurnNo != s.turn.TurnNo {
		s.mu.Unlock()
		return guestwork.ControlOutput{}, botchat.ErrStaleVersion
	}
	done, err := s.beginControlLocked(action, intent)
	s.mu.Unlock()
	if err != nil {
		return guestwork.ControlOutput{}, err
	}
	return s.awaitControl(ctx, done)
}

func (s *agentSession) beginControlLocked(action string, intent *botchat.AgentInterruptIntent) (<-chan guestwork.ControlOutput, error) {
	if s.wireID != 0 && s.active != nil {
		s.active.cancel() // Cancel blocked side calls without losing wire correlation.
	}
	done := make(chan guestwork.ControlOutput, 1)
	_, err := s.peer.BeginBound(guestwork.Control, guestwork.ControlInput{Action: action, PromptID: s.wireID}, func(id uint64) error {
		s.control[id] = agentControl{intent: intent, done: done}
		return nil
	})
	return done, err
}

func (s *agentSession) awaitControl(ctx context.Context, done <-chan guestwork.ControlOutput) (guestwork.ControlOutput, error) {
	select {
	case out := <-done:
		return out, nil
	case <-s.receiveDone:
		// EOF can arrive while a ControlResult is still queued behind an
		// earlier receipt. Wait for the ordered observer, not the transport.
		select {
		case out := <-done:
			return out, nil
		default:
			return guestwork.ControlOutput{}, s.receiveErr
		}
	case <-ctx.Done():
		return guestwork.ControlOutput{}, ctx.Err()
	}
}

// Hold session ownership through the durable intent and synchronous wire bind.
// TurnEnd cannot clear or replace the prompt between those two operations.
func (s *agentSession) tryInterrupt(ctx context.Context, active *agentWireTurn) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	s.mu.Lock()
	if s.active != active || s.wireID == 0 {
		s.mu.Unlock()
		return false, nil
	}
	intent, fresh, err := s.mcp.Router.PrepareAgentInterrupt(ctx, s.mcp.Binding)
	if err != nil || !fresh {
		s.mu.Unlock()
		return false, err
	}
	if intent.TurnNo != s.turn.TurnNo {
		s.mu.Unlock()
		return false, botchat.ErrStaleVersion
	}
	done, err := s.beginControlLocked("cancel", &intent)
	s.mu.Unlock()
	if err != nil {
		return false, err
	}
	out, err := s.awaitControl(ctx, done)
	if err != nil {
		return false, err
	}
	if !out.Drained {
		return false, errors.New("agent interrupt did not drain")
	}
	return true, nil
}

func (s *agentSession) observeControl(ctx context.Context, id uint64, out guestwork.ControlOutput) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.control[id]
	if !ok {
		return botchat.ErrStaleVersion
	}
	delete(s.control, id)
	if c.intent != nil {
		if err := s.mcp.Router.FinishAgentInterrupt(ctx, *c.intent, out.Drained); err != nil {
			return err
		}
	}
	c.done <- out
	return nil
}

// Guest replies/receipts share this single ordered consumer. A receipt that
// precedes turn_end must advance delivered before the turn can mark it read.
func (s *agentSession) serve(ctx context.Context, model autowork.Model, throttle func(context.Context, string, *provider.UpstreamError) error) (err error) {
	ctx, cancel := context.WithCancel(ctx)
	var workers sync.WaitGroup
	defer func() {
		s.receiveErr = err
		close(s.receiveDone)
		cancel()
		s.peer.Close()
		s.mu.Lock()
		if s.active != nil {
			s.active.cancel()
		}
		s.mu.Unlock()
		workers.Wait()
	}()
	fanout := func(fn func()) {
		workers.Add(1)
		go func() { defer workers.Done(); fn() }()
	}
	for {
		f, err := s.peer.Receive(ctx)
		if err != nil {
			return err
		}
		switch f.Type {
		case guestwork.TurnEnd:
			var out guestwork.TurnOutput
			if err := f.Decode(&out); err != nil {
				return err
			}
			if err := s.observeTurn(ctx, f.ID, out); err != nil {
				return err
			}
		case guestwork.ControlResult:
			var out guestwork.ControlOutput
			if err := f.Decode(&out); err != nil {
				return err
			}
			if err := s.observeControl(ctx, f.ID, out); err != nil {
				return err
			}
		case guestwork.MCPReturned:
			var p guestwork.MCPReceipt
			if err := f.Decode(&p); err != nil {
				return err
			}
			if err := s.confirmMCP(ctx, p); err != nil {
				return err
			}
		case guestwork.MCPCall:
			var in guestwork.MCPInput
			if err := f.Decode(&in); err != nil {
				return err
			}
			s.mu.Lock()
			if in.PromptID != s.wireID || s.active == nil || s.active.mcpCalls >= guestwork.MaxHTTPRequests {
				s.mu.Unlock()
				return botchat.ErrStaleVersion
			}
			callCtx := s.active.ctx
			s.active.mcpCalls++
			s.mu.Unlock()
			s.observeActivity(ctx, in.PromptID)
			fanout(func() {
				if err := s.callMCP(callCtx, f); err != nil && callCtx.Err() == nil {
					s.peer.Close()
				}
			})
		case guestwork.ModelRequest:
			var in guestwork.ModelInput
			if err := f.Decode(&in); err != nil {
				return err
			}
			s.mu.Lock()
			if in.PromptID != s.wireID || s.active == nil || s.active.modelCalls >= guestwork.MaxHTTPRequests {
				s.mu.Unlock()
				return botchat.ErrStaleVersion
			}
			a, turn := s.active, s.turn
			a.modelCalls++
			if in.Path != "/v1/models" {
				s.observeStartedLocked(ctx, a)
			}
			s.mu.Unlock()
			fanout(func() {
				if err := s.relay(a.ctx, f.ID, in, model, a, turn, throttle); err != nil && a.ctx.Err() == nil {
					s.peer.Close()
				}
			})
		case guestwork.Checkpoint:
			// A correlated notice during a prompt is activity only. The
			// runner still samples host files independently for settlement.
			var notice guestwork.CheckpointNotice
			if err := f.Decode(&notice); err != nil {
				return err
			}
			s.observeActivity(ctx, notice.PromptID)
		case guestwork.ProcessExit:
			// ACP child exit may end this transport; it never releases a lease.
			return errors.New("agent Guest process exited")
		default:
			return botchat.ErrInvalid
		}
	}
}

func responsesProtocolMismatch(path string, served provider.Served) bool {
	if (path != "/v1/responses" && path != "/responses") || served.Status < 400 {
		return false
	}
	var body struct {
		Error struct{ Message string }
	}
	if json.Unmarshal(served.Body, &body) != nil {
		return false
	}
	msg := strings.TrimPrefix(strings.ToLower(body.Error.Message), "model request failed: ")
	if served.Upstream != nil {
		switch served.Upstream.Status {
		case http.StatusMethodNotAllowed, http.StatusNotImplemented:
			return true
		case http.StatusNotFound:
			// A missing model is not evidence that the endpoint is missing.
			if strings.Contains(msg, "model") && (strings.Contains(msg, "not found") || strings.Contains(msg, "does not exist") || strings.Contains(msg, "model_not_found")) {
				return false
			}
			return true
		case http.StatusBadRequest, http.StatusUnprocessableEntity:
		default:
			return false
		}
	} else if served.Status != http.StatusBadGateway {
		return false
	}
	return strings.Contains(msg, "only supports chat completions") || strings.Contains(msg, "only supports /v1/chat/completions") ||
		strings.Contains(msg, "responses") && (strings.Contains(msg, "not support") || strings.Contains(msg, "unsupported"))
}

func (s *agentSession) relay(ctx context.Context, id uint64, in guestwork.ModelInput, model autowork.Model, active *agentWireTurn,
	turn store.PromptIntent, throttle func(context.Context, string, *provider.UpstreamError) error) error {
	s.modelMu.Lock()
	defer s.modelMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	check := func(w *store.Writer) error { return s.authorize(ctx, w, botchat.AgentMCP, turn) }
	s.mu.Lock()
	if s.active != active || s.wireID != in.PromptID {
		s.mu.Unlock()
		return botchat.ErrStaleVersion
	}
	lease := s.leaseID
	_, err := s.mcp.Router.Log.Write(ctx, func(w *store.Writer) error {
		if err := check(w); err != nil {
			return err
		}
		return autowork.CheckAgentEffect(ctx, w, autowork.AgentMCPReturn, s.ref, lease)
	})
	prior := active.upstream
	s.mu.Unlock()
	if err != nil {
		return err
	}
	var served provider.Served
	if prior != nil {
		served = provider.Served{Status: prior.Status, ContentType: "application/json", Body: []byte(`{"error":{"code":"rate_limit","message":"Pool temporarily unavailable"}}`)}
	} else {
		served = provider.ServeHTTPBody(ctx, model.Provider, model.ID, model.Effort, in.Path, []byte(in.Body),
			provider.ServeLimits{MixedFunctionNamespace: "mcp__sous"})
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active != active || s.wireID != in.PromptID {
		return botchat.ErrStaleVersion
	}
	if up := served.Upstream; up != nil && (up.Status == 429 || up.Status == 402) && active.upstream == nil {
		active.upstream = up
		active.throttleID = fmt.Sprintf("relay:%s:%d:%d", lease, turn.TurnNo, id)
		if throttle != nil {
			if err := throttle(ctx, active.throttleID, up); err != nil {
				return err
			}
		}
	}
	if served.Status == 200 && in.Path != "/v1/models" && !strings.HasSuffix(in.Path, "/count_tokens") {
		active.modelOK = true
		active.protocolMismatch = false
	} else if responsesProtocolMismatch(in.Path, served) {
		active.protocolMismatch = true
		served.Body = []byte(`{"error":{"code":"model_protocol_mismatch","message":"Upstream model API is incompatible"}}`)
	}
	if len(served.Body) >= guestwork.MaxSessionFrame/3 {
		served = provider.Served{Status: 502, ContentType: "application/json", Body: []byte(`{"error":{"code":"response_too_large","message":"Model response exceeded the relay limit"}}`)}
	}
	return autowork.WithAgentEffect(ctx, s.mcp.Router.Log, autowork.AgentMCPReturn, s.ref, lease, check, func() error {
		return s.peer.Reply(id, guestwork.ModelReply, guestwork.ModelOutput{Status: served.Status, Type: served.ContentType, Body: string(served.Body)})
	})
}
