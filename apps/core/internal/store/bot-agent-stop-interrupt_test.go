package store

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
)

func (f agentStoreFixture) stopInterruptFixture(t *testing.T) (AgentRef, PromptIntent, AgentInterruptIntent, AgentDrainEvidence) {
	t.Helper()
	a := f.start(t, f.task(t, "p", "stopping", true))
	f.message(t, a, "stop-trigger", "interrupt")
	var turn PromptIntent
	var in AgentInterruptIntent
	botWrite(t, f.st, func(w *Writer) error {
		var err error
		turn, err = w.BeginAgentPrompt(messagingPrompt(a, "pending"))
		if err != nil {
			return err
		}
		in = AgentInterruptIntent{AgentID: a.ID, RuntimeEpoch: a.RuntimeEpoch, SessionIncarnation: a.SessionIncarnation,
			TurnNo: turn.TurnNo, MessageID: "stop-trigger"}
		if _, err := w.PutInterrupt(in); err != nil {
			return err
		}
		if err := w.SetAgentInterrupt(in, "uncertain"); err != nil {
			return err
		}
		in, err = w.AgentInterrupt(a.ID, in.TurnNo)
		return err
	})
	proof := AgentDrainEvidence{ID: "host-uid-drained", Source: "vm", TaskID: a.TaskID, AgentID: a.ID, LeaseID: "lease-" + a.TaskID,
		RuntimeEpoch: a.RuntimeEpoch, SessionIncarnation: a.SessionIncarnation}
	return a, turn, in, proof
}

func stopInterruptDelegation(w *Writer, a AgentRef, state string) error {
	d, err := w.BotDelegation(a.DelegationID)
	if err != nil {
		return err
	}
	c, err := w.BotMainConversation(a.BotID)
	if err != nil {
		return err
	}
	d.State = state
	d.Revision++
	_, err = w.Append(event.New(event.BotDelegationPut, d.Issuer, c.ThreadID, d.BotDelegationPayload))
	return err
}

func TestRetireStoppedAgentInterruptRequiresHostProofAndRevocation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hub.db")
	f := newAgentStoreFixtureAt(t, path)
	a, turn, in, proof := f.stopInterruptFixture(t)
	other := f.start(t, f.task(t, "p", "different-lease", true))
	closeTurn := func(w *Writer) error {
		return w.SetAgentPromptState(a.ID, turn.TurnNo, a.RuntimeEpoch, turn.Version, "stopped")
	}
	checkRejected := func(w *Writer, epoch int64, p AgentDrainEvidence) {
		t.Helper()
		if err := w.RetireStoppedAgentInterrupt(in, epoch, p); !errors.Is(err, ErrBotConflict) {
			t.Fatalf("retirement accepted invalid proof %+v at epoch %d: %v", p, epoch, err)
		}
		if got, err := w.AgentInterrupt(a.ID, in.TurnNo); err != nil || got != in {
			t.Fatalf("rejected retirement changed fence: %+v %v", got, err)
		}
	}
	rollback := errors.New("keep the original prompt open")
	agentWriteError(t, f.st, rollback, func(w *Writer) error {
		if err := closeTurn(w); err != nil {
			return err
		}
		checkRejected(w, a.RuntimeEpoch, proof) // The delegation is still active.
		return rollback
	})
	agentWriteError(t, f.st, rollback, func(w *Writer) error {
		if err := closeTurn(w); err != nil {
			return err
		}
		if err := stopInterruptDelegation(w, a, "expired"); err != nil {
			return err
		}
		checkRejected(w, a.RuntimeEpoch, proof) // Expiry isn't a stop.
		return rollback
	})
	botWrite(t, f.st, func(w *Writer) error {
		if err := stopInterruptDelegation(w, a, "stopped"); err != nil {
			return err
		}
		if err := w.DrainResourceLease(proof.LeaseID, a.RuntimeEpoch); err != nil {
			return err
		}
		checkRejected(w, a.RuntimeEpoch, proof) // The original prompt is still open.
		return closeTurn(w)
	})
	issued := botWrite(t, f.st, func(w *Writer) error {
		checkRejected(w, a.RuntimeEpoch+1, proof)
		for _, p := range []AgentDrainEvidence{
			func() AgentDrainEvidence { p := proof; p.LeaseID = "lease-" + other.TaskID; return p }(),
			func() AgentDrainEvidence { p := proof; p.TaskID = other.TaskID; return p }(),
			func() AgentDrainEvidence { p := proof; p.AgentID = other.ID; return p }(),
			func() AgentDrainEvidence { p := proof; p.RuntimeEpoch++; return p }(),
			func() AgentDrainEvidence { p := proof; p.SessionIncarnation++; return p }(),
			func() AgentDrainEvidence { p := proof; p.Source = "acp"; return p }(),
		} {
			checkRejected(w, a.RuntimeEpoch, p)
		}
		if err := w.ReconcileAgentInterrupt(in, a.RuntimeEpoch, proof.ID); !errors.Is(err, ErrBotConflict) {
			t.Fatalf("same epoch used the stale-owner path: %v", err)
		}
		if err := w.RetireStoppedAgentInterrupt(in, a.RuntimeEpoch, proof); err != nil {
			return err
		}
		if l, err := w.ResourceLease(proof.LeaseID); err != nil || l.State != "draining" {
			t.Fatalf("retirement also released the lease: %+v %v", l, err)
		}
		return w.RetireStoppedAgentInterrupt(in, a.RuntimeEpoch, proof)
	})
	var fact agentInterruptChange
	if len(issued) != 1 || issued[0].Type != event.BotAgentInterruptPut || issued[0].Decode(&fact) != nil || fact.Intent.State != "retired" ||
		fact.StopEvidence == nil || *fact.StopEvidence != proof {
		t.Fatalf("retirement audit missing, duplicated, or recorded as an ACP drain: %+v %+v", issued, fact)
	}
	botWrite(t, f.st, func(w *Writer) error {
		return w.ReleaseResourceLease(LeaseRelease{LeaseID: proof.LeaseID, RuntimeEpoch: proof.RuntimeEpoch, Kind: "exited", EvidenceID: proof.ID})
	})
	st := messagingStoreReopen(t, f.st, path)
	if got, err := st.AgentInterrupt(t.Context(), a.ID, in.TurnNo); err != nil || got.State != "retired" || got.Version != issued[0].Seq {
		t.Fatalf("retirement did not survive reopen: %+v %v", got, err)
	}
	if got, err := st.AgentInterrupt(t.Context(), a.ID, 0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("retirement left an unresolved fence: %+v %v", got, err)
	}
	retry := botWrite(t, st, func(w *Writer) error {
		changed := proof
		changed.ID = "different-observation"
		if err := w.RetireStoppedAgentInterrupt(in, a.RuntimeEpoch, changed); !errors.Is(err, ErrBotConflict) {
			t.Fatalf("different proof replayed the retirement: %v", err)
		}
		return w.RetireStoppedAgentInterrupt(in, a.RuntimeEpoch, proof)
	})
	if len(retry) != 0 {
		t.Fatalf("idempotent replay appended facts: %+v", retry)
	}
}

func TestRetireStoppedAgentInterruptRejectsReplacementLeaseInSameEpoch(t *testing.T) {
	f := newAgentStoreFixture(t)
	a, turn, in, oldProof := f.stopInterruptFixture(t)
	newProof := oldProof
	newProof.LeaseID = "later-lease"
	botWrite(t, f.st, func(w *Writer) error {
		// Simulate a caller recycling a lease without closing the interrupt.
		if err := w.ReleaseResourceLease(LeaseRelease{LeaseID: oldProof.LeaseID, RuntimeEpoch: a.RuntimeEpoch, Kind: "paused", EvidenceID: "prior-pause"}); err != nil {
			return err
		}
		if err := w.AcquireResourceLease(f.lease(a, newProof.LeaseID), f.limits()); err != nil {
			return err
		}
		if err := stopInterruptDelegation(w, a, "stopped"); err != nil {
			return err
		}
		return w.SetAgentPromptState(a.ID, turn.TurnNo, a.RuntimeEpoch, turn.Version, "stopped")
	})
	for _, p := range []AgentDrainEvidence{oldProof, newProof} {
		agentWriteError(t, f.st, ErrBotConflict, func(w *Writer) error {
			return w.RetireStoppedAgentInterrupt(in, a.RuntimeEpoch, p)
		})
	}
}
