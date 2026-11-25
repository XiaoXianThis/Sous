package store

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
)

func TestBotAgentsPreSessionLaunchAndRecovery(t *testing.T) {
	for _, crashed := range []bool{false, true} {
		name := "first-ready"
		if crashed {
			name = "crash-before-ready"
		}
		t.Run(name, func(t *testing.T) { testBotAgentPreSession(t, crashed) })
	}
}

func testBotAgentPreSession(t *testing.T, crashed bool) {
	t.Helper()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "hub.db")
	f := newAgentStoreFixtureAt(t, path)
	a := f.task(t, "p", "a", true)
	a.State, a.ACPSessionID, a.SessionIncarnation = "starting", "", 0
	copy := CopyLease{ID: a.CopyID, TaskID: a.TaskID, AgentID: a.ID, ProjectID: a.ProjectID, PhysicalKey: "repo-p", DirectoryEpoch: "epoch",
		Mode: CopyIsolatedRW, State: "reserved", TargetRef: "refs/heads/main", SourceBaseOID: "base", BaseManifestDigest: "base-manifest",
		RuntimeEpoch: a.RuntimeEpoch, CandidateRev: 1}
	var anchor int64
	evs := botWrite(t, f.st, func(w *Writer) error {
		if err := w.AcquireResourceLease(f.lease(a, "launch-lease"), f.limits()); err != nil {
			return err
		}
		if err := w.PutCopyLease(copy, 0); err != nil {
			return err
		}
		bad := a
		bad.State = "ready"
		if err := w.PutAgent(bad, 0); !errors.Is(err, ErrBotConflict) {
			t.Fatalf("empty session recorded as ready: %v", err)
		}
		bad = a
		bad.SessionIncarnation = 1
		if err := w.PutAgent(bad, 0); !errors.Is(err, ErrBotConflict) {
			t.Fatalf("empty session recorded with an incarnation: %v", err)
		}
		if err := w.PutAgent(a, 0); err != nil {
			return err
		}
		var err error
		a, err = w.Agent(a.ID)
		if err != nil {
			return err
		}
		anchor, err = w.SealAgentLaunch(a.ID, a.RuntimeEpoch)
		return err
	})
	if anchor <= a.Version || evs[len(evs)-1].Type != event.BotAgentPromptState || evs[len(evs)-1].Seq != anchor {
		t.Fatalf("launch did not seal a recoverable interruption before effects: agent=%+v anchor=%d", a, anchor)
	}
	copy, err := f.st.CopyLease(ctx, a.CopyID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.ActiveAgentPrompt(ctx, a.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("launch anchor appeared dispatchable: %v", err)
	}
	st := f.st
	if crashed {
		st = messagingStoreReopen(t, st, path)
	}
	botWrite(t, st, func(w *Writer) error {
		if seq, err := w.SealAgentLaunch(a.ID, a.RuntimeEpoch); err != nil || seq != anchor {
			t.Fatalf("retry changed the launch anchor: %d %v", seq, err)
		}
		ready := a
		ready.ACPSessionID, ready.SessionIncarnation, ready.State = "acp", 1, "ready"
		if err := w.PutAgent(ready, a.Version); !errors.Is(err, ErrBotConflict) {
			t.Fatalf("reserved copy accepted ready: %v", err)
		}
		if crashed {
			if err := w.ReleaseResourceLease(LeaseRelease{LeaseID: "launch-lease", RuntimeEpoch: a.RuntimeEpoch, Kind: "exited", EvidenceID: "startup-exit"}); err != nil {
				return err
			}
			a.State, a.RuntimeEpoch = "recovering", a.RuntimeEpoch+1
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
			copy, err = readCopyLease(w.ctx, w.tx, copy.ID)
			if err != nil {
				return err
			}
		}
		copy.State = "active"
		return w.PutCopyLease(copy, copy.Version)
	})
	botWrite(t, st, func(w *Writer) error {
		if _, err := w.BeginAgentPrompt(messagingPrompt(a, "premature")); !errors.Is(err, ErrBotConflict) {
			t.Fatalf("pre-session became eligible for prompts: %v", err)
		}
		ref := a
		ref.ACPSessionID, ref.SessionIncarnation, ref.State = "new-acp", 1, "ready"
		var resume ResumeIntent
		if crashed {
			if err := w.PutAgent(ref, a.Version); !errors.Is(err, ErrBotConflict) {
				t.Fatalf("fenced startup rebound without spending recovery: %v", err)
			}
			plan := ResumeIntent{AgentID: a.ID, InterruptionSeq: anchor, RuntimeEpoch: a.RuntimeEpoch, Strategy: "load", IntentHash: "startup-recovery"}
			if _, _, err := w.BeginAgentResume(plan); !errors.Is(err, ErrBotConflict) {
				t.Fatalf("pre-session recovery attempted to load ACP history: %v", err)
			}
			plan.Strategy = "brief"
			var fresh bool
			var err error
			resume, fresh, err = w.BeginAgentResume(plan)
			if err != nil || !fresh || resume.SessionIncarnation != 0 {
				t.Fatalf("could not claim first fresh recovery: %+v %v %v", resume, fresh, err)
			}
			if got, fresh, err := w.BeginAgentResume(plan); err != nil || fresh || got.Version != resume.Version {
				t.Fatalf("duplicate allocated another attempt: %+v %v %v", got, fresh, err)
			}
		}
		if err := w.PutAgent(ref, a.Version); err != nil {
			return err
		}
		ref, err := w.Agent(a.ID)
		if err != nil {
			return err
		}
		bad := ref
		bad.ACPSessionID, bad.SessionIncarnation, bad.State = "", 0, "blocked"
		if err := w.PutAgent(bad, ref.Version); !errors.Is(err, ErrBotConflict) {
			t.Fatalf("existing session cleared after ready: %v", err)
		}
		p := messagingPrompt(ref, "first-real-prompt")
		if crashed {
			if _, err := w.BeginAgentPrompt(p); !errors.Is(err, ErrBotConflict) {
				t.Fatalf("ordinary prompt bypassed the reserved recovery: %v", err)
			}
			p.InterruptionSeq = anchor
		}
		turn, err := w.BeginAgentPrompt(p)
		if err != nil || turn.TurnNo != 2 || turn.SessionIncarnation != 1 {
			t.Fatalf("first real prompt had wrong binding: %+v %v", turn, err)
		}
		if crashed {
			return w.SetAgentResumeState(a.ID, anchor, a.RuntimeEpoch, resume.Version, "done")
		}
		return nil
	})
	if crashed {
		st = messagingStoreReopen(t, st, path)
		if r, err := st.AgentResume(ctx, a.ID, anchor); err != nil || r.State != "done" || r.CreatedEpoch != a.RuntimeEpoch || r.SessionIncarnation != 0 {
			t.Fatalf("recovery did not consume exactly the pre-session attempt: %+v %v", r, err)
		}
		botWrite(t, st, func(w *Writer) error {
			plan := ResumeIntent{AgentID: a.ID, InterruptionSeq: anchor, RuntimeEpoch: a.RuntimeEpoch, Strategy: "brief", IntentHash: "startup-recovery"}
			if got, fresh, err := w.BeginAgentResume(plan); err != nil || fresh || got.State != "done" {
				t.Fatalf("restart reset the spent pre-session attempt: %+v %v %v", got, fresh, err)
			}
			return nil
		})
	}
}

func TestBotAgentsSameEpochRebuildNeedsBoundUnconsumedRecovery(t *testing.T) {
	for _, scenario := range []string{"allowed", "old-ready", "unbound-lease", "draining-lease", "accepted-intent", "used-intent", "stale-incarnation"} {
		t.Run(scenario, func(t *testing.T) { testBotAgentSameEpochRebuild(t, scenario) })
	}
}

func testBotAgentSameEpochRebuild(t *testing.T, scenario string) {
	t.Helper()
	f := newAgentStoreFixture(t)
	a := f.start(t, f.task(t, "p", "a", true))
	copy, err := f.st.CopyLease(t.Context(), a.CopyID)
	if err != nil {
		t.Fatal(err)
	}
	var anchor int64
	for _, ev := range botWrite(t, f.st, func(w *Writer) error {
		turn, err := w.BeginAgentPrompt(messagingPrompt(a, "first"))
		if err != nil {
			return err
		}
		return w.SetAgentPromptState(a.ID, turn.TurnNo, a.RuntimeEpoch, turn.Version, "interrupted")
	}) {
		if ev.Type == event.BotAgentPromptState {
			anchor = ev.Seq
		}
	}
	botWrite(t, f.st, func(w *Writer) error {
		if err := w.ReleaseResourceLease(LeaseRelease{LeaseID: "lease-a", RuntimeEpoch: a.RuntimeEpoch, Kind: "exited", EvidenceID: "old-exit"}); err != nil {
			return err
		}
		a.RuntimeEpoch, a.State = 2, "recovering"
		lease := f.lease(a, "recovery-lease")
		if scenario != "unbound-lease" {
			lease.AgentID = a.ID
		}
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
		r, _, err := w.BeginAgentResume(ResumeIntent{AgentID: a.ID, InterruptionSeq: anchor, RuntimeEpoch: a.RuntimeEpoch,
			SessionIncarnation: a.SessionIncarnation, Strategy: "load", IntentHash: "resume"})
		if err != nil {
			return err
		}
		switch scenario {
		case "old-ready":
			// Leave the mounted copy, bound lease and unused intent unchanged.
			a.State = "ready"
			if err := w.PutAgent(a, a.Version); err != nil {
				return err
			}
			a, err = w.Agent(a.ID)
			return err
		case "draining-lease":
			return w.DrainResourceLease(lease.ID, a.RuntimeEpoch)
		case "accepted-intent":
			return w.SetAgentResumeState(a.ID, anchor, a.RuntimeEpoch, r.Version, "accepted")
		case "used-intent":
			p := messagingPrompt(a, "already-dispatched")
			p.InterruptionSeq = anchor
			turn, err := w.BeginAgentPrompt(p)
			if err != nil {
				return err
			}
			return w.SetAgentPromptState(a.ID, turn.TurnNo, a.RuntimeEpoch, turn.Version, "failed")
		case "stale-incarnation":
			// After one replacement the same reservation cannot replace it again.
			next := a
			next.SessionIncarnation, next.ACPSessionID = a.SessionIncarnation+1, "new-acp"
			if err := w.PutAgent(next, a.Version); err != nil {
				return err
			}
			a, err = w.Agent(a.ID)
			return err
		}
		return nil
	})
	next := a
	next.SessionIncarnation, next.ACPSessionID = a.SessionIncarnation+1, "another-acp"
	if scenario != "allowed" {
		agentWriteError(t, f.st, ErrBotConflict, func(w *Writer) error { return w.PutAgent(next, a.Version) })
		if saved, err := f.st.Agent(t.Context(), a.ID); err != nil || saved != a {
			t.Fatalf("rejected replacement changed the stored binding: %+v %v", saved, err)
		}
		return
	}
	botWrite(t, f.st, func(w *Writer) error {
		if err := w.PutAgent(next, a.Version); err != nil {
			return err
		}
		p := messagingPrompt(a, "stale-callback")
		if _, err := w.BeginAgentPrompt(p); !errors.Is(err, ErrBotConflict) {
			t.Fatalf("old incarnation was still eligible after replacement: %v", err)
		}
		p = messagingPrompt(next, "recovery-prompt")
		p.InterruptionSeq = anchor
		_, err := w.BeginAgentPrompt(p)
		return err
	})
}
