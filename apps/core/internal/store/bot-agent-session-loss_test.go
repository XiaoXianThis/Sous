package store

import (
	"testing"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
)

func TestBotAgentRecoverySessionLoss(t *testing.T) {
	for _, replace := range []bool{false, true} {
		name := "failed-replacement-without-lease"
		if replace {
			name = "successful-replacement-shares-projection"
		}
		t.Run(name, func(t *testing.T) { testBotAgentRecoverySessionLoss(t, replace) })
	}
}

func testBotAgentRecoverySessionLoss(t *testing.T, replace bool) {
	f := newAgentStoreFixture(t)
	a := f.start(t, f.task(t, "p", "a", true))
	const read, replied, delivered, newRead = "old-read", "old-replied", "old-delivered", "new-read"
	ids := []string{read, replied, delivered}
	for _, id := range append(ids, newRead) {
		f.message(t, a, id, "queue")
	}
	first := proveAgentReplyInputs(t, f, a, ids...)
	receipt := func(id string) event.BotReceipt {
		t.Helper()
		rows, err := f.st.BotMessageRoutes(t.Context(), id)
		if err != nil || len(rows) != 1 {
			t.Fatalf("receipt for %s: %+v %v", id, rows, err)
		}
		return rows[0].Receipt
	}
	finishRead := func(w *Writer, turn PromptIntent, id string) error {
		if err := w.SetAgentPromptState(turn.AgentID, turn.TurnNo, turn.RuntimeEpoch, turn.Version, "done"); err != nil {
			return err
		}
		return w.RecordAgentDelivery(DeliveryEvidence{AgentID: turn.AgentID, MessageID: id, TurnNo: turn.TurnNo,
			RuntimeEpoch: turn.RuntimeEpoch, SessionIncarnation: turn.SessionIncarnation, Kind: "turn_processed", EvidenceID: "processed", ObservedAt: f.now + 3})
	}
	var anchor int64
	evs := botWrite(t, f.st, func(w *Writer) error {
		if err := appendAgentReplyFixture(w, a, "report", "report", replied, f.now+2, true); err != nil {
			return err
		}
		if err := w.RecordAgentReplyReference(AgentReplyReference{AgentID: a.ID, RuntimeEpoch: a.RuntimeEpoch, SessionIncarnation: a.SessionIncarnation,
			MessageID: replied, ReplyID: "report", ObservedAt: f.now + 3}); err != nil {
			return err
		}
		if err := finishRead(w, first, read); err != nil {
			return err
		}
		turn, err := w.BeginAgentPrompt(messagingPrompt(a, "interrupted"))
		if err != nil {
			return err
		}
		return w.SetAgentPromptState(a.ID, turn.TurnNo, turn.RuntimeEpoch, turn.Version, "interrupted")
	})
	anchor = evs[len(evs)-1].Seq
	before := map[string]event.BotReceipt{read: receipt(read), replied: receipt(replied), delivered: receipt(delivered)}
	if before[read].State != "read" || before[replied].State != "replied" || before[delivered].State != "delivered" {
		t.Fatalf("bad receipt fixtures: %+v", before)
	}
	copy, err := f.st.CopyLease(t.Context(), a.CopyID)
	if err != nil {
		t.Fatal(err)
	}
	var intent ResumeIntent
	botWrite(t, f.st, func(w *Writer) error {
		if err := w.ReleaseResourceLease(LeaseRelease{LeaseID: "lease-a", RuntimeEpoch: a.RuntimeEpoch, Kind: "exited", EvidenceID: "old-exit"}); err != nil {
			return err
		}
		a.RuntimeEpoch++
		a.State = "recovering"
		lease := f.lease(a, "recovery-lease")
		lease.AgentID = a.ID
		if err := w.AcquireResourceLease(lease, f.limits()); err != nil {
			return err
		}
		copy.RuntimeEpoch = a.RuntimeEpoch
		if err := w.PutCopyLease(copy, copy.Version); err != nil {
			return err
		}
		if err := w.PutAgent(a, a.Version); err != nil {
			return err
		}
		var err error
		a, err = w.Agent(a.ID)
		if err != nil {
			return err
		}
		intent, _, err = w.BeginAgentResume(ResumeIntent{AgentID: a.ID, RuntimeEpoch: a.RuntimeEpoch, SessionIncarnation: a.SessionIncarnation,
			InterruptionSeq: anchor, Strategy: "load", IntentHash: "claimed-before-fallback"})
		return err
	})
	next := a
	next.SessionIncarnation++
	next.ACPSessionID, next.State = "replacement", "ready"
	mark := func(w *Writer) error {
		return w.MarkRecoverySessionLost(a, a.RuntimeEpoch, a.SessionIncarnation, intent)
	}
	if !replace {
		botWrite(t, f.st, func(w *Writer) error {
			return w.ReleaseResourceLease(LeaseRelease{LeaseID: "recovery-lease", RuntimeEpoch: a.RuntimeEpoch, Kind: "exited", EvidenceID: "replacement-exit"})
		})
		agentWriteError(t, f.st, ErrBotConflict, func(w *Writer) error { return w.PutAgent(next, a.Version) })
		agentWriteError(t, f.st, ErrBotConflict, func(w *Writer) error {
			return w.RecordBotReceipt(read, "agent:"+a.ID, "read", "", true, f.now+10)
		})
		old := a
		old.RuntimeEpoch--
		stale := intent
		stale.RuntimeEpoch, stale.CreatedEpoch = old.RuntimeEpoch, old.RuntimeEpoch
		agentWriteError(t, f.st, ErrBotConflict, func(w *Writer) error {
			return w.MarkRecoverySessionLost(old, old.RuntimeEpoch, a.SessionIncarnation, stale)
		})
		for _, change := range []func(*ResumeIntent){
			func(r *ResumeIntent) { r.InterruptionSeq-- },
			func(r *ResumeIntent) { r.IntentHash = "wrong-intent" },
		} {
			wrong := intent
			change(&wrong)
			agentWriteError(t, f.st, ErrBotConflict, func(w *Writer) error {
				return w.MarkRecoverySessionLost(a, a.RuntimeEpoch, a.SessionIncarnation, wrong)
			})
		}
		evs = botWrite(t, f.st, mark)
		if len(evs) != 3 || evs[0].Type != event.BotAgentSessionLost || evs[1].Type != event.BotMessageReceipt || evs[2].Type != event.BotMessageReceipt {
			t.Fatalf("expected private proof and exactly two annotations: %+v", evs)
		}
		public, err := f.st.EventsSince(t.Context(), evs[0].Seq-1, 10)
		if err != nil || len(public) != 2 || public[0].Type != event.BotMessageReceipt || public[1].Type != event.BotMessageReceipt {
			t.Fatalf("loss proof leaked or receipts disappeared: %+v %v", public, err)
		}
	} else {
		evs := botWrite(t, f.st, func(w *Writer) error {
			// Explicit observation followed by replacement in the same writer
			// must not annotate the same receipts twice.
			if err := mark(w); err != nil {
				return err
			}
			return w.PutAgent(next, a.Version)
		})
		var annotations int
		for _, ev := range evs {
			if ev.Type == event.BotMessageReceipt {
				annotations++
			}
		}
		if annotations != 2 {
			t.Fatalf("replacement emitted duplicate annotations: %+v", evs)
		}
		botWrite(t, f.st, func(w *Writer) error {
			p := messagingPrompt(next, "replacement-input", newRead)
			p.InterruptionSeq = anchor
			turn, err := w.BeginAgentPrompt(p)
			if err != nil {
				return err
			}
			if err := w.RecordAgentDelivery(DeliveryEvidence{AgentID: next.ID, MessageID: newRead, TurnNo: turn.TurnNo,
				RuntimeEpoch: next.RuntimeEpoch, SessionIncarnation: next.SessionIncarnation, Kind: "prompt_accepted", EvidenceID: "new-accepted", ObservedAt: f.now + 2}); err != nil {
				return err
			}
			return finishRead(w, turn, newRead)
		})
		if got := receipt(newRead); got.State != "read" || got.SessionLost {
			t.Fatalf("new incarnation was annotated: %+v", got)
		}
	}
	if evs := botWrite(t, f.st, mark); len(evs) != 0 {
		t.Fatalf("repeat annotation emitted events: %+v", evs)
	}
	for id, want := range before {
		want.SessionLost = id != delivered
		if got := receipt(id); got != want {
			t.Fatalf("receipt %s changed outside the loss flag: got %+v want %+v", id, got, want)
		}
	}
}
