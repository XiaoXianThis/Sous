package autowork

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

func TestAgentStartupBeforeHandshakeWithoutAnchorRetainsLease(t *testing.T) {
	f := newBotWorkFixture(t)
	r, err := f.delegate(f.args, f.turn)
	if err != nil {
		t.Fatal(err)
	}
	const leaseID = "unanchored-start"
	f.write(func(w *store.Writer) error {
		if err := w.EnableBotAgents(); err != nil {
			return err
		}
		if err := w.MarkBotAgentWork(r.TaskID); err != nil {
			return err
		}
		p, err := quotaPoolForBinding(w, store.PoolBinding{Source: store.PoolProvider, SourceRef: "test-slot", BindingRevision: 1}, "Test slot")
		if err != nil {
			return err
		}
		return w.AcquireResourceLease(store.ResourceLease{ID: leaseID, Kind: store.WorkExecution, TaskID: r.TaskID,
			BotID: f.turn.Policy.BotID, ProjectID: f.turn.Policy.ProjectID, Pool: p.Binding, RuntimeEpoch: 1},
			store.ResourceLimits{MachineSlots: 1, BotMaxParallel: 1, PoolVersion: p.Version, Now: time.Now().UnixMilli()})
	})
	f.s.agents = &agentScheduleHooks{anchors: agentAnchorHooks{
		startupInterrupted: func(context.Context, *store.Writer) ([]startupInterruption, error) {
			return []startupInterruption{{TaskID: r.TaskID}}, nil
		},
	}}
	for range 2 {
		if err := f.s.reconcileStartupAnchors(f.ctx); err != nil {
			t.Fatal(err)
		}
	}
	if j, err := f.s.job(f.ctx, r.TaskID); err != nil || j.State != StateBlocked || j.Reason != "recovery_evidence_incomplete" {
		t.Fatalf("crashed launch without identity did not park: %+v %v", j, err)
	}
	if task, err := f.st.Task(f.ctx, r.TaskID); err != nil || task.Status != event.TaskBlocked || task.StatusReason != store.BlockedWorkText("recovery_evidence_incomplete") {
		t.Fatalf("startup did not persist a readable status reason: %+v (%v)", task, err)
	}
	todos, err := f.st.BotTodos(f.ctx, "blocked_work", f.turn.Policy.BotID, 10)
	if err != nil || len(todos) != 1 || todos[0].SourceID != r.TaskID || todos[0].ReasonCode != "recovery_evidence_incomplete" || todos[0].Revision != 1 {
		t.Fatalf("startup did not record one recovery evidence todo: %+v %v", todos, err)
	}
	if leases, err := f.st.ActiveResourceLeases(f.ctx); err != nil || len(leases) != 1 || leases[0].ID != leaseID {
		t.Fatalf("parking was treated as an exit proof: %+v %v", leases, err)
	}
}

func TestAgentStartupNeedsDurableInterruptionAnchor(t *testing.T) {
	for _, name := range []string{"interrupted prompt", "missing anchor", "wrong event"} {
		t.Run(name, func(t *testing.T) {
			f := newAgentStopFixture(t, true)
			f.wire(&fakeStopRuntime{})
			seq := f.anchor
			switch name {
			case "missing anchor":
				seq = 0
			case "wrong event":
				seq = f.resume.Version // A real sequence, but not a prompt-state event.
			}
			f.s.agents.anchors.startupInterrupted = func(context.Context, *store.Writer) ([]startupInterruption, error) {
				return []startupInterruption{{TaskID: f.ref.TaskID, AgentID: f.ref.ID, Seq: seq}}, nil
			}
			if err := f.s.reconcileStartupAnchors(f.ctx); err != nil {
				t.Fatal(err)
			}
			a, err := f.st.Agent(f.ctx, f.ref.ID)
			if err != nil {
				t.Fatal(err)
			}
			j, err := f.s.job(f.ctx, f.ref.TaskID)
			if err != nil {
				t.Fatal(err)
			}
			if name == "interrupted prompt" {
				if a.State != "interrupted" || j.State == StateBlocked {
					t.Fatalf("durable anchored owner was parked: agent %s, task %s", a.State, j.State)
				}
				admitted := errors.New("stop after testing admission")
				f.s.agents.recovery.reserve = func(_ context.Context, w *store.Writer, l store.ResourceLease, seq int64) (AgentInterruption, store.CopyLease, error) {
					persisted, err := w.ResourceLease(l.ID)
					if err != nil || persisted.State != "active" || seq != f.anchor {
						t.Fatalf("admission did not have the lease and original anchor: %+v %d %v", persisted, seq, err)
					}
					return AgentInterruption{}, store.CopyLease{}, admitted
				}
				if _, err := f.s.claimWork(f.ctx, func() {}, 1); !errors.Is(err, admitted) {
					t.Fatalf("anchored owner did not reach recovery admission: %v", err)
				}
			} else {
				if a.State != "blocked" || j.State != StateBlocked {
					t.Fatalf("unanchored owner was not parked: agent %s, task %s", a.State, j.State)
				}
				if j, err := f.s.claimWork(f.ctx, func() {}, 1); !errors.Is(err, sql.ErrNoRows) || j.agent.lease.ID != "" {
					t.Fatalf("unanchored owner could dispatch: %+v %v", j, err)
				}
			}
			if in, err := f.st.AgentResume(f.ctx, a.ID, f.anchor); err != nil || in.Version != f.resume.Version || in.State != f.resume.State {
				t.Fatalf("startup scan consumed an existing recovery attempt: %+v %v", in, err)
			}
			if copy, err := f.st.CopyLease(f.ctx, f.copy.ID); err != nil || copy != f.copy {
				t.Fatalf("startup changed the retained copy: %+v %v", copy, err)
			}
		})
	}
}

// An owner fenced between turns has no anchor because nothing was interrupted.
// It parks with the idle reason rather than missing evidence, and recovery must
// not dispatch it: that would prompt the model and restart paused work.
func TestAgentStartupIdleOwnerParksAsSessionEnded(t *testing.T) {
	for _, tc := range []struct {
		name   string
		idle   bool
		reason string
	}{
		{"idle after a finished turn", true, store.BlockedWorkSessionEndedIdle},
		{"not idle", false, "recovery_evidence_incomplete"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAgentStopFixture(t, true)
			f.wire(&fakeStopRuntime{})
			f.s.agents.anchors.startupInterrupted = func(context.Context, *store.Writer) ([]startupInterruption, error) {
				return []startupInterruption{{TaskID: f.ref.TaskID, AgentID: f.ref.ID, Idle: tc.idle}}, nil
			}
			if err := f.s.reconcileStartupAnchors(f.ctx); err != nil {
				t.Fatal(err)
			}
			if a, err := f.st.Agent(f.ctx, f.ref.ID); err != nil || a.State != "blocked" {
				t.Fatalf("unanchored owner was not parked: %+v %v", a, err)
			}
			if j, err := f.s.job(f.ctx, f.ref.TaskID); err != nil || j.State != StateBlocked || j.Reason != tc.reason {
				t.Fatalf("startup parked with the wrong reason: %+v %v", j, err)
			}
			if task, err := f.st.Task(f.ctx, f.ref.TaskID); err != nil || task.Status != event.TaskBlocked || task.StatusReason != store.BlockedWorkText(tc.reason) {
				t.Fatalf("startup did not persist a truthful status reason: %+v (%v)", task, err)
			}
			if j, err := f.s.claimWork(f.ctx, func() {}, 1); !errors.Is(err, sql.ErrNoRows) || j.agent.lease.ID != "" {
				t.Fatalf("parked owner could dispatch: %+v %v", j, err)
			}
			if in, err := f.st.AgentResume(f.ctx, f.ref.ID, f.anchor); err != nil || in.Version != f.resume.Version || in.State != f.resume.State {
				t.Fatalf("startup scan consumed an existing recovery attempt: %+v %v", in, err)
			}
		})
	}
}
