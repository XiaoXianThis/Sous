package store

import (
	"errors"
	"path/filepath"
	"slices"
	"testing"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
)

func messagingPrompt(a AgentRef, key string, ids ...string) PromptIntent {
	return PromptIntent{AgentID: a.ID, RuntimeEpoch: a.RuntimeEpoch, SessionIncarnation: a.SessionIncarnation,
		Key: key, Kind: "messages", IntentHash: key, InputIDs: ids}
}

func messagingStoreReopen(t *testing.T, st *Store, path string) *Store {
	t.Helper()
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	botWrite(t, st, func(w *Writer) error {
		if err := w.EnableBotChat(); err != nil {
			return err
		}
		return w.EnableBotAgents()
	})
	return st
}

func TestBotAgentMessagingWriterReadsAndAskReservation(t *testing.T) {
	f := newAgentStoreFixture(t)
	a := f.start(t, f.task(t, "p", "a", true))
	b := f.start(t, f.task(t, "other", "b", true))
	f.message(t, b, "foreign", "piggyback")
	f.message(t, a, "old-queued", "queue")
	f.message(t, a, "interrupt", "interrupt")
	thread := a.ConversationID + "-thread"
	botWrite(t, f.st, func(w *Writer) error {
		turn, err := w.BeginAgentPrompt(messagingPrompt(a, "first"))
		if err != nil {
			return err
		}
		if got, err := w.ActiveAgentPrompt(a.ID); err != nil || got.Version != turn.Version {
			t.Fatalf("active prompt invisible inside writer: %+v %v", got, err)
		}
		if got, err := w.AgentPromptByKey(a.ID, turn.Key); err != nil || got.Version != turn.Version {
			t.Fatalf("prompt invisible by key: %+v %v", got, err)
		}
		if _, err := w.AgentPromptByKey(b.ID, turn.Key); !errors.Is(err, ErrNotFound) {
			t.Fatalf("foreign prompt key was readable: %v", err)
		}
		for _, lookup := range []struct {
			id  string
			get func(string) (AgentRef, error)
		}{{a.TaskID, w.AgentForTask}, {a.DelegationID, w.AgentForDelegation}} {
			if got, err := lookup.get(lookup.id); err != nil || got != a {
				t.Fatalf("wrong agent resolved: %+v %v", got, err)
			}
		}
		ask := AskState{AgentID: a.ID, MessageID: "question", Deadline: f.now + 60000, OnExpire: "close", Wait: true, State: "open"}
		if _, _, err := w.AppendBotMessage(botEvent(event.MessageAssistant, event.ActorSystem, thread, f.now-2,
			event.MessagePayload{MessageID: ask.MessageID, Content: "Question?"}), event.BotMessageRoutedPayload{
			ConversationID: a.ConversationID, MessageID: ask.MessageID, From: "agent:" + a.ID, Origin: "agent", Kind: "ask", Wait: true,
			Deadline: ask.Deadline, ExpiresAction: ask.OnExpire, Routes: []event.BotRoute{{Recipient: "user", Authority: "data"}},
		}); err != nil {
			return err
		}
		if err := w.PutAgentAsk(ask, 0); err != nil {
			return err
		}
		ask, err = w.AgentAsk(ask.MessageID)
		if err != nil {
			return err
		}
		question := AgentCall{AgentID: a.ID, TurnNo: turn.TurnNo, RuntimeEpoch: a.RuntimeEpoch, RequestID: "ask", Tool: "ask", ArgsHash: "ask", State: "intended", ResultRef: ask.MessageID}
		if err := w.PutAgentCall(question, 0); err != nil {
			return err
		}
		for _, id := range []string{"answer", "first-piggy", "second-piggy", "not-ready"} {
			payload := event.BotMessageRoutedPayload{ConversationID: a.ConversationID, MessageID: id, From: "user", Origin: "user", Kind: "chat",
				Delivery: "piggyback", Routes: []event.BotRoute{{Recipient: "agent:" + a.ID, Authority: "instruction"}}}
			switch id {
			case "answer":
				payload.ReplyToID = ask.MessageID
			case "not-ready":
				payload.Routes[0].ReadyAt = f.now + 60000
			}
			if _, _, err := w.AppendBotMessage(botMessage(thread, id, id, f.now-1), payload); err != nil {
				return err
			}
		}
		ask.State, ask.AnswerMessageID = "answered", "answer"
		if err := w.PutAgentAsk(ask, ask.Version); err != nil {
			return err
		}
		if got, err := w.PendingAgentDeliveries(a.ID, DeliveryPiggyback, 1); err != nil || len(got) != 1 || got[0].MessageID != "first-piggy" ||
			got[0].Mode != DeliveryPiggyback || got[0].ClaimState != "pending" {
			t.Fatalf("mode/readiness/reservation was not filtered before limit: %+v %v", got, err)
		}
		if got, err := w.PendingAgentDeliveries(a.ID, DeliveryPiggyback, 99); err != nil || len(got) != 2 || got[1].MessageID != "second-piggy" {
			t.Fatalf("wrong candidates, or order changed: %+v %v", got, err)
		}
		other := AgentCall{AgentID: a.ID, TurnNo: turn.TurnNo, RuntimeEpoch: a.RuntimeEpoch, RequestID: "other", Tool: "inbox", ArgsHash: "inbox", State: "intended"}
		if err := w.PutAgentCall(other, 0); err != nil {
			return err
		}
		claim := DeliveryClaim{AgentID: a.ID, TurnNo: turn.TurnNo, RuntimeEpoch: a.RuntimeEpoch, SessionIncarnation: a.SessionIncarnation,
			RequestID: other.RequestID, MessageIDs: []string{"answer"}}
		if err := w.ClaimAgentDeliveries(claim); !errors.Is(err, ErrBotConflict) {
			t.Fatalf("another MCP call claimed the reserved answer: %v", err)
		}
		claim.RequestID = question.RequestID
		return w.ClaimAgentDeliveries(claim)
	})
	if got, err := f.st.AgentForDelegation(t.Context(), a.DelegationID); err != nil || got != a {
		t.Fatalf("store and writer delegation lookup disagree: %+v %v", got, err)
	}
	if got, err := f.st.AgentPromptByKey(t.Context(), a.ID, "first"); err != nil || got.State != "intended" {
		t.Fatalf("store prompt by key: %+v %v", got, err)
	}
}

func TestBotAgentMessagingMCPReleaseDoesNotInferNonReturn(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "hub.db")
	f := newAgentStoreFixtureAt(t, path)
	a := f.start(t, f.task(t, "p", "a", true))
	for _, id := range []string{"unsent", "unknown", "partial-missing", "partial-returned"} {
		f.message(t, a, id, "piggyback")
	}
	var turn PromptIntent
	botWrite(t, f.st, func(w *Writer) error {
		var err error
		turn, err = w.BeginAgentPrompt(messagingPrompt(a, "first"))
		if err != nil {
			return err
		}
		for _, result := range []struct {
			key  string
			ids  []string
			more bool
		}{{"unsent", []string{"unsent"}, false}, {"unknown", []string{"unknown"}, false},
			{"partial", []string{"partial-missing", "partial-returned"}, true}, {"empty-more", nil, true}} {
			call := AgentCall{AgentID: a.ID, TurnNo: turn.TurnNo, RuntimeEpoch: a.RuntimeEpoch,
				RequestID: result.key, Tool: "inbox", ArgsHash: result.key, State: "intended"}
			if err := w.PutAgentCall(call, 0); err != nil {
				return err
			}
			call, err = w.AgentCall(a.ID, call.RequestID)
			if err != nil {
				return err
			}
			if len(result.ids) != 0 {
				if err := w.ClaimAgentDeliveries(DeliveryClaim{AgentID: a.ID, TurnNo: turn.TurnNo, RuntimeEpoch: a.RuntimeEpoch,
					SessionIncarnation: a.SessionIncarnation, RequestID: result.key, MessageIDs: result.ids}); err != nil {
					return err
				}
			}
			call.State, call.ResultMessageIDs, call.ResultHasMore = "committed", result.ids, result.more
			if err := w.PutAgentCall(call, call.Version); err != nil {
				return err
			}
		}
		if more, err := w.AgentCallHasMore(a.ID, "empty-more"); err != nil || !more {
			t.Fatalf("empty committed page lost its has_more: %v %v", more, err)
		}
		if _, err := w.ReturnedAgentDelivery(a.ID, "partial-returned"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("committed result was mistaken for return evidence: %v", err)
		}
		return nil
	})
	proof := DeliveryEvidence{AgentID: a.ID, MessageID: "partial-returned", TurnNo: turn.TurnNo, RuntimeEpoch: a.RuntimeEpoch,
		SessionIncarnation: a.SessionIncarnation, RequestID: "partial", EvidenceID: "return-observed", Kind: "inbox_returned", ObservedAt: f.now + 1}
	botWrite(t, f.st, func(w *Writer) error {
		if err := w.RecordAgentDelivery(proof); err != nil {
			return err
		}
		if err := w.EndAgentDeliveries(turn, "done"); err != nil {
			return err
		}
		if active, err := w.AgentTurnDeliveries(turn); err != nil || len(active) != 4 || active[0].ClaimState != "uncertain" || active[0].Accepted ||
			!active[3].Accepted || active[3].RequestID != "partial" {
			t.Fatalf("wrong claim view inside turn: %+v %v", active, err)
		}
		return w.SetAgentPromptState(a.ID, turn.TurnNo, a.RuntimeEpoch, turn.Version, "done")
	})
	st := messagingStoreReopen(t, f.st, path)
	if got, err := st.AgentCall(ctx, a.ID, "empty-more"); err != nil || !got.ResultHasMore || len(got.ResultMessageIDs) != 0 {
		t.Fatalf("reopened page is not exact: %+v %v", got, err)
	}
	release := AgentMCPRelease{AgentID: a.ID, RequestID: "unsent", TurnNo: turn.TurnNo, RuntimeEpoch: a.RuntimeEpoch,
		SessionIncarnation: a.SessionIncarnation, Reason: "not_returned", EvidenceID: "transport-confirmed"}
	evs := botWrite(t, st, func(w *Writer) error {
		if got, err := w.ReturnedAgentDelivery(a.ID, proof.MessageID); err != nil || got != proof {
			t.Fatalf("returned ACK ID did not resolve: %+v %v", got, err)
		}
		partial := release
		partial.RequestID = "partial"
		if err := w.ReleaseAgentMCPDelivery(partial); !errors.Is(err, ErrBotConflict) {
			t.Fatalf("released a batch contradicted by actual return: %v", err)
		}
		if rows, err := w.PendingAgentDeliveries(a.ID, "", 100); err != nil || len(rows) != 0 {
			t.Fatalf("inconclusive handoffs or a partial release became pending: %+v %v", rows, err)
		}
		return w.ReleaseAgentMCPDelivery(release)
	})
	if len(evs) != 1 || evs[0].Type != event.BotAgentMCPReleased {
		t.Fatalf("release audit missing: %+v", evs)
	}
	var audit AgentMCPRelease
	if err := evs[0].Decode(&audit); err != nil || audit != release {
		t.Fatalf("release evidence lost: %+v %v", audit, err)
	}
	botWrite(t, st, func(w *Writer) error {
		if err := w.ReleaseAgentMCPDelivery(release); err != nil {
			return err
		}
		if got, err := w.PendingAgentDeliveries(a.ID, DeliveryPiggyback, 100); err != nil || len(got) != 1 || got[0].MessageID != "unsent" || got[0].ClaimState != "released" {
			t.Fatalf("only the confirmed unreturned result should become pending: %+v %v", got, err)
		}
		if c, err := w.AgentCall(a.ID, release.RequestID); err != nil || c.State != "rejected" || !slices.Equal(c.ResultMessageIDs, []string{"unsent"}) {
			t.Fatalf("retired result can be sent again or lost its audit data: %+v %v", c, err)
		}
		if _, err := w.BeginAgentPrompt(messagingPrompt(a, "unsafe", "unknown")); !errors.Is(err, ErrBotConflict) {
			t.Fatalf("direct prompt bypassed the uncertain claim: %v", err)
		}
		if _, err := w.BeginAgentPrompt(messagingPrompt(a, "next", "unsent")); err != nil {
			return err
		}
		late := proof
		late.MessageID, late.RequestID, late.EvidenceID = "unsent", "unsent", "late"
		if err := w.RecordAgentDelivery(late); err != nil {
			return err
		}
		if _, err := w.ReturnedAgentDelivery(a.ID, late.MessageID); !errors.Is(err, ErrNotFound) {
			t.Fatalf("retired response became an ACK target: %v", err)
		}
		ack := proof
		ack.Kind, ack.EvidenceID = "inbox_ack", "explicit-ack"
		return w.RecordAgentDelivery(ack)
	})
	if got, err := st.BotMessageRoutes(ctx, proof.MessageID); err != nil || len(got) != 1 || got[0].Receipt.State != "read" {
		t.Fatalf("historical receipt did not advance on genuine ACK: %+v %v", got, err)
	}
	if got, err := st.EventsSince(ctx, 0, 1000); err != nil || slices.ContainsFunc(got, func(e event.Event) bool { return e.Type == event.BotAgentMCPReleased }) {
		t.Fatalf("release audit leaked to public replay: %v", err)
	}
}

func TestBotAgentMessagingInterruptRetiredByNewOwner(t *testing.T) {
	f := newAgentStoreFixture(t)
	a := f.start(t, f.task(t, "p", "a", true))
	f.message(t, a, "trigger", "interrupt")
	copy, err := f.st.CopyLease(t.Context(), a.CopyID)
	if err != nil {
		t.Fatal(err)
	}
	var turn PromptIntent
	var in AgentInterruptIntent
	botWrite(t, f.st, func(w *Writer) error {
		var err error
		turn, err = w.BeginAgentPrompt(messagingPrompt(a, "first"))
		if err != nil {
			return err
		}
		in = AgentInterruptIntent{AgentID: a.ID, TurnNo: turn.TurnNo, RuntimeEpoch: a.RuntimeEpoch, SessionIncarnation: a.SessionIncarnation, MessageID: "trigger"}
		if _, err := w.PutInterrupt(in); err != nil {
			return err
		}
		if err := w.ReleaseResourceLease(LeaseRelease{LeaseID: "lease-a", RuntimeEpoch: a.RuntimeEpoch, Kind: "exited", EvidenceID: "exit"}); err != nil {
			return err
		}
		a.RuntimeEpoch, a.State = 2, "recovering"
		if err := w.AcquireResourceLease(f.lease(a, "lease-a-next"), f.limits()); err != nil {
			return err
		}
		copy.RuntimeEpoch = a.RuntimeEpoch
		if err := w.PutCopyLease(copy, copy.Version); err != nil {
			return err
		}
		return w.PutAgent(a, a.Version)
	})
	botWrite(t, f.st, func(w *Writer) error {
		if err := w.ReconcileAgentInterrupt(in, a.RuntimeEpoch, "exit"); !errors.Is(err, ErrBotConflict) {
			t.Fatalf("retired before old turn closed: %v", err)
		}
		if err := w.ReconcileAgentPrompt(a.ID, turn.TurnNo, a.RuntimeEpoch, turn.Version, "interrupted"); err != nil {
			return err
		}
		if err := w.SetAgentInterrupt(in, "drained"); !errors.Is(err, ErrBotConflict) {
			t.Fatalf("old epoch retired the new owner's fence: %v", err)
		}
		if _, err := w.BeginAgentPrompt(messagingPrompt(a, "next", "trigger")); !errors.Is(err, ErrBotConflict) {
			t.Fatalf("bump cleared the old fence by itself: %v", err)
		}
		if err := w.ReconcileAgentInterrupt(in, a.RuntimeEpoch, "exit"); err != nil {
			return err
		}
		_, err := w.BeginAgentPrompt(messagingPrompt(a, "next", "trigger"))
		return err
	})
	if got, err := f.st.AgentInterrupt(t.Context(), a.ID, in.TurnNo); err != nil || got.State != "retired" {
		t.Fatalf("process reconciliation was mistaken for an ACP drain: %+v %v", got, err)
	}
}

func TestBotAgentMessagingInterruptFencesPromptUntilDrain(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hub.db")
	f := newAgentStoreFixtureAt(t, path)
	a := f.start(t, f.task(t, "p", "a", true))
	f.message(t, a, "input", "queue")
	f.message(t, a, "trigger", "interrupt")
	f.message(t, a, "later-trigger", "interrupt")
	var in AgentInterruptIntent
	botWrite(t, f.st, func(w *Writer) error {
		turn, err := w.BeginAgentPrompt(messagingPrompt(a, "first", "input"))
		if err != nil {
			return err
		}
		in = AgentInterruptIntent{AgentID: a.ID, TurnNo: turn.TurnNo, RuntimeEpoch: a.RuntimeEpoch, SessionIncarnation: a.SessionIncarnation, MessageID: "trigger"}
		wrong := in
		wrong.MessageID = "later-trigger"
		if made, err := w.PutInterrupt(wrong); made || !errors.Is(err, ErrBotConflict) {
			t.Fatalf("not the oldest trigger: %v %v", made, err)
		}
		if made, err := w.PutInterrupt(in); !made || err != nil {
			t.Fatalf("first interrupt was not reserved: %v %v", made, err)
		}
		if made, err := w.PutInterrupt(in); made || err != nil {
			t.Fatalf("interrupt replay authorized a second dispatch: %v %v", made, err)
		}
		if err := w.SetAgentInterrupt(in, "drained"); !errors.Is(err, ErrBotConflict) {
			t.Fatalf("drain accepted before the old turn closed: %v", err)
		}
		if err := w.SetAgentInterrupt(in, "failed"); err != nil {
			return err
		}
		if err := w.RecordAgentDelivery(DeliveryEvidence{AgentID: a.ID, MessageID: "input", TurnNo: turn.TurnNo, RuntimeEpoch: a.RuntimeEpoch,
			SessionIncarnation: a.SessionIncarnation, EvidenceID: "accepted", Kind: "prompt_accepted", ObservedAt: f.now + 1}); err != nil {
			return err
		}
		if err := w.EndAgentDeliveries(turn, "cancelled"); err != nil {
			return err
		}
		return w.SetAgentPromptState(a.ID, turn.TurnNo, a.RuntimeEpoch, turn.Version, "cancelled")
	})
	st := messagingStoreReopen(t, f.st, path)
	agentWriteError(t, st, ErrBotConflict, func(w *Writer) error {
		_, err := w.BeginAgentPrompt(messagingPrompt(a, "next", "trigger"))
		return err
	})
	if got, err := st.AgentInterrupt(t.Context(), a.ID, 0); err != nil || got.State != "uncertain" || got.MessageID != in.MessageID {
		t.Fatalf("unresolved fence did not survive reopen: %+v %v", got, err)
	}
	botWrite(t, st, func(w *Writer) error {
		bad := in
		bad.SessionIncarnation++
		if err := w.SetAgentInterrupt(bad, "drained"); !errors.Is(err, ErrBotConflict) {
			t.Fatalf("another incarnation drained the fence: %v", err)
		}
		if err := w.SetAgentInterrupt(in, "drained"); err != nil {
			return err
		}
		if got, err := w.PendingAgentDeliveries(a.ID, "", 100); err != nil || len(got) != 3 || got[0].MessageID != "input" || !got[0].Replayed {
			t.Fatalf("cancelled prompt input not marked for replay: %+v %v", got, err)
		}
		next, err := w.BeginAgentPrompt(messagingPrompt(a, "next", "input", "trigger"))
		if err != nil {
			return err
		}
		if got, err := w.AgentTurnDeliveries(next); err != nil || len(got) != 2 || !got[0].Replayed || got[0].Accepted {
			t.Fatalf("replayed input was mistaken for accepted in the new turn: %+v %v", got, err)
		}
		return nil
	})
	if _, err := st.AgentInterrupt(t.Context(), a.ID, 0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("drained fence remained unresolved: %v", err)
	}
	if got, err := st.AgentInterrupt(t.Context(), a.ID, in.TurnNo); err != nil || got.State != "drained" {
		t.Fatalf("drained turn lost its audit: %+v %v", got, err)
	}
}
