package botchat

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/ids"
	"github.com/XiaoXianThis/Sous/apps/core/internal/redact"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

type mcpArgs struct {
	Summary, Changed, Verified, Next, ReplyToID string
	Question, OnExpire                          string
	Refs, Options, AckIDs                       []string
	Wait                                        bool
	Deadline                                    int64
	Limit                                       int
}

// AgentMCPCall carries the validated idempotency inputs. The ledger key is
// (bound AgentID, RequestID); Tool and ArgsHash are compared after lookup.
type AgentMCPCall struct {
	RequestID string
	Tool      string
	ArgsHash  string
	args      mcpArgs
}

// ParseAgentMCPCall is shared by live calls and any recovery lookup. It hashes
// validated arguments independently of the request key and transport identity.
func ParseAgentMCPCall(call guestwork.GuestCall) (AgentMCPCall, error) {
	var a mcpArgs
	var requestID string
	if call.Name != "report" && call.Name != "ask" && call.Name != "inbox" {
		return AgentMCPCall{}, ErrDenied
	}
	parsed, err := call.Parse()
	if err != nil {
		return AgentMCPCall{}, ErrInvalid
	}
	switch v := parsed.(type) {
	case guestwork.GuestReportArgs:
		requestID = v.RequestID
		a.Summary, a.Changed, a.Verified, a.Next = v.Summary, v.Changed, v.Verified, v.Next
		a.Refs, a.ReplyToID = v.Refs, v.ReplyToID
	case guestwork.GuestAskArgs:
		requestID = v.RequestID
		a.Question, a.Options, a.Refs = v.Question, v.Options, v.Refs
		a.Wait, a.Deadline, a.OnExpire = *v.Wait, v.Deadline, v.OnExpire
	case guestwork.GuestInboxArgs:
		requestID = v.RequestID
		a.AckIDs = v.AckIDs
		if v.Limit != nil {
			a.Limit = *v.Limit
		}
	default:
		return AgentMCPCall{}, ErrDenied
	}
	if !validRefs(a.Refs, a.ReplyToID) {
		return AgentMCPCall{}, ErrInvalid
	}
	return AgentMCPCall{RequestID: requestID, Tool: call.Name, ArgsHash: hashAgentJSON(a), args: a}, nil
}

type AgentMCPResult struct {
	MessageID string          `json:"message_id,omitempty"`
	AskID     string          `json:"ask_id,omitempty"`
	Deadline  int64           `json:"deadline,omitempty"`
	State     string          `json:"state,omitempty"`
	Answer    *DeliveryItem   `json:"answer,omitempty"`
	Inbox     *[]DeliveryItem `json:"inbox,omitempty"`
	Items     *[]DeliveryItem `json:"items,omitempty"`
	HasMore   *bool           `json:"has_more,omitempty"`
}

// CallAgentMCP takes identity and turn from the parent connection. ctx is
// cancelled when that call/connection is gone. Its cancellation never discards
// a question/answer already committed to the timeline.
func (r *Router) CallAgentMCP(ctx context.Context, b AgentBinding, turnNo int64, name string, raw json.RawMessage) (AgentMCPResult, error) {
	call, err := ParseAgentMCPCall(guestwork.GuestCall{Name: name, Args: raw})
	if err != nil {
		return AgentMCPResult{}, err
	}
	for {
		out, waiting, err := r.agentMCPStep(ctx, b, turnNo, call)
		if ctx.Err() != nil {
			return AgentMCPResult{}, ctx.Err()
		}
		if err != nil || !waiting {
			return out, err
		}
		// No DB/transport lock or execution lease transition while suspended.
		// Check persisted state even if the wake from an answer was lost.
		left := time.UnixMilli(out.Deadline).Sub(r.now())
		timer := time.NewTimer(min(250*time.Millisecond, max(time.Millisecond, left)))
		select {
		case <-ctx.Done():
			timer.Stop()
			return AgentMCPResult{}, ctx.Err()
		case <-timer.C:
		}
	}
}

func (r *Router) agentMCPStep(ctx context.Context, b AgentBinding, turnNo int64, input AgentMCPCall) (result AgentMCPResult, waiting bool, err error) {
	args := input.args
	_, err = r.Log.Write(ctx, func(w *store.Writer) error {
		db, err := r.agentLedger(w)
		if err != nil {
			return err
		}
		a, err := boundAgent(db, b)
		if err != nil {
			return err
		}
		c, err := r.agentConversation(w, a)
		if err != nil {
			return err
		}
		turn, err := db.ActiveAgentPrompt(a.ID)
		if errors.Is(err, store.ErrNotFound) {
			return ErrStaleVersion
		}
		if err != nil {
			return err
		}
		if turn.TurnNo != turnNo || !matchesAgentTurn(a, turn) {
			return ErrStaleVersion
		}
		now := r.now()
		call, err := db.AgentCall(a.ID, input.RequestID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		exists := err == nil
		if exists && (call.Tool != input.Tool || call.ArgsHash != input.ArgsHash) {
			return ErrIdempotencyConflict
		}
		if exists && call.State != "intended" && call.State != "committed" {
			return ErrStaleVersion
		}
		deadline, authErr := r.authorizeAgent(ctx, w, a, AgentMCP, now)
		// An existing blocking caller can collect a terminal status after
		// closure/expiry, but it cannot retrieve anything new after revocation.
		if authErr != nil && !(exists && input.Tool == "ask" && args.Wait && call.TurnNo == turnNo && call.RuntimeEpoch == a.RuntimeEpoch) {
			return authErr
		}
		if !exists {
			for _, id := range args.Refs {
				if _, err := w.ResolveMessage(c.ID, id); err != nil {
					return err
				}
			}
			call = store.AgentCall{AgentID: a.ID, RequestID: input.RequestID, TurnNo: turnNo, RuntimeEpoch: a.RuntimeEpoch, Tool: input.Tool, ArgsHash: input.ArgsHash, State: "intended"}
			switch input.Tool {
			case "report":
				call.ResultRef, err = r.appendAgentReport(ctx, w, db, c, a, args, now)
				if args.ReplyToID == "" {
					call.ReportSummary = resultReportLine(args.Summary)
				}
			case "ask":
				call.ResultRef, err = r.appendAgentAsk(ctx, w, db, c, a, args, now, deadline)
			case "inbox":
				err = r.ackAgentInbox(db, turn, input.RequestID, args.AckIDs, now.UnixMilli())
			}
			if err != nil {
				return err
			}
			if err := db.PutAgentCall(call, 0, false); err != nil {
				return err
			}
			call, err = db.AgentCall(a.ID, input.RequestID)
			if err != nil {
				return err
			}
		}
		return r.agentMCPResult(ctx, w, db, a, c, turn, call, args, now, authErr, &result, &waiting)
	})
	if err != nil {
		return AgentMCPResult{}, false, err
	}
	return result, waiting, nil
}

func (r *Router) agentMCPResult(ctx context.Context, w *store.Writer, db AgentLedger, a store.AgentRef, c store.Conversation,
	turn store.PromptIntent, call store.AgentCall, args mcpArgs, now time.Time, authErr error, out *AgentMCPResult, waiting *bool) error {
	sameTurn := call.TurnNo == turn.TurnNo && call.RuntimeEpoch == turn.RuntimeEpoch
	out.MessageID = call.ResultRef
	var answerID string
	if call.Tool == "ask" {
		ask, err := db.AgentAsk(call.ResultRef)
		if err != nil {
			return err
		}
		if ask.AgentID != a.ID {
			return ErrDenied
		}
		if ask.State == "open" && ask.Deadline <= now.UnixMilli() {
			if err := r.finishAgentAsk(ctx, w, db, c, ask, "expired", "", now); err != nil {
				return err
			}
			ask.State = "expired"
		}
		if ask.State == "open" && (errors.Is(authErr, ErrDenied) || errors.Is(authErr, ErrStaleVersion)) {
			if err := r.finishAgentAsk(ctx, w, db, c, ask, "closed", "", now); err != nil {
				return err
			}
			ask.State = "closed"
		}
		out.AskID, out.Deadline, out.State = ask.MessageID, ask.Deadline, ask.State
		if authErr != nil {
			if ask.State != "expired" && ask.State != "closed" {
				return authErr
			}
			items := []DeliveryItem{}
			out.Inbox = &items
			return nil
		}
		if sameTurn && ask.Wait && ask.State == "open" {
			*waiting = true
			return nil
		}
		if sameTurn && ask.Wait && ask.State == "answered" {
			answerID = ask.AnswerMessageID
		}
	}
	entries := []AgentDelivery{}
	var hasMore bool
	if sameTurn && call.State == "intended" {
		limit := args.Limit
		if limit == 0 {
			limit = maxAgentBatch
		}
		if r.Agents.Modes(a, store.DeliveryPiggyback) {
			var err error
			entries, err = db.PendingAgentDeliveries(a.ID, store.DeliveryPiggyback, limit+1)
			if err != nil {
				return err
			}
			hasMore = len(entries) > limit
			entries = entries[:min(len(entries), limit)]
		}
		if answerID != "" && !slices.Contains(deliveryIDs(entries), answerID) {
			// A queued answer can satisfy its own blocker, never another
			// call. Claim atomically with the ordinary piggyback batch.
			entries = append(entries, AgentDelivery{MessageID: answerID})
		}
		entries, hasMore, err := limitAgentMCPBatch(ctx, w, a, entries, answerID, hasMore)
		if err != nil {
			return err
		}
		outEntries := entries
		if len(outEntries) != 0 {
			if err := db.ClaimAgentDeliveries(store.DeliveryClaim{AgentID: a.ID, TurnNo: turn.TurnNo, RuntimeEpoch: a.RuntimeEpoch,
				SessionIncarnation: a.SessionIncarnation, RequestID: call.RequestID, MessageIDs: deliveryIDs(outEntries)}); err != nil {
				return err
			}
		}
		call.ResultMessageIDs, call.State = deliveryIDs(outEntries), "committed"
		if err := db.PutAgentCall(call, call.Version, hasMore); err != nil {
			return err
		}
		return r.renderAgentMCPResult(ctx, w, a, call.Tool, outEntries, answerID, hasMore, out)
	} else if sameTurn {
		for _, id := range call.ResultMessageIDs {
			entries = append(entries, AgentDelivery{MessageID: id})
		}
		var err error
		hasMore, err = db.AgentCallHasMore(a.ID, call.RequestID)
		if err != nil {
			return err
		}
	}
	return r.renderAgentMCPResult(ctx, w, a, call.Tool, entries, answerID, hasMore, out)
}

func limitAgentMCPBatch(ctx context.Context, w *store.Writer, a store.AgentRef, entries []AgentDelivery, answerID string, hasMore bool) ([]AgentDelivery, bool, error) {
	items, err := renderAgentItems(ctx, w, a, entries)
	if err != nil {
		return nil, false, err
	}
	// Leave room for the framed result. The answer is never deferred behind
	// ordinary piggyback messages. Oversized batches leave unclaimed rows.
	selected, overflow := budgetAgentItems(items, guestwork.MaxGuestToolResult-2048, answerID)
	if answerID != "" && len(selected) == 0 {
		return nil, false, ErrUnsupportedDelivery
	}
	out := make([]AgentDelivery, 0, len(selected))
	for _, i := range selected {
		out = append(out, entries[i])
	}
	return out, hasMore || overflow, nil
}

func (r *Router) renderAgentMCPResult(ctx context.Context, w *store.Writer, a store.AgentRef, tool string, entries []AgentDelivery, answerID string, hasMore bool, out *AgentMCPResult) error {
	items, err := renderAgentItems(ctx, w, a, entries)
	if err != nil {
		return err
	}
	if answerID != "" {
		if i := slices.IndexFunc(items, func(d DeliveryItem) bool { return d.ID == answerID }); i >= 0 {
			d := items[i]
			out.Answer = &d
			items = slices.Delete(items, i, i+1)
		}
	}
	if tool == "inbox" {
		out.Items, out.HasMore = &items, &hasMore
	} else {
		out.Inbox = &items
	}
	return nil
}

// CheckAgentMCPReturn revalidates a prepared result before the parent sends it.
// Committing a tool effect does not reserve the right to send after revocation.
func (r *Router) CheckAgentMCPReturn(ctx context.Context, b AgentBinding, turnNo int64) error {
	_, err := r.Log.Write(ctx, func(w *store.Writer) error {
		db, err := r.agentLedger(w)
		if err != nil {
			return err
		}
		a, err := boundAgent(db, b)
		if err != nil {
			return err
		}
		if _, err := r.agentConversation(w, a); err != nil {
			return err
		}
		turn, err := db.ActiveAgentPrompt(a.ID)
		if errors.Is(err, store.ErrNotFound) {
			return ErrStaleVersion
		}
		if err != nil {
			return err
		}
		if turn.TurnNo != turnNo || !matchesAgentTurn(a, turn) {
			return ErrStaleVersion
		}
		_, err = r.authorizeAgent(ctx, w, a, AgentMCP, r.now())
		return err
	})
	return err
}

// ConfirmAgentMCP records ACP evidence for a specific durable result. An
// observation of an earlier return is not a new send or an authorization.
func (r *Router) ConfirmAgentMCP(ctx context.Context, b AgentBinding, turnNo int64, requestID, evidenceID string) error {
	if !validID(b.AgentID) || b.RuntimeEpoch <= 0 || b.SessionIncarnation <= 0 || turnNo <= 0 || !validID(requestID) || !validID(evidenceID) {
		return ErrInvalid
	}
	_, err := r.Log.Write(ctx, func(w *store.Writer) error {
		db, err := r.agentLedger(w)
		if err != nil {
			return err
		}
		c, err := db.AgentCall(b.AgentID, requestID)
		if err != nil {
			return err
		}
		if c.AgentID != b.AgentID || c.TurnNo != turnNo || c.RuntimeEpoch != b.RuntimeEpoch || c.State != "committed" && c.State != "rejected" {
			return ErrStaleVersion
		}
		// The native ledger matches the original claim, including its
		// incarnation, and a recorded release if the result was retired.
		// Neither the current owner nor the active turn authorizes this fact.
		turn := store.PromptIntent{AgentID: b.AgentID, TurnNo: turnNo, RuntimeEpoch: b.RuntimeEpoch, SessionIncarnation: b.SessionIncarnation}
		at := r.now().UnixMilli()
		for _, id := range c.ResultMessageIDs {
			if err := db.RecordAgentDelivery(agentEvidence(turn, AgentDelivery{MessageID: id, RequestID: requestID}, "inbox_returned", evidenceID, at)); err != nil {
				return err
			}
		}
		// Late evidence can settle delivery but cannot select a result for a
		// turn already ended, superseded or being cancelled.
		if c.ReportSummary != "" && c.ReportReceipt == "" && c.State == "committed" {
			active, err := db.ActiveAgentPrompt(b.AgentID)
			if errors.Is(err, store.ErrNotFound) {
				return nil
			}
			if err != nil {
				return err
			}
			if active.TurnNo == turnNo && active.RuntimeEpoch == b.RuntimeEpoch && active.SessionIncarnation == b.SessionIncarnation && active.State != "cancelling" {
				c.ReportReceipt = evidenceID
				return db.PutAgentCall(c, c.Version, c.ResultHasMore)
			}
		}
		return nil
	})
	return err
}

func resultReportLine(text string) string {
	body, _ := SplitHelperOutput(redact.Mask(text))
	line, _, _ := strings.Cut(body, "\n")
	line = strings.Join(strings.Fields(line), " ")
	const limit = 120
	if utf8.RuneCountInString(line) > limit {
		line = string([]rune(line)[:limit])
	}
	return line
}

func (r *Router) ackAgentInbox(db AgentLedger, turn store.PromptIntent, requestID string, ids []string, at int64) error {
	for _, id := range ids {
		// This is the original accepted MCP claim, not the caller's guess
		// about what was included in an earlier result.
		e, err := db.ReturnedAgentDelivery(turn.AgentID, id)
		if err != nil {
			return err
		}
		if e.AgentID != turn.AgentID || e.MessageID != id || e.RequestID == "" || e.Kind != "inbox_returned" ||
			e.RuntimeEpoch != turn.RuntimeEpoch || e.SessionIncarnation != turn.SessionIncarnation || e.TurnNo > turn.TurnNo {
			return ErrDenied
		}
		e.Kind, e.EvidenceID, e.ObservedAt = "inbox_ack", "ack:"+requestID, at
		if err := db.RecordAgentDelivery(e); err != nil {
			return err
		}
	}
	return nil
}

func (r *Router) appendAgentReport(ctx context.Context, w *store.Writer, db AgentLedger, c store.Conversation, a store.AgentRef, args mcpArgs, now time.Time) (string, error) {
	agent, bot := Actor{Kind: ActorAgent, ID: a.ID}, Actor{Kind: ActorBot, ID: a.BotID}
	routes := []event.BotRoute{inboxRoute(agent, bot, RouteDirect, KindReport, false, now, Actor{})}
	if args.ReplyToID != "" {
		var sender, state, kind string
		var deadline int64
		if err := w.Tx().QueryRowContext(ctx, `SELECT b.sender,i.state,b.kind,COALESCE(b.deadline,0) FROM bot_messages b JOIN bot_inbox i ON i.message_id=b.id
			WHERE b.id=? AND b.conversation_id=? AND i.recipient=? AND i.copy=0`, args.ReplyToID, c.ID, participant(agent)).Scan(&sender, &state, &kind, &deadline); err != nil {
			return "", notFound(err)
		}
		if state != "delivered" && state != "read" || kind == string(KindAsk) && deadline <= now.UnixMilli() {
			return "", ErrStaleVersion
		}
		switch sender {
		case "user":
			routes = append(routes, inboxRoute(agent, Actor{Kind: ActorUser, ID: "user"}, RouteDirect, KindReport, false, now, Actor{}))
		case participant(bot):
		default:
			return "", ErrDenied
		}
	}
	summary, diagnostics := SplitHelperOutput(args.Summary)
	body := []string{summary}
	logs := []string{diagnostics}
	for _, part := range []struct{ label, text string }{{"改动（自述）", args.Changed}, {"验证（自述）", args.Verified}, {"下一步（自述）", args.Next}} {
		text, log := SplitHelperOutput(part.text)
		if text != "" {
			body = append(body, part.label+"：\n"+text)
		}
		if log != "" {
			logs = append(logs, log)
		}
	}
	if err := appendAgentRunLog(ctx, w, a, now, strings.TrimSpace(strings.Join(logs, "\n"))); err != nil {
		return "", err
	}
	out, err := appendMessage(ctx, w, now, c, agent, event.MessagePayload{Content: strings.TrimSpace(strings.Join(body, "\n\n"))}, event.BotMessageRoutedPayload{
		MessageID: ids.New(), Kind: string(KindReport), Routes: routes, Refs: args.Refs, ReplyToID: args.ReplyToID,
		Flags: encodeFlags(MessageFlags{Summary: MessageSummary(summary)}),
	})
	if err != nil || args.ReplyToID == "" {
		return out.MessageID, err
	}
	err = db.RecordAgentReplyReference(store.AgentReplyReference{
		AgentID: a.ID, RuntimeEpoch: a.RuntimeEpoch, SessionIncarnation: a.SessionIncarnation,
		MessageID: args.ReplyToID, ReplyID: out.MessageID, ObservedAt: now.UnixMilli(),
	})
	return out.MessageID, err
}
