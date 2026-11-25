package store

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
)

func claimMCPReturnFixture(t *testing.T, f agentStoreFixture, a AgentRef, request string) (PromptIntent, DeliveryEvidence) {
	t.Helper()
	var turn PromptIntent
	botWrite(t, f.st, func(w *Writer) error {
		var err error
		turn, err = w.BeginAgentPrompt(messagingPrompt(a, request))
		if err != nil {
			return err
		}
		c := AgentCall{AgentID: a.ID, TurnNo: turn.TurnNo, RuntimeEpoch: a.RuntimeEpoch, RequestID: request, Tool: "inbox", ArgsHash: request, State: "intended"}
		if err := w.PutAgentCall(c, 0); err != nil {
			return err
		}
		c, err = w.AgentCall(a.ID, request)
		if err != nil {
			return err
		}
		claim := DeliveryClaim{AgentID: a.ID, TurnNo: turn.TurnNo, RuntimeEpoch: a.RuntimeEpoch, SessionIncarnation: a.SessionIncarnation,
			RequestID: request, MessageIDs: []string{"piggyback"}}
		if err := w.ClaimAgentDeliveries(claim); err != nil {
			return err
		}
		c.State, c.ResultMessageIDs = "committed", claim.MessageIDs
		return w.PutAgentCall(c, c.Version)
	})
	return turn, DeliveryEvidence{AgentID: a.ID, MessageID: "piggyback", TurnNo: turn.TurnNo, RuntimeEpoch: a.RuntimeEpoch,
		SessionIncarnation: a.SessionIncarnation, RequestID: request, EvidenceID: "return-" + request, Kind: "inbox_returned", ObservedAt: f.now + 1}
}

func cancelMCPReturnFixture(t *testing.T, f agentStoreFixture, turn PromptIntent) {
	t.Helper()
	botWrite(t, f.st, func(w *Writer) error {
		if err := w.EndAgentDeliveries(turn, "cancelled"); err != nil {
			return err
		}
		return w.SetAgentPromptState(turn.AgentID, turn.TurnNo, turn.RuntimeEpoch, turn.Version, "cancelled")
	})
}

func releaseMCPReturnFixture(t *testing.T, f agentStoreFixture, p DeliveryEvidence) {
	t.Helper()
	botWrite(t, f.st, func(w *Writer) error {
		return w.ReleaseAgentMCPDelivery(AgentMCPRelease{AgentID: p.AgentID, RequestID: p.RequestID,
			TurnNo: p.TurnNo, RuntimeEpoch: p.RuntimeEpoch, SessionIncarnation: p.SessionIncarnation,
			Reason: "not_returned", EvidenceID: "release-" + p.RequestID})
	})
}

func assertMCPReturnReceipt(t *testing.T, st *Store, p DeliveryEvidence) {
	t.Helper()
	routes, err := st.BotMessageRoutes(t.Context(), p.MessageID)
	if err != nil || len(routes) != 1 || routes[0].Receipt.State != "delivered" || routes[0].Receipt.DeliveredAt != p.ObservedAt ||
		routes[0].Receipt.ReadAt != 0 || routes[0].Receipt.RepliedAt != 0 || routes[0].ProcessedAt != 0 {
		t.Fatalf("delivery receipt did not retain first proof without processing: %+v %v", routes, err)
	}
}

func rejectMCPReturnBindingDrift(t *testing.T, st *Store, p DeliveryEvidence) {
	t.Helper()
	if evs := botWrite(t, st, func(w *Writer) error {
		for _, field := range []string{"epoch", "incarnation", "turn", "batch"} {
			bad := p
			switch field {
			case "epoch":
				bad.RuntimeEpoch++
			case "incarnation":
				bad.SessionIncarnation++
			case "turn":
				bad.TurnNo++
			case "batch":
				bad.MessageID = "not-in-result"
			}
			for _, id := range []string{p.EvidenceID, "new-proof"} {
				bad.EvidenceID = id
				if err := w.RecordAgentDelivery(bad); !errors.Is(err, ErrBotConflict) {
					t.Fatalf("bad %s was not rejected: %v", field, err)
				}
			}
		}
		return nil
	}); len(evs) != 0 {
		t.Fatalf("caught rejection leaked appended events: %+v", evs)
	}
}

func TestBotAgentMCPReturnAfterCancelRetainsClaim(t *testing.T) {
	f := newAgentStoreFixture(t)
	a := f.start(t, f.task(t, "p", "a", true))
	f.message(t, a, "piggyback", "piggyback")
	turn, proof := claimMCPReturnFixture(t, f, a, "before-cancel")
	cancelMCPReturnFixture(t, f, turn)
	rejectMCPReturnBindingDrift(t, f.st, proof)
	agentWriteError(t, f.st, ErrBotConflict, func(w *Writer) error {
		return w.RecordBotReceipt(proof.MessageID, "agent:"+a.ID, "delivered", "", false, proof.ObservedAt)
	})
	if evs := botWrite(t, f.st, func(w *Writer) error {
		if err := w.RecordAgentDelivery(proof); err != nil {
			return err
		}
		if got, err := w.ReturnedAgentDelivery(a.ID, proof.MessageID); err != nil || got != proof {
			t.Fatalf("return did not bind the retained claim: %+v %v", got, err)
		}
		return nil
	}); len(evs) != 2 || evs[0].Type != event.BotAgentDeliverySeen || evs[1].Type != event.BotMessageReceipt {
		t.Fatalf("expected one private proof and one public receipt: %+v", evs)
	}
	assertMCPReturnReceipt(t, f.st, proof)
	rejectMCPReturnBindingDrift(t, f.st, proof)
}

func TestBotAgentMCPReturnAfterOwnerChangeUsesOriginalBinding(t *testing.T) {
	f := newAgentStoreFixture(t)
	a := f.start(t, f.task(t, "p", "a", true))
	f.message(t, a, "piggyback", "piggyback")
	turn, proof := claimMCPReturnFixture(t, f, a, "old-owner")
	cancelMCPReturnFixture(t, f, turn)
	copy, err := f.st.CopyLease(t.Context(), a.CopyID)
	if err != nil {
		t.Fatal(err)
	}
	botWrite(t, f.st, func(w *Writer) error {
		if err := w.ReleaseResourceLease(LeaseRelease{LeaseID: "lease-a", RuntimeEpoch: a.RuntimeEpoch, Kind: "exited", EvidenceID: "old-exited"}); err != nil {
			return err
		}
		a.RuntimeEpoch, a.SessionIncarnation, a.ACPSessionID = 2, 2, "second-acp"
		if err := w.AcquireResourceLease(f.lease(a, "new-owner"), f.limits()); err != nil {
			return err
		}
		copy.RuntimeEpoch = a.RuntimeEpoch
		if err := w.PutCopyLease(copy, copy.Version); err != nil {
			return err
		}
		return w.PutAgent(a, a.Version)
	})
	if evs := botWrite(t, f.st, func(w *Writer) error {
		wrong := proof
		wrong.RuntimeEpoch, wrong.SessionIncarnation = a.RuntimeEpoch, a.SessionIncarnation
		if _, err := w.Append(event.New(event.BotAgentDeliverySeen, event.ActorSystem, "", wrong)); !errors.Is(err, ErrBotConflict) {
			t.Fatalf("current generation cannot prove a historical claim: %v", err)
		}
		if err := w.RecordAgentDelivery(proof); err != nil {
			return err
		}
		if _, err := w.ReturnedAgentDelivery(a.ID, proof.MessageID); !errors.Is(err, ErrNotFound) {
			t.Fatalf("a return from the old session became a current ACK target: %v", err)
		}
		return nil
	}); len(evs) != 2 || evs[0].Type != event.BotAgentDeliverySeen || evs[1].Type != event.BotMessageReceipt {
		t.Fatalf("old binding did not produce exactly one receipt: %+v", evs)
	}
	assertMCPReturnReceipt(t, f.st, proof)
}

func TestBotAgentMCPReturnAfterReclaimKeepsFirstReceipt(t *testing.T) {
	for _, oldFirst := range []bool{true, false} {
		name := "current-first"
		if oldFirst {
			name = "retired-first"
		}
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "hub.db")
			f := newAgentStoreFixtureAt(t, path)
			a := f.start(t, f.task(t, "p", "a", true))
			f.message(t, a, "piggyback", "piggyback")
			turn, old := claimMCPReturnFixture(t, f, a, "retired")
			cancelMCPReturnFixture(t, f, turn)
			releaseMCPReturnFixture(t, f, old)
			_, current := claimMCPReturnFixture(t, f, a, "reclaimed")
			first, second := old, current
			if !oldFirst {
				first, second = current, old
			}
			second.ObservedAt++
			rejectMCPReturnBindingDrift(t, f.st, old)
			if evs := botWrite(t, f.st, func(w *Writer) error { return w.RecordAgentDelivery(first) }); len(evs) != 2 {
				t.Fatalf("first return did not write exactly one delivery: %+v", evs)
			}
			if oldFirst {
				botWrite(t, f.st, func(w *Writer) error {
					if _, err := w.ReturnedAgentDelivery(a.ID, old.MessageID); !errors.Is(err, ErrNotFound) {
						t.Fatalf("historical proof forged an ACK target: %v", err)
					}
					ack := current
					ack.Kind, ack.EvidenceID = "inbox_ack", "ack-before-return"
					if err := w.RecordAgentDelivery(ack); !errors.Is(err, ErrBotConflict) {
						t.Fatalf("historical proof permitted a read without current return: %v", err)
					}
					return nil
				})
			}
			st := messagingStoreReopen(t, f.st, path)
			if evs := botWrite(t, st, func(w *Writer) error { return w.RecordAgentDelivery(second) }); !oldFirst && len(evs) != 0 || oldFirst && (len(evs) != 1 || evs[0].Type != event.BotAgentDeliverySeen) {
				t.Fatalf("second return wrote more than current claim-local ACK proof: %+v", evs)
			}
			assertMCPReturnReceipt(t, st, first)
			rejectMCPReturnBindingDrift(t, st, second)
			if evs := botWrite(t, st, func(w *Writer) error {
				got, err := w.ReturnedAgentDelivery(a.ID, current.MessageID)
				if err != nil || got.RequestID != current.RequestID || got.TurnNo != current.TurnNo {
					t.Fatalf("ACK lookup did not resolve the actual current return: %+v %v", got, err)
				}
				c, err := w.AgentCall(a.ID, old.RequestID)
				if err != nil || c.State != "rejected" {
					t.Fatalf("old call was reopened: %+v %v", c, err)
				}
				for _, p := range []DeliveryEvidence{first, second} {
					p.EvidenceID += "-again"
					if err := w.RecordAgentDelivery(p); err != nil {
						return err
					}
				}
				return nil
			}); len(evs) != 0 {
				t.Fatalf("repeat observations created facts: %+v", evs)
			}
		})
	}
}

func TestBotAgentMCPReturnAfterReleaseDoesNotRequeue(t *testing.T) {
	f := newAgentStoreFixture(t)
	a := f.start(t, f.task(t, "p", "a", true))
	f.message(t, a, "piggyback", "piggyback")
	turn, proof := claimMCPReturnFixture(t, f, a, "retired")
	cancelMCPReturnFixture(t, f, turn)
	releaseMCPReturnFixture(t, f, proof)
	botWrite(t, f.st, func(w *Writer) error {
		if err := w.RecordAgentDelivery(proof); err != nil {
			return err
		}
		if got, err := w.PendingAgentDeliveries(a.ID, DeliveryPiggyback, 1); err != nil || len(got) != 0 {
			t.Fatalf("already returned route was requeued: %+v %v", got, err)
		}
		if _, err := w.BeginAgentPrompt(messagingPrompt(a, "bypass", proof.MessageID)); !errors.Is(err, ErrBotConflict) {
			t.Fatalf("direct claim bypassed the return guard: %v", err)
		}
		if _, err := w.ReturnedAgentDelivery(a.ID, proof.MessageID); !errors.Is(err, ErrNotFound) {
			t.Fatalf("release was undone by receipt: %v", err)
		}
		return nil
	})
	assertMCPReturnReceipt(t, f.st, proof)
}
