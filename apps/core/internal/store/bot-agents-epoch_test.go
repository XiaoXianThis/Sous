package store

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
)

func TestBotAgentsFenceOldIntentsBeforeReconciliation(t *testing.T) {
	for _, name := range []string{"current-records", "v32-records"} {
		t.Run(name, func(t *testing.T) {
			testBotAgentEpochFence(t, name == "v32-records")
		})
	}
}

func testBotAgentEpochFence(t *testing.T, legacy bool) {
	t.Helper()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "hub.db")
	f := newAgentStoreFixtureAt(t, path)
	a := f.start(t, f.task(t, "p", "a", true))
	p := PromptIntent{AgentID: a.ID, RuntimeEpoch: 1, SessionIncarnation: 1, Key: "first", Kind: "launch", IntentHash: "first"}
	evs := botWrite(t, f.st, func(w *Writer) error {
		turn, err := w.BeginAgentPrompt(p)
		if err != nil {
			return err
		}
		return w.SetAgentPromptState(a.ID, turn.TurnNo, 1, turn.Version, "interrupted")
	})
	var interruption int64
	for _, ev := range evs {
		if ev.Type == event.BotAgentPromptState {
			interruption = ev.Seq
		}
	}
	if interruption == 0 {
		t.Fatal("missing first interruption event")
	}
	r := ResumeIntent{AgentID: a.ID, RuntimeEpoch: 1, SessionIncarnation: 1, InterruptionSeq: interruption, Strategy: "load", IntentHash: "resume"}
	p.Key, p.Kind, p.IntentHash, p.InterruptionSeq = "recover", "recovery", "recover", interruption
	var turn PromptIntent
	botWrite(t, f.st, func(w *Writer) error {
		var err error
		r, _, err = w.BeginAgentResume(r)
		if err != nil {
			return err
		}
		turn, err = w.BeginAgentPrompt(p)
		return err
	})
	if r.CreatedEpoch != 1 || turn.CreatedEpoch != 1 {
		t.Fatalf("creation epoch missing: prompt=%+v resume=%+v", turn, r)
	}
	if legacy {
		// Emulate an existing v32 projection whose records have no new field.
		if _, err := f.st.db.Exec(`UPDATE bot_agent_turns SET record=json_remove(record,'$.CreatedEpoch') WHERE agent_id=?`, a.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := f.st.db.Exec(`UPDATE bot_agent_recoveries SET record=json_remove(record,'$.CreatedEpoch') WHERE agent_id=?`, a.ID); err != nil {
			t.Fatal(err)
		}
	}
	copy, err := f.st.CopyLease(ctx, a.CopyID)
	if err != nil {
		t.Fatal(err)
	}
	// Fence in a separate commit while both old intents are still open.
	a.RuntimeEpoch, a.State = 2, "recovering"
	botWrite(t, f.st, func(w *Writer) error {
		if err := w.ReleaseResourceLease(LeaseRelease{LeaseID: "lease-a", RuntimeEpoch: 1, Kind: "exited", EvidenceID: "exit"}); err != nil {
			return err
		}
		if err := w.AcquireResourceLease(f.lease(a, "lease-a-next"), f.limits()); err != nil {
			return err
		}
		copy.RuntimeEpoch = 2
		if err := w.PutCopyLease(copy, copy.Version); err != nil {
			return err
		}
		rebuilt := a
		rebuilt.SessionIncarnation, rebuilt.ACPSessionID = 2, "another-acp"
		if err := w.PutAgent(rebuilt, a.Version); !errors.Is(err, ErrBotConflict) {
			t.Fatalf("session replaced with an open turn: %v", err)
		}
		return w.PutAgent(a, a.Version)
	})
	if err := f.st.Close(); err != nil {
		t.Fatal(err)
	}
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	botWrite(t, st, func(w *Writer) error {
		if err := w.EnableBotChat(); err != nil {
			return err
		}
		return w.EnableBotAgents()
	})
	if got, err := st.ActiveAgentPrompt(ctx, a.ID); err != nil || got.Version != turn.Version || got.CreatedEpoch != 1 {
		t.Fatalf("epoch bump must not close or rebind prior prompt: %+v %v", got, err)
	}
	if got, err := st.AgentResume(ctx, a.ID, interruption); err != nil || got.Version != r.Version || got.CreatedEpoch != 1 {
		t.Fatalf("epoch bump must not close or rebind prior resume: %+v %v", got, err)
	}
	for _, check := range []struct {
		name string
		fn   func(*Writer) error
	}{
		{"old prompt terminal", func(w *Writer) error { return w.SetAgentPromptState(a.ID, turn.TurnNo, 1, turn.Version, "interrupted") }},
		{"old resume done", func(w *Writer) error { return w.SetAgentResumeState(a.ID, interruption, 1, r.Version, "done") }},
		{"old resume blocked", func(w *Writer) error { return w.SetAgentResumeState(a.ID, interruption, 1, r.Version, "blocked") }},
		{"old prompt replay", func(w *Writer) error { _, err := w.BeginAgentPrompt(p); return err }},
		{"old resume replay", func(w *Writer) error { _, _, err := w.BeginAgentResume(r); return err }},
		{"old owner reconcile", func(w *Writer) error { return w.ReconcileAgentResume(a.ID, interruption, 1, r.Version, "blocked") }},
		{"future owner reconcile", func(w *Writer) error {
			return w.ReconcileAgentPrompt(a.ID, turn.TurnNo, 3, turn.Version, "interrupted")
		}},
		{"wrong version reconcile", func(w *Writer) error {
			return w.ReconcileAgentPrompt(a.ID, turn.TurnNo, 2, turn.Version-1, "interrupted")
		}},
		{"nonterminal prompt reconcile", func(w *Writer) error { return w.ReconcileAgentPrompt(a.ID, turn.TurnNo, 2, turn.Version, "running") }},
		{"nonterminal resume reconcile", func(w *Writer) error { return w.ReconcileAgentResume(a.ID, interruption, 2, r.Version, "accepted") }},
		{"new prompt before closing old", func(w *Writer) error {
			_, err := w.BeginAgentPrompt(PromptIntent{AgentID: a.ID, RuntimeEpoch: 2, SessionIncarnation: 1, Key: "next", Kind: "launch", IntentHash: "next"})
			return err
		}},
	} {
		t.Run(check.name, func(t *testing.T) { agentWriteError(t, st, ErrBotConflict, check.fn) })
	}
	settled := botWrite(t, st, func(w *Writer) error {
		// Even a stale terminal fact sent directly to the projector must be
		// rejected without leaking into a writer that commits reconciliation.
		stale := event.New(event.BotAgentResumeState, event.ActorSystem, "", agentResumeUpdate{
			AgentID: a.ID, InterruptionSeq: interruption, OwnerEpoch: 1, ExpectedVersion: r.Version, State: "done",
		})
		if _, err := w.Append(stale); !errors.Is(err, ErrBotConflict) {
			t.Fatalf("old owner bypassed the writer method: %v", err)
		}
		if err := w.ReconcileAgentPrompt(a.ID, turn.TurnNo, 2, turn.Version, "interrupted"); err != nil {
			return err
		}
		got, err := w.agentPrompt(a.ID, turn.TurnNo)
		if err != nil || got.State != "interrupted" || got.CreatedEpoch != 1 || got.RuntimeEpoch != 1 || got.Version <= turn.Version {
			t.Fatalf("wrong reconciled prompt: %+v %v", got, err)
		}
		// The new owner may close a recovery, but cannot start a prompt from
		// an intent whose automatic attempt belongs to a previous owner.
		p.RuntimeEpoch, p.InterruptionSeq, p.Key = 2, interruption, "retry-old-recovery"
		if _, err := w.BeginAgentPrompt(p); !errors.Is(err, ErrBotConflict) {
			t.Fatalf("old recovery authorized a new prompt: %v", err)
		}
		return w.ReconcileAgentResume(a.ID, interruption, 2, r.Version, "blocked")
	})
	updates := 0
	for _, ev := range settled {
		if ev.Type == event.BotAgentResumeState {
			updates++
			var p agentResumeUpdate
			if err := ev.Decode(&p); err != nil || p.OwnerEpoch != 2 || p.State != "blocked" {
				t.Fatalf("wrong durable recovery state update: %+v %v", p, err)
			}
		}
	}
	if updates != 1 {
		t.Fatalf("expected only the current owner's state update, got %d", updates)
	}
	if got, err := st.AgentResume(ctx, a.ID, interruption); err != nil || got.State != "blocked" || got.RuntimeEpoch != 1 || got.CreatedEpoch != 1 || got.Version <= r.Version {
		t.Fatalf("wrong reconciled recovery: %+v %v", got, err)
	}
	agentWriteError(t, st, ErrBotConflict, func(w *Writer) error {
		r.RuntimeEpoch, r.CreatedEpoch = 2, 0
		_, _, err := w.BeginAgentResume(r)
		return err
	})
	botWrite(t, st, func(w *Writer) error {
		next, err := w.BeginAgentPrompt(PromptIntent{AgentID: a.ID, RuntimeEpoch: 2, SessionIncarnation: 1, Key: "next", Kind: "launch", IntentHash: "next"})
		if err != nil {
			return err
		}
		if next.CreatedEpoch != 2 || next.TurnNo != turn.TurnNo+1 {
			t.Fatalf("wrong new turn: %+v", next)
		}
		return w.SetAgentPromptState(a.ID, next.TurnNo, 2, next.Version, "running")
	})
}
