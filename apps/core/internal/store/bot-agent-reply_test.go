package store

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
)

func appendAgentReplyFixture(w *Writer, a AgentRef, id, kind, original string, at int64, explicit bool) error {
	p := event.BotMessageRoutedPayload{ConversationID: a.ConversationID, MessageID: id, From: "agent:" + a.ID, Origin: "agent", Kind: kind,
		Refs: []string{original}, Routes: []event.BotRoute{{Recipient: "user", Authority: "data"}}}
	if explicit {
		p.ReplyToID = original
	}
	if kind == "ask" {
		p.Deadline, p.ExpiresAction = at+60000, "close"
	}
	_, _, err := w.AppendBotMessage(botEvent(event.MessageAssistant, event.ActorSystem, a.ConversationID+"-thread", at, event.MessagePayload{
		MessageID: id, Content: "Agent reply",
	}), p)
	return err
}

func proveAgentReplyInputs(t *testing.T, f agentStoreFixture, a AgentRef, ids ...string) PromptIntent {
	t.Helper()
	var turn PromptIntent
	botWrite(t, f.st, func(w *Writer) error {
		var err error
		turn, err = w.BeginAgentPrompt(messagingPrompt(a, "reply-inputs", ids...))
		if err != nil {
			return err
		}
		for _, id := range ids {
			if err := w.RecordAgentDelivery(DeliveryEvidence{AgentID: a.ID, MessageID: id, TurnNo: turn.TurnNo, RuntimeEpoch: turn.RuntimeEpoch,
				SessionIncarnation: turn.SessionIncarnation, EvidenceID: "accepted", Kind: "prompt_accepted", ObservedAt: f.now + 1}); err != nil {
				return err
			}
		}
		return nil
	})
	return turn
}

func TestBotAgentReplyReferenceRequiresExplicitScopedDeliveredReply(t *testing.T) {
	f := newAgentStoreFixture(t)
	a := f.start(t, f.task(t, "p", "a", true))
	b := f.start(t, f.task(t, "other", "b", true))
	for _, id := range []string{"delivered", "unaccepted", "copy"} {
		f.message(t, a, id, "queue")
	}
	f.message(t, b, "foreign", "queue")
	botWrite(t, f.st, func(w *Writer) error {
		// Simulate a historical copy row; new P3 routing does not insert one.
		if _, err := w.tx.Exec(`UPDATE bot_inbox SET copy=1,authority='data',state=NULL WHERE message_id='copy'`); err != nil {
			return err
		}
		for _, id := range []string{"other-recipient", "both-recipients"} {
			routes := []event.BotRoute{{Recipient: "bot:" + a.BotID, Authority: "instruction"}}
			if id == "both-recipients" {
				routes = append(routes, event.BotRoute{Recipient: "agent:" + a.ID, Authority: "instruction"})
			}
			if _, _, err := w.AppendBotMessage(botMessage(a.ConversationID+"-thread", id, "original", f.now-10), event.BotMessageRoutedPayload{
				ConversationID: a.ConversationID, MessageID: id, From: "user", Origin: "user", Kind: "chat", Delivery: "queue", Routes: routes,
			}); err != nil {
				return err
			}
		}
		return appendAgentReplyFixture(w, a, "written-before-delivery", "report", "delivered", f.now, true)
	})
	proveAgentReplyInputs(t, f, a, "delivered", "both-recipients")
	proveAgentReplyInputs(t, f, b, "foreign")
	botWrite(t, f.st, func(w *Writer) error {
		for _, p := range []struct{ id, kind, original string }{
			{"correct", "report", "delivered"}, {"refs-only", "report", "delivered"},
			{"chat", "chat", "delivered"}, {"ask-with-reply-to", "ask", "delivered"},
			{"reply-to-unaccepted", "report", "unaccepted"},
		} {
			if err := appendAgentReplyFixture(w, a, p.id, p.kind, p.original, f.now+2, p.id != "refs-only"); err != nil {
				return err
			}
		}
		if err := appendAgentReplyFixture(w, b, "foreign-reply", "report", "foreign", f.now+2, true); err != nil {
			return err
		}
		_, _, err := w.AppendBotMessage(botAssistant(a.ConversationID+"-thread", "bot-report", "bot text", f.now+2), event.BotMessageRoutedPayload{
			ConversationID: a.ConversationID, MessageID: "bot-report", From: "bot:" + a.BotID, Origin: "bot", Kind: "report",
			ReplyToID: "both-recipients", Routes: []event.BotRoute{{Recipient: "user", Authority: "data"}},
		})
		return err
	})
	valid := AgentReplyReference{AgentID: a.ID, RuntimeEpoch: a.RuntimeEpoch, SessionIncarnation: a.SessionIncarnation,
		MessageID: "delivered", ReplyID: "correct", ObservedAt: f.now + 3}
	for _, tc := range []struct {
		name   string
		change func(*AgentReplyReference)
	}{
		{"stale-epoch", func(r *AgentReplyReference) { r.RuntimeEpoch++ }},
		{"wrong-incarnation", func(r *AgentReplyReference) { r.SessionIncarnation++ }},
		{"missing-original", func(r *AgentReplyReference) { r.MessageID = "missing" }},
		{"missing-reply", func(r *AgentReplyReference) { r.ReplyID = "missing" }},
		{"copy", func(r *AgentReplyReference) { r.MessageID = "copy" }},
		{"other-recipient", func(r *AgentReplyReference) { r.MessageID = "other-recipient" }},
		{"original-in-other-child", func(r *AgentReplyReference) { r.MessageID, r.ReplyID = "foreign", "foreign-reply" }},
		{"reply-in-other-child", func(r *AgentReplyReference) { r.ReplyID = "foreign-reply" }},
		{"non-agent-sender", func(r *AgentReplyReference) { r.MessageID, r.ReplyID = "both-recipients", "bot-report" }},
		{"chat-kind", func(r *AgentReplyReference) { r.ReplyID = "chat" }},
		{"ask-with-explicit-reply-to", func(r *AgentReplyReference) { r.ReplyID = "ask-with-reply-to" }},
		{"refs-only", func(r *AgentReplyReference) { r.ReplyID = "refs-only" }},
		{"wrong-explicit-target", func(r *AgentReplyReference) { r.MessageID = "both-recipients" }},
		{"not-delivered", func(r *AgentReplyReference) { r.MessageID, r.ReplyID = "unaccepted", "reply-to-unaccepted" }},
		{"before-delivery", func(r *AgentReplyReference) { r.ReplyID = "written-before-delivery" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bad := valid
			tc.change(&bad)
			agentWriteError(t, f.st, ErrBotConflict, func(w *Writer) error { return w.RecordAgentReplyReference(bad) })
		})
	}
	agentWriteError(t, f.st, ErrBotConflict, func(w *Writer) error {
		if _, err := w.tx.Exec(`UPDATE auto_work SET execution_protocol='' WHERE id=?`, a.TaskID); err != nil {
			return err
		}
		return w.RecordAgentReplyReference(valid)
	})
	agentWriteError(t, f.st, ErrBotConflict, func(w *Writer) error {
		// A pre-P3 or inconsistent receipt label is not delivery evidence.
		if _, err := w.tx.Exec(`UPDATE bot_inbox SET state='delivered',delivered_at=? WHERE message_id='unaccepted'`, f.now+1); err != nil {
			return err
		}
		ref := valid
		ref.MessageID, ref.ReplyID = "unaccepted", "reply-to-unaccepted"
		return w.RecordAgentReplyReference(ref)
	})
	agentWriteError(t, f.st, ErrBotConflict, func(w *Writer) error {
		return w.RecordBotReceipt(valid.MessageID, "agent:"+a.ID, "replied", valid.ReplyID, false, valid.ObservedAt)
	})
	agentWriteError(t, f.st, ErrBotConflict, func(w *Writer) error {
		_, err := w.appendAgentFact(event.BotAgentReplyReferenced, b.TaskID, valid.ObservedAt, valid)
		return err
	})
	if rows, err := f.st.BotMessageRoutes(t.Context(), valid.MessageID); err != nil || len(rows) != 1 || rows[0].Receipt.State != "delivered" {
		t.Fatalf("rejected input changed receipt: %+v %v", rows, err)
	}
}

func TestBotAgentReplyReferenceIsDurableAndMonotonic(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hub.db")
	f := newAgentStoreFixtureAt(t, path)
	a := f.start(t, f.task(t, "p", "a", true))
	f.message(t, a, "for-prompt", "queue")
	f.message(t, a, "for-mcp", "piggyback")
	turn := proveAgentReplyInputs(t, f, a, "for-prompt")
	botWrite(t, f.st, func(w *Writer) error {
		claim := DeliveryClaim{AgentID: a.ID, TurnNo: turn.TurnNo, RuntimeEpoch: a.RuntimeEpoch, SessionIncarnation: a.SessionIncarnation,
			RequestID: "inbox", MessageIDs: []string{"for-mcp"}}
		call := AgentCall{AgentID: a.ID, RequestID: claim.RequestID, TurnNo: turn.TurnNo, RuntimeEpoch: a.RuntimeEpoch,
			Tool: "inbox", ArgsHash: "inbox", State: "intended"}
		if err := w.PutAgentCall(call, 0); err != nil {
			return err
		}
		call, err := w.AgentCall(a.ID, claim.RequestID)
		if err != nil {
			return err
		}
		if err := w.ClaimAgentDeliveries(claim); err != nil {
			return err
		}
		call.State, call.ResultMessageIDs = "committed", claim.MessageIDs
		if err := w.PutAgentCall(call, call.Version); err != nil {
			return err
		}
		proof := DeliveryEvidence{AgentID: a.ID, MessageID: "for-mcp", TurnNo: turn.TurnNo, RuntimeEpoch: a.RuntimeEpoch,
			SessionIncarnation: a.SessionIncarnation, RequestID: claim.RequestID, EvidenceID: "returned", Kind: "inbox_returned", ObservedAt: f.now + 1}
		if err := w.RecordAgentDelivery(proof); err != nil {
			return err
		}
		proof.EvidenceID, proof.Kind, proof.ObservedAt = "ack", "inbox_ack", f.now+2
		return w.RecordAgentDelivery(proof)
	})
	for _, delivery := range []string{"prompt", "mcp"} {
		ref := AgentReplyReference{AgentID: a.ID, RuntimeEpoch: a.RuntimeEpoch, SessionIncarnation: a.SessionIncarnation,
			MessageID: "for-" + delivery, ReplyID: delivery + "-reply", ObservedAt: f.now + 4}
		reply := func(w *Writer) error {
			if err := appendAgentReplyFixture(w, a, ref.ReplyID, "report", ref.MessageID, f.now+3, true); err != nil {
				return err
			}
			return w.RecordAgentReplyReference(ref)
		}
		aborted := errors.New("abort reply transaction")
		agentWriteError(t, f.st, aborted, func(w *Writer) error {
			if err := reply(w); err != nil {
				return err
			}
			return aborted
		})
		if rows, err := f.st.BotMessageRoutes(t.Context(), ref.ReplyID); err != nil || len(rows) != 0 {
			t.Fatalf("rolled-back reply leaked: %+v %v", rows, err)
		}
		evs := botWrite(t, f.st, reply)
		if n := len(evs); n < 2 || evs[n-2].Type != event.BotAgentReplyReferenced || evs[n-1].Type != event.BotMessageReceipt {
			t.Fatalf("missing private proof/public receipt: %+v", evs)
		}
		pub, err := f.st.EventsSince(t.Context(), evs[len(evs)-2].Seq-1, 1)
		if err != nil || len(pub) != 1 || pub[0].Type != event.BotMessageReceipt {
			t.Fatalf("private proof escaped into public replay: %+v %v", pub, err)
		}
		ref.ObservedAt++
		if evs := botWrite(t, f.st, func(w *Writer) error { return w.RecordAgentReplyReference(ref) }); len(evs) != 0 {
			t.Fatalf("exact reply replay emitted events: %+v", evs)
		}
		agentWriteError(t, f.st, ErrBotConflict, func(w *Writer) error {
			ref.ReplyID += "-second"
			if err := appendAgentReplyFixture(w, a, ref.ReplyID, "report", ref.MessageID, ref.ObservedAt, true); err != nil {
				return err
			}
			return w.RecordAgentReplyReference(ref)
		})
		if evs := botWrite(t, f.st, func(w *Writer) error {
			return w.RecordBotReceipt(ref.MessageID, "agent:"+a.ID, "delivered", "", false, ref.ObservedAt)
		}); len(evs) != 0 {
			t.Fatalf("stale delivery changed replied receipt: %+v", evs)
		}
	}
	st := messagingStoreReopen(t, f.st, path)
	for delivery, readAt := range map[string]int64{"mcp": f.now + 2, "prompt": f.now + 4} {
		rows, err := st.BotMessageRoutes(t.Context(), "for-"+delivery)
		if err != nil || len(rows) != 1 {
			t.Fatalf("receipt for %s missing: %+v %v", delivery, rows, err)
		}
		r := rows[0].Receipt
		if r.State != "replied" || r.DeliveredAt != f.now+1 || r.ReadAt != readAt || r.RepliedAt != f.now+4 || r.ReplyMessageID != delivery+"-reply" {
			t.Fatalf("wrong durable receipt for %s: %+v", delivery, r)
		}
	}
}
