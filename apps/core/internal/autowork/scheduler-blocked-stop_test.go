package autowork

import (
	"context"
	"errors"
	"testing"

	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

// A blocked P3 task whose lease is already released can still be closed by the
// user: the gate admits only that shape, and the existing stop path settles it.
func TestUserStopClosesBlockedAgentWork(t *testing.T) {
	f := newAgentStopFixture(t, false)
	f.wire(&fakeStopRuntime{drain: func(_ context.Context, a AgentStopTarget) (AgentDrainEvidence, error) { return stopProof(a), nil }})
	gate := func() error {
		var err error
		f.write(func(w *store.Writer) error {
			err = f.bridge.AuthorizeBlockedAgentStop(f.ctx, w, f.ref)
			return nil
		})
		return err
	}
	if err := gate(); !errors.Is(err, botchat.ErrDenied) {
		t.Fatalf("unblocked work admitted: %v", err)
	}
	f.write(func(w *store.Writer) error {
		j, err := p3WorkInWriter(f.ctx, w, f.ref.TaskID)
		if err != nil {
			return err
		}
		if err := f.s.persistBlockedAgentWork(f.ctx, w, j, "recovery_evidence_incomplete"); err != nil {
			return err
		}
		a, err := w.Agent(f.ref.ID)
		if err != nil {
			return err
		}
		a.State = "blocked"
		return w.PutAgent(a, a.Version)
	})
	if err := gate(); !errors.Is(err, botchat.ErrDenied) {
		t.Fatalf("blocked work with a live lease admitted: %v", err)
	}
	f.write(func(w *store.Writer) error {
		return w.ReleaseResourceLease(store.LeaseRelease{LeaseID: f.lease.ID, RuntimeEpoch: 1, Kind: "paused", EvidenceID: "blocked-pause"})
	})
	if err := gate(); err != nil {
		t.Fatalf("blocked work without a lease refused: %v", err)
	}
	open := func() bool {
		todos, err := f.st.BotTodos(f.ctx, "blocked_work", "", 50)
		if err != nil {
			t.Fatal(err)
		}
		for _, td := range todos {
			if td.SourceID == f.ref.TaskID {
				return true
			}
		}
		return false
	}
	if !open() {
		t.Fatal("blocked work has no open todo")
	}

	f.revoke(t)
	target := f.stopTarget(t)
	if target.Lease.ID != "" {
		t.Fatalf("released lease came back as a stop target: %+v", target.Lease)
	}
	if err := f.s.stopAgentRuntime(f.ctx, target); err != nil {
		t.Fatalf("blocked stop did not settle: %v", err)
	}
	f.s.finishAgentStop(target, nil)
	if j, err := f.s.job(f.ctx, f.ref.TaskID); err != nil || j.State != StateCancelled {
		t.Fatalf("blocked work not cancelled: %+v %v", j, err)
	}
	if a, err := f.st.Agent(f.ctx, f.ref.ID); err != nil || a.State != "stopped" {
		t.Fatalf("agent did not stop: %+v %v", a, err)
	}
	if open() {
		t.Fatal("blocked_work todo still open after stop")
	}
	if err := gate(); !errors.Is(err, botchat.ErrDenied) {
		t.Fatalf("cancelled work admitted a second stop: %v", err)
	}
}
