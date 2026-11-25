package autowork

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/localrun"
	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

func testAgentRuntime() AgentRuntime {
	unexpected := errors.New("unexpected host hook")
	return AgentRuntime{
		FenceStartup: func(context.Context) error { return nil },
		ActiveLeases: func(*store.Writer) ([]store.ResourceLease, error) { return nil, nil },
		Ready: func(context.Context, *store.Writer, []LegacyOccupant, time.Time) ([]AgentReady, error) {
			return nil, nil
		},
		LegacyConflict: func(context.Context, *store.Writer, string) (bool, error) { return false, nil },
		Seal:           func(context.Context, *store.Writer, AgentClaim) error { return unexpected },
		Run:            func(context.Context, AgentClaim) error { return unexpected },
		Anchors: AgentAnchorHooks{
			SealLaunch: func(context.Context, *store.Writer, AgentClaim) (AgentInterruption, error) {
				return AgentInterruption{}, unexpected
			},
			StartupInterrupted: func(context.Context, *store.Writer) ([]StartupInterruption, error) { return nil, nil },
		},
		Stop: AgentStopHooks{
			Sessions: func(context.Context, *store.Writer) ([]store.AgentRef, error) { return nil, nil },
			Runtime:  &fakeStopRuntime{},
			Settle:   func(context.Context, *store.Writer, AgentStopTarget, AgentDrainEvidence) error { return unexpected },
		},
		Recovery: AgentRecoveryScheduleHooks{
			Reserve: func(context.Context, *store.Writer, store.ResourceLease, int64) (AgentInterruption, store.CopyLease, error) {
				return AgentInterruption{}, store.CopyLease{}, unexpected
			},
			Authorize: func(context.Context, *store.Writer, RecoveryAdmission) (store.CopyLease, error) {
				return store.CopyLease{}, unexpected
			},
			Bind: func(RecoveryAdmission) AgentRecoveryDispatchHooks { return nil },
		},
	}
}

func TestInstallAgentRuntimeRejectsIncompleteWiringWithoutReplacingP2(t *testing.T) {
	s := New(nil, Config{})
	for _, drop := range []struct {
		name string
		fn   func(*AgentRuntime)
	}{
		{"fence", func(r *AgentRuntime) { r.FenceStartup = nil }},
		{"leases", func(r *AgentRuntime) { r.ActiveLeases = nil }},
		{"ready", func(r *AgentRuntime) { r.Ready = nil }},
		{"legacy", func(r *AgentRuntime) { r.LegacyConflict = nil }},
		{"seal", func(r *AgentRuntime) { r.Seal = nil }},
		{"run", func(r *AgentRuntime) { r.Run = nil }},
		{"launch", func(r *AgentRuntime) { r.Anchors.SealLaunch = nil }},
		{"startup", func(r *AgentRuntime) { r.Anchors.StartupInterrupted = nil }},
		{"stop-sessions", func(r *AgentRuntime) { r.Stop.Sessions = nil }},
		{"stop-runtime", func(r *AgentRuntime) { r.Stop.Runtime = (*fakeStopRuntime)(nil) }},
		{"stop-settle", func(r *AgentRuntime) { r.Stop.Settle = nil }},
		{"reserve", func(r *AgentRuntime) { r.Recovery.Reserve = nil }},
		{"authorize", func(r *AgentRuntime) { r.Recovery.Authorize = nil }},
		{"bind", func(r *AgentRuntime) { r.Recovery.Bind = nil }},
	} {
		t.Run(drop.name, func(t *testing.T) {
			r := testAgentRuntime()
			drop.fn(&r)
			if err := s.InstallAgentRuntime(r); err == nil || s.agents != nil {
				t.Fatalf("partially installed runtime: %v", err)
			}
		})
	}
	if err := s.InstallAgentRuntime(testAgentRuntime()); err != nil {
		t.Fatal(err)
	}
	if err := s.InstallAgentRuntime(testAgentRuntime()); err == nil {
		t.Fatal("runtime replaced before Run")
	}
}

func TestRunWithoutAgentRuntimeKeepsMarkedTaskParkedAndClosesInstallation(t *testing.T) {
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
	if err := f.s.InstallAgentRuntime(AgentRuntime{}); err == nil {
		t.Fatal("incomplete runtime installed")
	}
	if j, err := f.s.claimWork(f.ctx, func() {}, 1); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("P2 claimed marked work: %+v %v", j, err)
	}
	ctx, cancel := context.WithCancel(f.ctx)
	cancel()
	f.s.Run(ctx)
	if err := f.s.InstallAgentRuntime(testAgentRuntime()); err == nil {
		t.Fatal("installation allowed after Run started")
	}
	if j, err := f.s.job(f.ctx, r.TaskID); err != nil || j.State != StateQueued {
		t.Fatalf("P3 work did not stay parked: %+v %v", j, err)
	}
}

func TestVerificationFenceFailureBlocksBothSchedulerPaths(t *testing.T) {
	for _, name := range []string{"legacy without P3 runtime", "installed P3 runtime"} {
		t.Run(name, func(t *testing.T) {
			f := newBotWorkFixture(t)
			queued, err := f.delegate(f.args, f.turn)
			if err != nil {
				t.Fatal(err)
			}
			f.s.cfg.RuntimeHome = t.TempDir()
			f.s.cfg.Runner = filepath.Join(f.s.cfg.RuntimeHome, "missing-runner")
			if err := os.WriteFile(filepath.Join(f.s.cfg.RuntimeHome, localrun.AgentVerifyFencePrefix+"fixture"), []byte("unverified runtime"), 0o600); err != nil {
				t.Fatal(err)
			}
			if name == "installed P3 runtime" {
				r := testAgentRuntime()
				r.FenceStartup = func(context.Context) error {
					t.Fatal("P3 startup ran before verification was fenced")
					return nil
				}
				r.StartupReady = func() { t.Fatal("startup signaled without a verification fence") }
				if err := f.s.InstallAgentRuntime(r); err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithTimeout(f.ctx, 3*time.Second)
			defer cancel()
			f.s.Run(ctx)
			if ctx.Err() != nil {
				t.Fatal("scheduler loop started despite the unresolved verification")
			}
			if j, err := f.s.job(f.ctx, queued.TaskID); err != nil || j.State != StateQueued {
				t.Fatalf("work was not left queued after the verification fence failed: %+v %v", j, err)
			}
		})
	}
}

func TestAgentStartupReadyFollowsCommittedReconciliation(t *testing.T) {
	for _, tc := range []struct {
		name, fail string
		want       []string
	}{
		{"success", "", []string{"fence", "anchors", "signal", "dispatch"}},
		{"fence failure", "fence", []string{"fence"}},
		{"anchor failure", "anchors", []string{"fence", "anchors"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newBotWorkFixture(t)
			task := markedWork(t, f)
			ctx, cancel := context.WithTimeout(f.ctx, 5*time.Second)
			defer cancel()
			var steps []string
			step := func(name string) error {
				steps = append(steps, name)
				if name == tc.fail {
					return errors.New("startup test failure")
				}
				return nil
			}
			r := testAgentRuntime()
			r.FenceStartup = func(context.Context) error { return step("fence") }
			r.Anchors.StartupInterrupted = func(context.Context, *store.Writer) ([]StartupInterruption, error) {
				return []StartupInterruption{{TaskID: task.TaskID}}, step("anchors")
			}
			r.StartupReady = func() {
				_ = step("signal")
				j, err := f.s.job(ctx, task.TaskID)
				if err != nil || j.State != StateBlocked || j.Reason != "recovery_evidence_incomplete" {
					t.Fatalf("startup signaled before anchor reconciliation committed: %+v %v", j, err)
				}
			}
			r.Ready = func(context.Context, *store.Writer, []LegacyOccupant, time.Time) ([]AgentReady, error) {
				cancel()
				return nil, step("dispatch")
			}
			if err := f.s.InstallAgentRuntime(r); err != nil {
				t.Fatal(err)
			}
			f.s.Run(ctx)
			f.s.Run(ctx)
			if !slices.Equal(steps, tc.want) {
				t.Fatalf("startup steps = %v, want %v", steps, tc.want)
			}
		})
	}
}

func quotaFixtureClaim(f *agentStopFixture) AgentClaim {
	var claim AgentClaim
	f.write(func(w *store.Writer) error {
		var err error
		claim.Lease, err = w.ResourceLease(f.lease.ID)
		return err
	})
	return claim
}

func TestInstalledRuntimeResumesQuotaInOriginalSession(t *testing.T) {
	f := newAgentStopFixture(t, false)
	first := quotaFixtureClaim(f)
	upstream := &provider.UpstreamError{Status: 429, RetryAfter: "0", ReceivedAt: time.Now()}
	if err := f.s.ObserveAgentThrottle(f.ctx, first, "first-429", upstream); err != nil {
		t.Fatal(err)
	}
	if err := f.s.PauseAgentForQuota(f.ctx, f.ref, first, "first-429", upstream, "safe-host-pause"); !errors.Is(err, store.ErrBotConflict) {
		t.Fatalf("pause without a trusted receipt reader: %v", err)
	}

	r := testAgentRuntime()
	var resumedLeaseID string
	r.QuotaReceipt = func(_ context.Context, _ *store.Writer, id string) (AgentQuotaQuiesceReceipt, error) {
		l := first.Lease.ID
		if id == "replayed-seq" {
			l = resumedLeaseID
		}
		return AgentQuotaQuiesceReceipt{ID: id, TaskID: f.ref.TaskID, AgentID: f.ref.ID, LeaseID: l,
			RuntimeEpoch: f.ref.RuntimeEpoch, SessionIncarnation: f.ref.SessionIncarnation, Seq: 1}, nil
	}
	started := make(chan struct{}, 1)
	dispatched := make(chan error, 1)
	ctx, cancel := context.WithTimeout(f.ctx, 15*time.Second)
	defer cancel()
	r.FenceStartup = func(context.Context) error { started <- struct{}{}; return nil }
	r.Ready = func(_ context.Context, w *store.Writer, _ []LegacyOccupant, _ time.Time) ([]AgentReady, error) {
		a, err := w.Agent(f.ref.ID)
		if err != nil || a.State != "waiting_quota" {
			return nil, err
		}
		return []AgentReady{{Lease: store.ResourceLease{Kind: store.WorkExecution, TaskID: a.TaskID, AgentID: a.ID, BotID: a.BotID,
			ProjectID: a.ProjectID, Pool: a.Pool, RuntimeEpoch: a.RuntimeEpoch}, EnqueueSeq: a.Version, BotLimit: 1}}, nil
	}
	var sealMode int
	r.Seal = func(_ context.Context, w *store.Writer, claim AgentClaim) error {
		a := claim.Continuation
		if !claim.ResumingQuota || a == nil || !sameAgentSession(*a, f.ref) || a.State != "ready" || claim.Launch != nil ||
			claim.QuotaPauseSeq != 1 || claim.QuotaContinueKey == "" {
			return errors.New("resume did not seal the same binding")
		}
		promptKey := claim.QuotaContinueKey
		switch sealMode {
		case 0:
			return nil // No continue intent.
		case 1:
			promptKey = "unrelated-prompt" // No link to the committed pause receipt.
		}
		_, err := w.BeginAgentPrompt(store.PromptIntent{AgentID: a.ID, RuntimeEpoch: a.RuntimeEpoch, SessionIncarnation: a.SessionIncarnation,
			Key: promptKey, Kind: "continue", IntentHash: "quota-continue-proof"})
		return err
	}
	r.Run = func(ctx context.Context, claim AgentClaim) (err error) {
		defer func() { dispatched <- err; cancel() }()
		a := claim.Continuation
		if a == nil || !sameAgentSession(*a, f.ref) || !claim.ResumingQuota || claim.Lease.ID == first.Lease.ID || claim.ThrottleEpoch != 1 {
			return errors.New("dispatch changed the binding or reused the paused lease")
		}
		if err := f.s.PauseAgentForQuota(ctx, *a, first, "first-429", upstream, "old-proof"); !errors.Is(err, store.ErrBotConflict) {
			return errors.New("stale pause was not rejected after reacquisition")
		}
		promptKey := claim.QuotaContinueKey
		_, err = f.s.log.Write(ctx, func(w *store.Writer) error {
			p, err := w.AgentPromptByKey(a.ID, promptKey)
			if err != nil {
				return err
			}
			return w.SetAgentPromptState(a.ID, p.TurnNo, a.RuntimeEpoch, p.Version, "done")
		})
		if err != nil {
			return err
		}
		for range 2 {
			if err := f.s.RecordAgentQuotaSuccess(ctx, *a, claim, promptKey); err != nil {
				return err
			}
		}
		resumedLeaseID = claim.Lease.ID
		second := &provider.UpstreamError{Status: 429, ReceivedAt: time.Now()}
		if err := f.s.PauseAgentForQuota(ctx, *a, claim, "second-429", second, "replayed-seq"); !errors.Is(err, store.ErrBotConflict) {
			return errors.New("same sequence accepted again under a different receipt and lease ID")
		}
		return nil
	}
	if err := f.s.InstallAgentRuntime(r); err != nil {
		t.Fatal(err)
	}
	if err := f.s.PauseAgentForQuota(f.ctx, f.ref, first, "first-429", upstream, "safe-host-pause"); err != nil {
		t.Fatal(err)
	}
	if status, err := f.s.AgentQuotaStatus(f.ctx, f.ref.ID); err != nil || status.State != "waiting_quota" || status.RetryAt != 0 {
		t.Fatalf("pause status: %+v %v", status, err)
	}
	for sealMode = 0; sealMode < 2; sealMode++ {
		if _, err := f.s.claimWork(f.ctx, func() {}, 1); !errors.Is(err, store.ErrBotConflict) {
			t.Fatalf("quota continuation did not require the matching sealed prompt (mode %d): %v", sealMode, err)
		}
		if leases, err := f.st.ActiveResourceLeases(f.ctx); err != nil || len(leases) != 0 {
			t.Fatalf("failed continuation consumed a lease: %+v %v", leases, err)
		}
	}
	ended := make(chan struct{})
	go func() { defer close(ended); f.s.Run(ctx) }()
	defer func() { cancel(); <-ended }()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("runtime fence did not run")
	}
	if err := f.s.InstallAgentRuntime(r); err == nil {
		t.Fatal("installed runtime again during Run")
	}
	f.s.Run(ctx) // A second entry must not start another loop.
	select {
	case err := <-dispatched:
		if err != nil {
			t.Fatal(err)
		}
	case <-ended:
		select {
		case err := <-dispatched:
			if err != nil {
				t.Fatal(err)
			}
		default:
			t.Fatal("no committed dispatch through the installed runtime")
		}
	}
	pool, err := f.st.QuotaPool(f.ctx, f.ref.Pool.PoolID)
	if err != nil || pool.SuccessStreak != 1 {
		t.Fatalf("success was not counted exactly once: %+v %v", pool, err)
	}
	if status, err := f.s.AgentQuotaStatus(f.ctx, f.ref.ID); err != nil || status.State != "ready" {
		t.Fatalf("resumed status: %+v %v", status, err)
	}
}
