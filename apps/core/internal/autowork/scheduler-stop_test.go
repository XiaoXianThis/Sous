package autowork

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

type fakeStopRuntime struct {
	calls []string
	drain func(context.Context, AgentStopTarget) (AgentDrainEvidence, error)
}

func (f *fakeStopRuntime) CancelPrompt(context.Context, AgentStopTarget) error {
	f.calls = append(f.calls, "cancel")
	return nil
}

func (f *fakeStopRuntime) StopAgent(context.Context, AgentStopTarget) error {
	f.calls = append(f.calls, "stop")
	return nil
}

func (f *fakeStopRuntime) DrainAgent(ctx context.Context, a AgentStopTarget) (AgentDrainEvidence, error) {
	f.calls = append(f.calls, "drain")
	return f.drain(ctx, a)
}

func stopProof(a AgentStopTarget) AgentDrainEvidence {
	return AgentDrainEvidence{ID: "trusted-uid-drain", TaskID: a.taskID(), AgentID: a.Agent.ID,
		LeaseID: a.Lease.ID, RuntimeEpoch: a.epoch(), SessionIncarnation: a.Agent.SessionIncarnation, Source: "os"}
}

type agentStopFixture struct {
	*botWorkFixture
	ref        store.AgentRef
	lease      store.ResourceLease
	copy       store.CopyLease
	anchor     int64
	resume     store.ResumeIntent
	settleErr  error
	dispatched chan struct{}
}

func newAgentStopFixture(t *testing.T, park bool) *agentStopFixture {
	t.Helper()
	return newAgentStopFixtureWithMode(t, park, store.CopySerialRW)
}

func newAgentStopFixtureWithMode(t *testing.T, park bool, mode store.CopyMode) *agentStopFixture {
	t.Helper()
	f := &agentStopFixture{botWorkFixture: newBotWorkFixture(t), dispatched: make(chan struct{}, 1)}
	r, err := f.delegate(f.args, f.turn)
	if err != nil {
		t.Fatal(err)
	}
	bot, project := f.turn.Policy.BotID, f.turn.Policy.ProjectID
	f.ref = store.AgentRef{ID: "stop-agent", TaskID: r.TaskID, BotID: bot, ProjectID: project, DelegationID: r.DelegationID,
		ConversationID: "stop-conversation", HelperID: f.args.Helper, AdapterVersion: "adapter-v1", CopyID: "stop-copy",
		RuntimeEpoch: 1, SessionIncarnation: 1, ACPSessionID: "stop-acp", State: "ready"}
	f.copy = store.CopyLease{ID: f.ref.CopyID, AgentID: f.ref.ID, TaskID: r.TaskID, ProjectID: project, PhysicalKey: "stop-directory",
		DirectoryEpoch: "epoch", Mode: mode, State: "ready", RuntimeEpoch: 1, BaseManifestDigest: "base-manifest"}
	evs, err := f.s.log.Write(f.ctx, func(w *store.Writer) error {
		if err := w.EnableBotAgents(); err != nil {
			return err
		}
		if err := w.MarkBotAgentWork(r.TaskID); err != nil {
			return err
		}
		p, err := quotaPoolForBinding(w, store.PoolBinding{Source: store.PoolAccount, SourceRef: "stop-account", BindingRevision: 1}, "Test account")
		if err != nil {
			return err
		}
		f.ref.Pool = p.Binding
		for _, ev := range []event.Event{
			event.New(event.ThreadCreated, event.ActorSystem, "stop-thread", event.ThreadCreatedPayload{Kind: event.KindBotAgent, ProjectID: project}),
			event.New(event.BotConversationPut, event.ActorSystem, "stop-thread", event.BotConversationPutPayload{
				ConversationID: f.ref.ConversationID, BotID: bot, Kind: "agent", ParentID: f.turn.ConversationID,
				SubjectID: r.TaskID, Members: []string{"user", "bot:" + bot, "agent:" + f.ref.ID}}),
		} {
			if _, err := w.Append(ev); err != nil {
				return err
			}
		}
		f.lease = store.ResourceLease{ID: "stop-lease", Kind: store.WorkExecution, TaskID: r.TaskID, BotID: bot, ProjectID: project, Pool: p.Binding, RuntimeEpoch: 1}
		if err := w.AcquireResourceLease(f.lease, store.ResourceLimits{MachineSlots: 2, BotMaxParallel: 1, PoolVersion: p.Version, Now: time.Now().UnixMilli()}); err != nil {
			return err
		}
		if err := w.PutCopyLease(f.copy, 0); err != nil {
			return err
		}
		if err := w.PutAgent(f.ref, 0); err != nil || !park {
			return err
		}
		prompt, err := w.BeginAgentPrompt(store.PromptIntent{AgentID: f.ref.ID, RuntimeEpoch: 1, SessionIncarnation: 1,
			Key: "previous-prompt", Kind: "start", IntentHash: "previous-prompt-proof"})
		if err != nil {
			return err
		}
		return w.SetAgentPromptState(f.ref.ID, prompt.TurnNo, 1, prompt.Version, "interrupted")
	})
	if err != nil {
		t.Fatal(err)
	}
	if park {
		for _, ev := range evs {
			if ev.Type == event.BotAgentPromptState {
				f.anchor = ev.Seq
			}
		}
		f.write(func(w *store.Writer) error {
			a, err := w.Agent(f.ref.ID)
			if err != nil {
				return err
			}
			f.resume, _, err = w.BeginAgentResume(store.ResumeIntent{AgentID: a.ID, RuntimeEpoch: 1, SessionIncarnation: 1,
				InterruptionSeq: f.anchor, Strategy: "load", IntentHash: "pending-recovery"})
			if err != nil {
				return err
			}
			a.State = "waiting_quota"
			if err := w.PutAgent(a, a.Version); err != nil {
				return err
			}
			return w.ReleaseResourceLease(store.LeaseRelease{LeaseID: f.lease.ID, RuntimeEpoch: 1, Kind: "paused", EvidenceID: "prior-pause"})
		})
	}
	f.copy, err = f.st.CopyLease(f.ctx, f.copy.ID)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// Write E's durable revocation fact without generating any inbox wakeup.
func (f *agentStopFixture) revoke(t *testing.T) {
	t.Helper()
	f.write(func(w *store.Writer) error {
		d, err := w.BotDelegation(f.ref.DelegationID)
		if err != nil {
			return err
		}
		d.State = string(botchat.DelegationStopped)
		d.Revision++
		_, err = w.Append(event.New(event.BotDelegationPut, d.Issuer, "stop-thread", d.BotDelegationPayload))
		return err
	})
}

func (f *agentStopFixture) wire(r AgentStopRuntime) {
	f.s.agents = &agentScheduleHooks{
		activeLeases: func(w *store.Writer) ([]store.ResourceLease, error) {
			l, err := w.ResourceLease(f.lease.ID)
			if err != nil || l.State == "released" {
				return nil, err
			}
			return []store.ResourceLease{l}, nil
		},
		ready: func(context.Context, *store.Writer, []legacyOccupant, time.Time) ([]agentReady, error) {
			l := f.lease
			l.ID, l.AgentID, l.RuntimeEpoch = "", f.ref.ID, 2
			return []agentReady{{lease: l, enqueueSeq: 1, botLimit: 1, interruptionSeq: f.anchor}}, nil
		},
		fenceStartup:   func(context.Context) error { return nil },
		legacyConflict: func(context.Context, *store.Writer, string) (bool, error) { return false, nil },
		seal:           func(context.Context, *store.Writer, agentClaim) error { return nil },
		anchors: agentAnchorHooks{
			sealLaunch: func(context.Context, *store.Writer, agentClaim) (AgentInterruption, error) {
				return AgentInterruption{}, errors.New("unexpected pre-launch seal")
			},
			startupInterrupted: func(context.Context, *store.Writer) ([]startupInterruption, error) { return nil, nil },
		},
		run: func(context.Context, agentClaim) error {
			f.dispatched <- struct{}{}
			return errors.New("revoked work dispatched")
		},
		recovery: recoveryScheduleHooks{
			reserve: func(context.Context, *store.Writer, store.ResourceLease, int64) (AgentInterruption, store.CopyLease, error) {
				f.dispatched <- struct{}{}
				return AgentInterruption{}, store.CopyLease{}, errors.New("revoked recovery reserved")
			},
			authorize: func(context.Context, *store.Writer, RecoveryAdmission) (store.CopyLease, error) {
				return store.CopyLease{}, botchat.ErrDenied
			},
			bind: func(RecoveryAdmission) AgentRecoveryDispatchHooks { return nil },
		},
		stop: agentStopHooks{
			sessions: func(_ context.Context, w *store.Writer) ([]store.AgentRef, error) {
				a, err := w.Agent(f.ref.ID)
				return []store.AgentRef{a}, err
			},
			runtime: r,
			settle: func(_ context.Context, w *store.Writer, a AgentStopTarget, _ AgentDrainEvidence) error {
				if f.settleErr != nil {
					return f.settleErr
				}
				if f.resume.Version != 0 {
					live, err := w.Agent(a.Agent.ID)
					if err != nil {
						return err
					}
					if live.RuntimeEpoch != f.resume.CreatedEpoch {
						return w.ReconcileAgentResume(a.Agent.ID, f.resume.InterruptionSeq, live.RuntimeEpoch, f.resume.Version, "blocked")
					}
					return w.SetAgentResumeState(a.Agent.ID, f.resume.InterruptionSeq, live.RuntimeEpoch, f.resume.Version, "blocked")
				}
				return nil
			},
		},
	}
}

func (f *agentStopFixture) stopTarget(t *testing.T) AgentStopTarget {
	t.Helper()
	targets, err := f.s.collectAgentStops(f.ctx)
	if err != nil || len(targets) != 1 {
		t.Fatalf("stop targets = %+v, %v", targets, err)
	}
	return targets[0]
}

func TestAgentStopDeniesFinalEffectsAndReleasesOnlyAfterHostDrain(t *testing.T) {
	f := newAgentStopFixture(t, false)
	var corrupt func(*AgentDrainEvidence)
	r := &fakeStopRuntime{}
	r.drain = func(_ context.Context, target AgentStopTarget) (AgentDrainEvidence, error) {
		if target.Lease.State != "draining" {
			t.Error("runtime was contacted before the lease was draining")
		}
		p := stopProof(target)
		if corrupt != nil {
			corrupt(&p)
		}
		return p, nil
	}
	f.wire(r)
	sends := 0
	apply := func() error { sends++; return nil }
	allow := func(*store.Writer) error { return nil }
	for _, effect := range []AgentEffect{AgentPromptSend, AgentMCPReturn, AgentWriteback} {
		if err := WithAgentEffect(f.ctx, f.s.log, effect, f.ref, f.lease.ID, allow, apply); err != nil {
			t.Fatalf("live %s: %v", effect, err)
		}
	}
	old := f.ref
	old.SessionIncarnation++
	if err := WithAgentEffect(f.ctx, f.s.log, AgentPromptSend, old, f.lease.ID, allow, apply); !errors.Is(err, botchat.ErrDenied) {
		t.Fatalf("stale incarnation: %v", err)
	}
	f.revoke(t)
	for _, effect := range []AgentEffect{AgentPromptSend, AgentMCPReturn, AgentWriteback} {
		if err := WithAgentEffect(f.ctx, f.s.log, effect, f.ref, f.lease.ID, allow, apply); !errors.Is(err, botchat.ErrDenied) {
			t.Fatalf("revoked %s: %v", effect, err)
		}
	}
	if sends != 3 {
		t.Fatalf("revoked or stale effect ran: %d calls", sends)
	}
	target := f.stopTarget(t)
	if targets, err := f.s.collectAgentStops(f.ctx); err != nil || len(targets) != 0 {
		t.Fatalf("duplicate in-flight stop: %+v %v", targets, err)
	}
	for _, tc := range []struct {
		name    string
		corrupt func(*AgentDrainEvidence)
	}{
		{"ACP ACK", func(p *AgentDrainEvidence) { p.Source = "acp" }},
		{"wrong owner", func(p *AgentDrainEvidence) { p.RuntimeEpoch++ }},
		{"missing incarnation", func(p *AgentDrainEvidence) { p.SessionIncarnation = 0 }},
		{"wrong incarnation", func(p *AgentDrainEvidence) { p.SessionIncarnation++ }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			corrupt, r.calls = tc.corrupt, nil
			if err := f.s.stopAgentRuntime(f.ctx, target); err == nil || !slices.Equal(r.calls, []string{"cancel", "drain", "stop", "drain"}) {
				t.Fatalf("expected escalation without proof: %v %v", r.calls, err)
			}
			if leases, err := f.st.ActiveResourceLeases(f.ctx); err != nil || len(leases) != 1 || leases[0].State != "draining" {
				t.Fatalf("invalid proof released resources: %+v %v", leases, err)
			}
		})
	}
	corrupt, r.calls = nil, nil
	f.settleErr = errors.New("closure transaction failed")
	if err := f.s.stopAgentRuntime(f.ctx, target); !errors.Is(err, f.settleErr) {
		t.Fatalf("closure failure: %v", err)
	}
	if leases, err := f.st.ActiveResourceLeases(f.ctx); err != nil || len(leases) != 1 || leases[0].State != "draining" {
		t.Fatalf("failed closure released resources: %+v %v", leases, err)
	}
	f.settleErr, r.calls = nil, nil
	if err := f.s.stopAgentRuntime(f.ctx, target); err != nil || !slices.Equal(r.calls, []string{"cancel", "drain"}) {
		t.Fatalf("verified cancellation should not escalate: %v %v", r.calls, err)
	}
	f.s.finishAgentStop(target, nil)
	if leases, err := f.st.ActiveResourceLeases(f.ctx); err != nil || len(leases) != 0 {
		t.Fatalf("verified drain did not release resources: %+v %v", leases, err)
	}
	if a, err := f.st.Agent(f.ctx, f.ref.ID); err != nil || a.State != "stopped" {
		t.Fatalf("agent did not settle: %+v %v", a, err)
	}
	if copy, err := f.st.CopyLease(f.ctx, f.copy.ID); err != nil || copy != f.copy {
		t.Fatalf("stop did not retain the copy: %+v %v", copy, err)
	}
	if _, err := f.s.claimWork(f.ctx, func() {}, 2); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("revoked work was selectable: %v", err)
	}
}

func TestAgentStopWakesOnCommittedRevocation(t *testing.T) {
	f := newAgentStopFixture(t, false)
	cancelled := make(chan struct{})
	allowProof := make(chan struct{})
	r := &fakeStopRuntime{drain: func(ctx context.Context, target AgentStopTarget) (AgentDrainEvidence, error) {
		if target.Lease.ID != f.lease.ID {
			return AgentDrainEvidence{}, errors.New("wrong active target")
		}
		close(cancelled)
		select {
		case <-allowProof:
			return stopProof(target), nil
		case <-ctx.Done():
			return AgentDrainEvidence{}, ctx.Err()
		}
	}}
	f.wire(r)
	scanned := make(chan struct{})
	var firstScan sync.Once
	sessions := f.s.agents.stop.sessions
	f.s.agents.stop.sessions = func(ctx context.Context, w *store.Writer) ([]store.AgentRef, error) {
		firstScan.Do(func() { close(scanned) })
		return sessions(ctx, w)
	}
	ctx, cancel := context.WithCancel(f.ctx)
	returned := make(chan struct{})
	go func() { defer close(returned); f.s.Run(ctx) }()
	defer func() { cancel(); close(allowProof); <-returned }()
	select {
	case <-scanned:
	case <-time.After(3 * time.Second):
		t.Fatal("scheduler did not start")
	}
	f.revoke(t)
	select {
	case <-cancelled:
	case <-time.After(3 * time.Second): // Less than the dependency poll interval.
		t.Fatal("committed revocation did not wake the scheduler")
	}
	if leases, err := f.st.ActiveResourceLeases(f.ctx); err != nil || len(leases) != 1 || leases[0].State != "draining" {
		t.Fatalf("release preceded host proof: %+v %v", leases, err)
	}
}

func TestPreparedAgentWorkWakesDispatchAfterEmptyScan(t *testing.T) {
	f := newAgentStopFixture(t, false)
	f.wire(&fakeStopRuntime{})
	f.s.Slots = 2 // The fixture has one unrelated active lease.
	f.s.agents.stop.sessions = func(context.Context, *store.Writer) ([]store.AgentRef, error) { return nil, nil }
	firstScan, prepared, nextScan := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var first, next sync.Once
	f.s.agents.ready = func(context.Context, *store.Writer, []legacyOccupant, time.Time) ([]agentReady, error) {
		select {
		case <-prepared:
			next.Do(func() { close(nextScan) })
		default:
			first.Do(func() { close(firstScan) })
		}
		return nil, nil
	}
	// Consume the assignment wake before preflight finishes, as the first
	// dispatch scan does when it finds no launch plan in the Hub cache.
	select {
	case <-f.s.wake:
	default:
	}
	ctx, cancel := context.WithCancel(f.ctx)
	returned := make(chan struct{})
	go func() { defer close(returned); f.s.Run(ctx) }()
	defer func() { cancel(); <-returned }()
	select {
	case <-firstScan:
	case <-time.After(3 * time.Second):
		t.Fatal("scheduler did not scan before preflight")
	}
	close(prepared)
	f.s.WakePreparedAgentWork()
	select {
	case <-nextScan:
	case <-time.After(3 * time.Second): // Shorter than the fallback polling interval.
		t.Fatal("publishing a launch plan did not wake dispatch")
	}
}

func TestAgentStopAtStartupClosesParkedRecoveryWithoutClaim(t *testing.T) {
	t.Run("same owner", func(t *testing.T) { testAgentStopAtStartup(t, false) })
	t.Run("new owner", func(t *testing.T) { testAgentStopAtStartup(t, true) })
}

func testAgentStopAtStartup(t *testing.T, newOwner bool) {
	t.Helper()
	f := newAgentStopFixture(t, true)
	epoch := f.ref.RuntimeEpoch
	if newOwner {
		epoch++
		f.write(func(w *store.Writer) error {
			p, err := w.QuotaPool(f.ref.Pool.PoolID)
			if err != nil {
				return err
			}
			lease := f.lease
			lease.ID, lease.AgentID, lease.RuntimeEpoch = "stop-fenced-lease", f.ref.ID, epoch
			if err := w.AcquireResourceLease(lease, store.ResourceLimits{MachineSlots: 1, BotMaxParallel: 1, PoolVersion: p.Version, Now: time.Now().UnixMilli()}); err != nil {
				return err
			}
			copy := f.copy
			copy.RuntimeEpoch = epoch
			if err := w.PutCopyLease(copy, copy.Version); err != nil {
				return err
			}
			a, err := w.Agent(f.ref.ID)
			if err != nil {
				return err
			}
			a.RuntimeEpoch = epoch
			if err := w.PutAgent(a, a.Version); err != nil {
				return err
			}
			return w.ReleaseResourceLease(store.LeaseRelease{LeaseID: lease.ID, RuntimeEpoch: epoch, Kind: "paused", EvidenceID: "fenced-pause"})
		})
		var err error
		f.copy, err = f.st.CopyLease(f.ctx, f.copy.ID)
		if err != nil {
			t.Fatal(err)
		}
	}
	f.revoke(t)
	if unsettled, err := f.s.hasUnsettledAgentSession(f.ctx); err != nil || !unsettled {
		t.Fatalf("a parked session without a lease must fence legacy startup: %v %v", unsettled, err)
	}
	drained := make(chan AgentStopTarget, 1)
	r := &fakeStopRuntime{drain: func(_ context.Context, target AgentStopTarget) (AgentDrainEvidence, error) {
		drained <- target
		return stopProof(target), nil
	}}
	f.wire(r)
	if _, err := f.s.claimWork(f.ctx, func() {}, 2); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("revocation failed to fence recovery before reconciliation: %v", err)
	}
	ctx, cancel := context.WithCancel(f.ctx)
	returned := make(chan struct{})
	go func() { defer close(returned); f.s.Run(ctx) }()
	defer func() { cancel(); <-returned }()
	deadline := time.NewTimer(3 * time.Second)
	defer deadline.Stop()
	select {
	case a := <-drained:
		if a.Lease.ID != "" || a.Agent.ID != f.ref.ID || a.Agent.State != "waiting_quota" || a.Agent.RuntimeEpoch != epoch {
			t.Fatalf("parked stop did not use its original agent: %+v", a)
		}
	case <-f.dispatched:
		t.Fatal("revoked agent recovered before stopping")
	case <-deadline.C:
		t.Fatal("startup did not scan the durable revocation")
	}
	cancel()
	<-returned // Settlement uses a bounded context after Run cancellation.
	select {
	case <-f.dispatched:
		t.Fatal("revoked agent dispatched")
	default:
	}
	if in, err := f.st.AgentResume(f.ctx, f.ref.ID, f.anchor); err != nil || in.State != "blocked" || in.InterruptionSeq != f.anchor || in.CreatedEpoch != f.resume.CreatedEpoch {
		t.Fatalf("startup did not close the existing recovery: %+v %v", in, err)
	}
	if a, err := f.st.Agent(f.ctx, f.ref.ID); err != nil || a.State != "stopped" || a.SessionIncarnation != f.ref.SessionIncarnation {
		t.Fatalf("startup resumed or did not settle the old agent: %+v %v", a, err)
	}
	if unsettled, err := f.s.hasUnsettledAgentSession(f.ctx); err != nil || unsettled {
		t.Fatalf("a settled stop should not fence legacy startup: %v %v", unsettled, err)
	}
	if copy, err := f.st.CopyLease(f.ctx, f.copy.ID); err != nil || copy != f.copy {
		t.Fatalf("startup did not retain the copy: %+v %v", copy, err)
	}
}
