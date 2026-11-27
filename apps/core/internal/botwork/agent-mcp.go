package botwork

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode"

	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/redact"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

// AgentMCP binds a single parent-side session to its authenticated agent.
// The actor maps transport prompt and call IDs to its own persisted turn and
// request ID; neither value comes from a Guest-asserted routing envelope.
type AgentMCP struct {
	Router  *botchat.Router
	Binding botchat.AgentBinding
}

func (m AgentMCP) Call(ctx context.Context, turnNo int64, call guestwork.GuestCall) guestwork.MCPOutput {
	if m.Router == nil || turnNo <= 0 {
		return guestwork.MCPOutput{Code: "unavailable"}
	}
	result, err := m.Router.CallAgentMCP(ctx, m.Binding, turnNo, call.Name, call.Args)
	if err != nil {
		return guestwork.MCPOutput{Code: agentMCPError(err)}
	}
	raw, err := json.Marshal(result)
	if err != nil || len(raw) > guestwork.MaxGuestToolResult {
		return guestwork.MCPOutput{Code: "unavailable"}
	}
	if err := m.CheckReturn(ctx, turnNo); err != nil {
		return guestwork.MCPOutput{Code: agentMCPError(err)}
	}
	return guestwork.MCPOutput{Result: raw}
}

// CheckReturn is also required at dispatch, after any wait between Call and
// the reply. The owning actor serializes its final check/send with stop.
func (m AgentMCP) CheckReturn(ctx context.Context, turnNo int64) error {
	if m.Router == nil || turnNo <= 0 {
		return botchat.ErrUnsupportedPhase
	}
	return m.Router.CheckAgentMCPReturn(ctx, m.Binding, turnNo)
}

// PendingAgentMCP is the parent's mapping, registered before it replies to
// the transport call. It is never reconstructed from an incoming receipt.
type PendingAgentMCP struct {
	TurnNo           int64
	PromptID, CallID uint64
	RequestID        string
}

// Confirm validates the adapter's matching ACP tool-result evidence. E does
// not accept a pipe write, a shim-only ACK or a guessed business request ID.
func (m AgentMCP) Confirm(ctx context.Context, p PendingAgentMCP, proof guestwork.MCPReceipt) error {
	if m.Router == nil || p.TurnNo <= 0 {
		return botchat.ErrUnsupportedPhase
	}
	if p.PromptID == 0 || p.CallID == 0 || p.RequestID == "" || proof.Evidence != "acp_tool_result" ||
		proof.PromptID != p.PromptID || proof.CallID != p.CallID || proof.RequestID != p.RequestID {
		return botchat.ErrStaleVersion
	}
	id := fmt.Sprintf("mcp:%d:%d:%d:%d", m.Binding.RuntimeEpoch, p.TurnNo, p.PromptID, p.CallID)
	return m.Router.ConfirmAgentMCP(ctx, m.Binding, p.TurnNo, p.RequestID, id)
}

// ObserveTurn maps an already correlated turn_end. Only a normal, uncancelled
// ACP end_turn processes deliveries. Transport loss is not a turn_end; use
// the uncertain path in the Router instead.
func (m AgentMCP) ObserveTurn(ctx context.Context, turnNo int64, promptID uint64, result guestwork.TurnOutput) (string, error) {
	if m.Router == nil || turnNo <= 0 || promptID == 0 {
		return "", botchat.ErrUnsupportedPhase
	}
	o, err := turnObservation(result)
	if err != nil {
		return "", err
	}
	tail := ""
	if o.Processed {
		tail = result.TranscriptTail
		if tail == "" {
			tail = result.Summary
		} // accept an older Guest frame as detail only
		tail = strings.TrimSpace(redact.Mask(strings.Map(func(r rune) rune {
			if unicode.IsControl(r) && r != '\n' && r != '\t' {
				return -1
			}
			return r
		}, tail)))
	}
	o.EvidenceID = fmt.Sprintf("acp:%d:%d:%d", m.Binding.RuntimeEpoch, turnNo, promptID)
	return tail, m.Router.ObserveAgentTurn(ctx, m.Binding, turnNo, o)
}

func turnObservation(result guestwork.TurnOutput) (o botchat.AgentTurnObservation, err error) {
	switch result.Outcome {
	case guestwork.TurnNormalEnd:
		if result.Evidence == "acp_response" && !result.Cancelled && result.Code == "" {
			switch result.StopReason {
			case "end_turn":
				return botchat.AgentTurnObservation{End: "done", Accepted: true, Processed: true}, nil
			case "max_tokens", "max_turn_requests", "refusal":
				return botchat.AgentTurnObservation{End: "done", Accepted: true}, nil
			}
		}
	case guestwork.TurnCancelDrained:
		if result.Evidence == "acp_response" && result.Cancelled && result.Code == "" {
			switch result.StopReason {
			case "end_turn", "max_tokens", "max_turn_requests", "refusal", "cancelled":
				return botchat.AgentTurnObservation{End: "cancelled", Accepted: true}, nil
			}
		}
	case guestwork.TurnNotAccepted:
		if (result.Code == "prompt_active" || result.Code == "not_logged_in") && result.Evidence == "" && !result.Cancelled && result.StopReason == "" && result.Summary == "" && result.TranscriptTail == "" {
			return botchat.AgentTurnObservation{End: "unsent"}, nil
		}
	}
	return o, botchat.ErrInvalid
}

// RenderAgentPrompt renders the ordinary message envelope. Launch sealing
// uses the same renderer before returning the complete first prompt text.
func RenderAgentPrompt(items []botchat.DeliveryItem) (string, error) {
	return botchat.RenderAgentPrompt(items)
}

func agentMCPError(err error) string {
	for _, v := range []struct {
		err  error
		code string
	}{
		{context.Canceled, "closed"}, {context.DeadlineExceeded, "closed"},
		{botchat.ErrInvalid, "invalid_arguments"}, {botchat.ErrDenied, "denied"},
		{store.ErrNotFound, "not_found"}, {botchat.ErrStaleVersion, "stale"},
		{botchat.ErrAskPending, "blocking_ask_pending"}, {botchat.ErrIdempotencyConflict, "idempotency_conflict"},
	} {
		if errors.Is(err, v.err) {
			return v.code
		}
	}
	return "unavailable" // never forward internal paths, transport errors or secrets
}
