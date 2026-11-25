package autowork

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
	"github.com/XiaoXianThis/Sous/apps/core/internal/workquota"
)

type fakeQuotaWriter struct {
	pools        map[string]store.PoolState
	leases       []store.ResourceLease
	lastBot      [3]string
	limits       store.ResourceLimits
	observations map[string]store.ThrottleObservation
	acquireErr   error
}

func (f *fakeQuotaWriter) QuotaPool(id string) (store.PoolState, error) {
	if p, ok := f.pools[id]; ok {
		return p, nil
	}
	return store.PoolState{}, store.ErrNotFound
}

func (f *fakeQuotaWriter) QuotaPoolForSource(ref string) (store.PoolState, error) {
	for _, p := range f.pools {
		if p.Binding.SourceRef == ref {
			return p, nil
		}
	}
	return store.PoolState{}, store.ErrNotFound
}

func (f *fakeQuotaWriter) PutQuotaPool(p store.PoolState, version int64) error {
	old := f.pools[p.Binding.PoolID]
	if old.Version != version {
		return store.ErrBotConflict
	}
	p.Version, p.ConfigVersion = old.Version+1, old.ConfigVersion+1
	f.pools[p.Binding.PoolID] = p
	return nil
}

func (f *fakeQuotaWriter) BotScheduleCursor(_ string, priority store.WorkPriority) (string, error) {
	return f.lastBot[priority], nil
}

func (f *fakeQuotaWriter) AcquireResourceLease(l store.ResourceLease, limits store.ResourceLimits) error {
	if f.acquireErr != nil {
		return f.acquireErr
	}
	l.State = "active"
	f.leases = append(f.leases, l)
	f.limits = limits
	f.lastBot[l.Priority] = l.BotID
	return nil
}

func (f *fakeQuotaWriter) ResourceLease(id string) (store.ResourceLease, error) {
	for _, l := range f.leases {
		if l.ID == id {
			return l, nil
		}
	}
	return store.ResourceLease{}, store.ErrNotFound
}

func (f *fakeQuotaWriter) RecordThrottleObservation(o store.ThrottleObservation, next store.PoolState, expected int64) (bool, error) {
	if prev, ok := f.observations[o.ID]; ok {
		if o != prev {
			return false, store.ErrBotConflict
		}
		return false, nil
	}
	if f.pools[o.PoolID].Version != expected {
		return false, store.ErrBotConflict
	}
	if next != f.pools[o.PoolID] {
		next.Version++
		f.pools[o.PoolID] = next
	}
	f.observations[o.ID] = o
	return true, nil
}

func TestQuotaPoolIdentityAndConfigCAS(t *testing.T) {
	f := &fakeQuotaWriter{pools: map[string]store.PoolState{}}
	pin := store.PoolBinding{Source: store.PoolProvider, SourceRef: "key-slot", BindingRevision: 1}
	p, err := quotaPoolForBinding(f, pin, "Model A")
	if err != nil || p.Configured != 4 || p.Effective != 4 || p.Binding.PoolID == "" {
		t.Fatalf("provider default: %+v %v", p, err)
	}
	if again, err := quotaPoolForBinding(f, pin, "Model B"); err != nil || again.Binding != p.Binding || len(f.pools) != 1 {
		t.Fatalf("different models sharing a key slot split the pool: %+v %v", again, err)
	}
	pin.BindingRevision++
	if _, err := quotaPoolForBinding(f, pin, "rotated slot"); !errors.Is(err, store.ErrBotConflict) {
		t.Fatalf("implicitly repinned a credential change: %v", err)
	}
	account := store.PoolBinding{Source: store.PoolAccount, SourceRef: "account-slot", BindingRevision: 1}
	if p, err := quotaPoolForBinding(f, account, "Account"); err != nil || p.Configured != 2 || p.Effective != 2 {
		t.Fatalf("account default: %+v %v", p, err)
	}
	id := p.Binding.PoolID
	p.Version++ // A model observation changed the state CAS but not settings CAS.
	p.Effective, p.CooldownUntil = 2, time.Now().Add(time.Hour).UnixMilli()
	f.pools[id] = p
	if err := configureQuotaLimit(f, id, p.ConfigVersion, 5); err != nil {
		t.Fatal(err)
	}
	if got := f.pools[id]; got.Configured != 5 || got.Effective != 2 || got.CooldownUntil != p.CooldownUntil || got.ConfigVersion != p.ConfigVersion+1 {
		t.Fatalf("settings edit overrode runtime health: %+v", got)
	}
	if err := configureQuotaLimit(f, id, p.ConfigVersion, 1); !errors.Is(err, store.ErrBotConflict) {
		t.Fatalf("stale settings CAS was accepted: %v", err)
	}
}

func TestAgentQuotaClaimKeepsPinnedBindingAndCountsLegacyAndDraining(t *testing.T) {
	start := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	key := store.PoolBinding{PoolID: "key", Source: store.PoolProvider, SourceRef: "provider-slot", BindingRevision: 7}
	account := store.PoolBinding{PoolID: "account", Source: store.PoolAccount, SourceRef: "account-slot", BindingRevision: 1}
	paused := store.ResourceLease{Kind: store.WorkExecution, TaskID: "paused", BotID: "a", ProjectID: "a-project", AgentID: "same-agent", Pool: key, RuntimeEpoch: 3, Priority: store.WorkUser}
	// A persisted session pin is sufficient without the provider source ref.
	paused.Pool.SourceRef = ""
	other := store.ResourceLease{Kind: store.WorkExecution, TaskID: "unrelated", BotID: "b", ProjectID: "b-project", Pool: account, RuntimeEpoch: 1}
	stale := store.ResourceLease{Kind: store.WorkExecution, TaskID: "stale-binding", BotID: "a", ProjectID: "a-project", Pool: key, RuntimeEpoch: 1, Priority: store.WorkUser}
	stale.Pool.BindingRevision--
	ready := []agentReady{
		{lease: stale, enqueueSeq: 1, botLimit: 99},
		{lease: paused, enqueueSeq: 2, botLimit: 99},
		{lease: other, enqueueSeq: 3, botLimit: 1},
	}
	old := paused
	old.ID, old.State = "draining-lease", "draining"
	f := &fakeQuotaWriter{pools: map[string]store.PoolState{
		"key":     {Binding: key, Configured: 4, Effective: 2, CooldownUntil: start.Add(time.Minute).UnixMilli(), ThrottleEpoch: 1, Version: 22},
		"account": {Binding: account, Configured: 2, Effective: 2, Version: 3},
	}, leases: []store.ResourceLease{old}}
	legacy := []workquota.Lease{{TaskID: "legacy", BotID: "a", Machine: true}}
	try := func(now time.Time, slots int) agentClaim {
		t.Helper()
		c, err := claimAgentQuota(f, now, slots, ready, f.leases, legacy)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	if x := try(start, 2); x.lease.ID != "" || len(f.leases) != 1 {
		t.Fatalf("draining and legacy occupancy were bypassed: %+v", x)
	}
	if x := try(start, 3); x.lease.TaskID != other.TaskID || f.limits.OtherMachineUsed != 1 || f.limits.OtherBotUsed != 0 {
		t.Fatalf("quota blocked an unrelated pool or did not count P2: %+v %+v", x, f.limits)
	}
	f.leases[0].State = "released"
	if x := try(start, 3); x.lease.ID != "" || !x.wakeAt.Equal(start.Add(time.Minute)) {
		t.Fatalf("still cooling after drain: %+v", x)
	}
	if x := try(start.Add(time.Minute), 3); x.lease.TaskID != paused.TaskID || x.lease.AgentID != paused.AgentID ||
		x.lease.Pool != paused.Pool || x.lease.RuntimeEpoch != paused.RuntimeEpoch || x.throttleEpoch != 1 || f.limits.PoolVersion != 22 || f.limits.OtherBotUsed != 1 || f.limits.BotMaxParallel != 10 {
		t.Fatalf("resumption changed the pin or resource snapshot: %+v %+v", x, f.limits)
	}
}

func TestAgentQuotaFailedReservationCannotDispatch(t *testing.T) {
	pin := store.PoolBinding{PoolID: "p", BindingRevision: 1}
	f := &fakeQuotaWriter{pools: map[string]store.PoolState{"p": {Binding: pin, Configured: 4, Effective: 4, Version: 1}}, acquireErr: store.ErrBotConflict}
	ready := []agentReady{{lease: store.ResourceLease{Kind: store.WorkExecution, TaskID: "t", BotID: "b", ProjectID: "x", RuntimeEpoch: 1, Pool: pin}, enqueueSeq: 1, botLimit: 10}}
	got, err := claimAgentQuota(f, time.Now(), 1, ready, nil, nil)
	if !errors.Is(err, store.ErrBotConflict) || got.lease.ID != "" || len(f.leases) != 0 || f.lastBot[0] != "" {
		t.Fatalf("conflicting lease advanced the scheduler: %+v %v", got, err)
	}
}

func TestQuotaObservationPreservesHTTPFactsAndRejectsStaleRuntime(t *testing.T) {
	start := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	pin := store.PoolBinding{PoolID: "pool", Source: store.PoolProvider, SourceRef: "key-slot", BindingRevision: 3}
	lease := store.ResourceLease{ID: "lease", Pool: pin, Kind: store.WorkExecution, RuntimeEpoch: 4, State: "active"}
	claim := agentClaim{lease: lease}
	f := &fakeQuotaWriter{
		pools:  map[string]store.PoolState{"pool": {Binding: pin, Configured: 4, Effective: 4, Version: 3}},
		leases: []store.ResourceLease{lease}, observations: map[string]store.ThrottleObservation{},
	}
	for _, meta := range []*provider.UpstreamError{nil, {Status: 502, RetryAfter: "30"}, {Status: 401, ResetAt: start.Add(time.Hour)}} {
		if _, ok := upstreamThrottle(claim, "unrelated", start, meta); ok {
			t.Fatalf("non-429 became a quota observation: %+v", meta)
		}
	}
	want := start.Add(3 * time.Hour)
	obs, ok := upstreamThrottle(claim, "limited", start.Add(time.Second), &provider.UpstreamError{Status: 429, RetryAfter: "120", ResetAt: want, ReceivedAt: start})
	if !ok || obs.ObservedAt != start.UnixMilli() || obs.ResetAt != want.UnixMilli() || obs.RetryAfterMS != 120000 {
		t.Fatalf("wrong upstream observation: %+v", obs)
	}
	stale := obs
	stale.RuntimeEpoch--
	if accepted, err := observeQuota(f, start.Add(time.Second), stale); err == nil || accepted || len(f.observations) != 0 {
		t.Fatalf("accepted an earlier runtime's observation: %v %v", accepted, err)
	}
	if accepted, err := observeQuota(f, start.Add(time.Second), obs); err != nil || !accepted {
		t.Fatalf("failed verified observation: %v %v", accepted, err)
	}
	if next := f.pools["pool"]; next.Effective != 2 || next.CooldownUntil != want.UnixMilli() || next.ThrottleEpoch != 1 {
		t.Fatalf("wrong reduced state: %+v", next)
	}
	if accepted, err := observeQuota(f, start.Add(2*time.Second), obs); err != nil || accepted || f.pools["pool"].Effective != 2 {
		t.Fatalf("duplicate observation changed the pool: %v %v", accepted, err)
	}
}

func TestAgentLaunchRequiresAnchorInLeaseWriter(t *testing.T) {
	f := newBotWorkFixture(t)
	r, err := f.delegate(f.args, f.turn)
	if err != nil {
		t.Fatal(err)
	}
	var p store.PoolState
	f.write(func(w *store.Writer) error {
		if err := w.EnableBotAgents(); err != nil {
			return err
		}
		if err := w.MarkBotAgentWork(r.TaskID); err != nil {
			return err
		}
		var err error
		p, err = quotaPoolForBinding(w, store.PoolBinding{Source: store.PoolProvider, SourceRef: "fixture-slot", BindingRevision: 1}, "Fixture model")
		return err
	})
	bot := f.turn.Policy.BotID
	reject := errors.New("launch intent did not commit")
	next := agentReady{lease: store.ResourceLease{
		Kind: store.WorkExecution, TaskID: r.TaskID, BotID: bot, ProjectID: f.turn.Policy.ProjectID, Pool: p.Binding,
		RuntimeEpoch: 1, Priority: store.WorkUser,
	}, enqueueSeq: 1, botLimit: 10}
	f.s.agents = &agentScheduleHooks{
		activeLeases: func(*store.Writer) ([]store.ResourceLease, error) { return nil, nil },
		ready: func(context.Context, *store.Writer, []legacyOccupant, time.Time) ([]agentReady, error) {
			return []agentReady{next}, nil
		},
		anchors: agentAnchorHooks{sealLaunch: func(_ context.Context, w *store.Writer, c agentClaim) (AgentInterruption, error) {
			l, err := w.ResourceLease(c.lease.ID)
			if err != nil || l.State != "active" || l.TaskID != r.TaskID {
				t.Fatalf("anchor did not share the writer with acquisition: %+v %v", l, err)
			}
			return AgentInterruption{}, reject
		}},
	}
	if j, err := f.s.claimWork(f.ctx, func() {}, 1); !errors.Is(err, reject) || j.agent.lease.ID != "" {
		t.Fatalf("failed anchor exposed a tentative lease: %+v %v", j, err)
	}
	if leases, err := f.st.ActiveResourceLeases(f.ctx); err != nil || len(leases) != 0 {
		t.Fatalf("failed intent left committed leases: %+v %v", leases, err)
	}
	f.write(func(w *store.Writer) error {
		cursor, err := w.BotScheduleCursor("", store.WorkUser)
		if err == nil && cursor != "" {
			t.Fatalf("failed intent advanced fairness cursor: %q", cursor)
		}
		return err
	})
	reject = nil // A nil error from the adapter is insufficient without an anchor.
	if j, err := f.s.claimWork(f.ctx, func() {}, 1); !errors.Is(err, store.ErrBotConflict) || j.agent.lease.ID != "" {
		t.Fatalf("unanchored launch was exposed to the runtime: %+v %v", j, err)
	}
	if leases, err := f.st.ActiveResourceLeases(f.ctx); err != nil || len(leases) != 0 {
		t.Fatalf("unanchored launch leaked a lease: %+v %v", leases, err)
	}
}

type scheduledRecoveryFake struct {
	AgentRecoveryHooks
	inspect func(AgentInterruption) (RecoverySnapshot, error)
	block   func(*store.Writer, AgentInterruption, string) error
}

func (f scheduledRecoveryFake) InspectRecovery(_ context.Context, i AgentInterruption) (RecoverySnapshot, error) {
	return f.inspect(i)
}

func (f scheduledRecoveryFake) BlockRecovery(_ context.Context, w *store.Writer, i AgentInterruption, reason string) error {
	return f.block(w, i, reason)
}

func TestScheduledRecoveryKeepsAnchorAndBlocksOnRevokedAdmission(t *testing.T) {
	f := newBotWorkFixture(t)
	r, err := f.delegate(f.args, f.turn)
	if err != nil {
		t.Fatal(err)
	}
	bot, project := f.turn.Policy.BotID, f.turn.Policy.ProjectID
	ref := store.AgentRef{ID: "agent-fixture", TaskID: r.TaskID, BotID: bot, ProjectID: project,
		DelegationID: r.DelegationID, ConversationID: "child-fixture", HelperID: f.args.Helper, AdapterVersion: "adapter-v1",
		CopyID: "copy-fixture", RuntimeEpoch: 1, SessionIncarnation: 1, ACPSessionID: "original-acp", State: "ready"}
	copy := store.CopyLease{ID: ref.CopyID, AgentID: ref.ID, TaskID: ref.TaskID, ProjectID: project, PhysicalKey: "fixture-directory",
		DirectoryEpoch: "epoch", Mode: store.CopySerialRW, State: "ready", RuntimeEpoch: ref.RuntimeEpoch, BaseManifestDigest: "base-manifest"}
	evs, err := f.s.log.Write(f.ctx, func(w *store.Writer) error {
		if err := w.EnableBotAgents(); err != nil {
			return err
		}
		if err := w.MarkBotAgentWork(ref.TaskID); err != nil {
			return err
		}
		p, err := quotaPoolForBinding(w, store.PoolBinding{Source: store.PoolAccount, SourceRef: "fixture-account", BindingRevision: 1}, "Fixture account")
		if err != nil {
			return err
		}
		ref.Pool = p.Binding
		for _, ev := range []event.Event{
			event.New(event.ThreadCreated, event.ActorSystem, "child-thread", event.ThreadCreatedPayload{Kind: event.KindBotAgent, ProjectID: project}),
			event.New(event.BotConversationPut, event.ActorSystem, "child-thread", event.BotConversationPutPayload{
				ConversationID: ref.ConversationID, BotID: bot, Kind: "agent", ParentID: f.turn.ConversationID,
				SubjectID: ref.TaskID, Members: []string{"user", "bot:" + bot, "agent:" + ref.ID}}),
		} {
			if _, err := w.Append(ev); err != nil {
				return err
			}
		}
		old := store.ResourceLease{ID: "old-lease", Kind: store.WorkExecution, TaskID: ref.TaskID, BotID: bot, ProjectID: project, Pool: ref.Pool, RuntimeEpoch: 1}
		if err := w.AcquireResourceLease(old, store.ResourceLimits{MachineSlots: 1, BotMaxParallel: 1, PoolVersion: p.Version, Now: time.Now().UnixMilli()}); err != nil {
			return err
		}
		if err := w.PutCopyLease(copy, 0); err != nil {
			return err
		}
		if err := w.PutAgent(ref, 0); err != nil {
			return err
		}
		prompt, err := w.BeginAgentPrompt(store.PromptIntent{AgentID: ref.ID, RuntimeEpoch: 1, SessionIncarnation: 1,
			Key: "original-prompt", Kind: "start", IntentHash: "original-proof"})
		if err != nil {
			return err
		}
		if err := w.SetAgentPromptState(ref.ID, prompt.TurnNo, 1, prompt.Version, "interrupted"); err != nil {
			return err
		}
		return w.ReleaseResourceLease(store.LeaseRelease{LeaseID: old.ID, RuntimeEpoch: 1, Kind: "exited", EvidenceID: "old-exit"})
	})
	if err != nil {
		t.Fatal(err)
	}
	var anchor int64
	for _, ev := range evs {
		if ev.Type == event.BotAgentPromptState {
			anchor = ev.Seq
		}
	}
	if anchor == 0 {
		t.Fatal("missing first interruption event")
	}
	copy, err = f.st.CopyLease(f.ctx, ref.CopyID)
	if err != nil {
		t.Fatal(err)
	}
	var reservedCopy store.CopyLease
	var inspect, blocked int
	var revoked bool
	f.s.agents = &agentScheduleHooks{
		activeLeases: func(*store.Writer) ([]store.ResourceLease, error) { return nil, nil },
		ready: func(context.Context, *store.Writer, []legacyOccupant, time.Time) ([]agentReady, error) {
			return []agentReady{{lease: store.ResourceLease{Kind: store.WorkExecution, TaskID: ref.TaskID, AgentID: ref.ID, BotID: bot,
				ProjectID: project, Pool: ref.Pool, RuntimeEpoch: 2}, enqueueSeq: anchor, interruptionSeq: anchor, botLimit: 1}}, nil
		},
		recovery: recoveryScheduleHooks{
			reserve: func(_ context.Context, w *store.Writer, l store.ResourceLease, seq int64) (AgentInterruption, store.CopyLease, error) {
				if seq != anchor || l.State != "active" {
					t.Fatal("fencing did not get the first durable anchor and acquired lease")
				}
				reservedCopy = copy
				reservedCopy.RuntimeEpoch = l.RuntimeEpoch
				if err := w.PutCopyLease(reservedCopy, copy.Version); err != nil {
					return AgentInterruption{}, store.CopyLease{}, err
				}
				a, err := w.Agent(ref.ID)
				if err != nil {
					return AgentInterruption{}, store.CopyLease{}, err
				}
				a.RuntimeEpoch, a.State = l.RuntimeEpoch, "recovering"
				if err := w.PutAgent(a, a.Version); err != nil {
					return AgentInterruption{}, store.CopyLease{}, err
				}
				a, err = w.Agent(ref.ID)
				return AgentInterruption{Ref: a, Seq: seq}, reservedCopy, err
			},
			authorize: func(context.Context, *store.Writer, RecoveryAdmission) (store.CopyLease, error) {
				if revoked {
					return store.CopyLease{}, ErrRecoveryLoadUnsupported // not adapter evidence; must not fall back
				}
				return reservedCopy, nil
			},
			bind: func(a RecoveryAdmission) AgentRecoveryDispatchHooks {
				return scheduledRecoveryFake{inspect: func(i AgentInterruption) (RecoverySnapshot, error) {
					inspect++
					if i != a.Interruption || i.Seq != anchor || i.Ref.RuntimeEpoch != 2 || i.Ref.ACPSessionID != ref.ACPSessionID {
						t.Fatalf("F saw a different interruption or unfenced session: %+v", i)
					}
					revoked = true // change after inspection, before session/open
					return RecoverySnapshot{Process: RecoveryDrained, Load: RecoveryLoadVerified,
						Checkpoint: store.Checkpoint{CopyID: copy.ID, RuntimeEpoch: 1, Seq: anchor - 1, ManifestDigest: "copy-proof"}}, nil
				}, block: func(w *store.Writer, i AgentInterruption, reason string) error {
					blocked++
					if i.Seq != anchor || reason != ErrRecoveryUncertain.Error() {
						t.Fatalf("wrong atomic block request: %+v %q", i, reason)
					}
					a, err := w.Agent(ref.ID)
					if err != nil {
						return err
					}
					a.State = "blocked"
					return w.PutAgent(a, a.Version)
				}}
			},
		},
	}
	j, err := f.s.claimWork(f.ctx, func() {}, 1)
	if err != nil || j.agent.recovery == nil || j.agent.recovery.Interruption.Ref.RuntimeEpoch != 2 || inspect != 0 {
		t.Fatalf("recovery ran before its atomic admission: %+v %v", j, err)
	}
	if _, err := f.st.AgentResume(f.ctx, ref.ID, anchor); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("scheduler took F's one recovery attempt before dispatch: %v", err)
	}
	if err := f.s.runAgentClaim(f.ctx, j.agent); err != nil {
		t.Fatal(err)
	}
	intent, err := f.st.AgentResume(f.ctx, ref.ID, anchor)
	if err != nil || intent.State != string(RecoveryBlocked) || inspect != 1 || blocked != 1 {
		t.Fatalf("blocked intent = %+v %v, inspect/block = %d/%d", intent, err, inspect, blocked)
	}
	leases, err := f.st.ActiveResourceLeases(f.ctx)
	if err != nil || len(leases) != 1 || leases[0].ID != j.agent.lease.ID {
		t.Fatalf("block released an unproven lease: %+v %v", leases, err)
	}
	if err := f.s.runAgentRecovery(f.ctx, j.agent); err != nil || inspect != 1 || blocked != 1 {
		t.Fatalf("same anchor started a second recovery: %v, %d/%d", err, inspect, blocked)
	}
}

func TestLegacyWorkerLeavesMarkedAgentTaskParked(t *testing.T) {
	f := newBotWorkFixture(t)
	r, err := f.delegate(f.args, f.turn)
	if err != nil {
		t.Fatal(err)
	}
	f.write(func(w *store.Writer) error {
		if err := w.EnableBotAgents(); err != nil {
			return err
		}
		return w.MarkBotAgentWork(r.TaskID)
	})
	if j, err := f.s.claim(f.ctx, func() {}); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("legacy worker claimed P3 work: %+v %v", j, err)
	}
	if err := f.s.Cancel(f.ctx, r.TaskID); err == nil {
		t.Fatal("legacy cancellation bypassed P3 runtime fencing")
	}
	if j, err := f.s.job(f.ctx, r.TaskID); err != nil || j.State != StateQueued {
		t.Fatalf("marked task did not stay parked: %+v %v", j, err)
	}
}
