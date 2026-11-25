package autowork

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

func TestAgentSummaryQuotaYieldsToForegroundAndUsesCompactorPool(t *testing.T) {
	f := newAgentStopFixture(t, true)
	f.wire(&fakeStopRuntime{})
	f.s.Slots = 1
	never := func(context.Context) error {
		t.Fatal("model ran despite lack of background capacity")
		return nil
	}
	samePool := f.s.AgentSummaryBudget(f.ref.Pool, "Shared pool")
	if started, err := samePool.TryAgentSummary(f.ctx, f.ref, never); err != nil || started {
		t.Fatalf("runnable foreground work did not get first claim: %v %v", started, err)
	}

	pin := store.PoolBinding{Source: store.PoolProvider, SourceRef: "compactor-test-slot", BindingRevision: 1}
	var other store.PoolState
	f.write(func(w *store.Writer) error {
		p, err := quotaPoolForBinding(w, pin, "Compactor")
		if err != nil {
			return err
		}
		if err := configureQuotaLimit(w, p.Binding.PoolID, p.ConfigVersion, 1); err != nil {
			return err
		}
		other, err = w.QuotaPool(p.Binding.PoolID)
		return err
	})
	budget := f.s.AgentSummaryBudget(pin, "Compactor")
	// The foreground task is not runnable while P2 owns its project and
	// machine slot. Its pool still isn't available for background work.
	f.s.occupied[projectKeyOf(f.ref.ProjectID)] = legacyOccupant{taskID: "legacy", botID: f.ref.BotID, projectID: f.ref.ProjectID}
	readReady := f.s.agents.ready
	f.s.agents.ready = func(ctx context.Context, w *store.Writer, legacy []legacyOccupant, now time.Time) ([]agentReady, error) {
		if len(legacy) > 0 {
			return nil, nil
		}
		return readReady(ctx, w, legacy, now)
	}
	if started, err := samePool.TryAgentSummary(f.ctx, f.ref, never); err != nil || started {
		t.Fatalf("summary used a pool reserved by a waiting foreground task: %v %v", started, err)
	}

	// All machine slots are busy. A different compactor pool can still run,
	// but must count its own active inference and respect the pool cap.
	const held = "existing-inference"
	f.write(func(w *store.Writer) error {
		return w.AcquireResourceLease(store.ResourceLease{ID: held, Kind: store.WorkInference, Pool: other.Binding, RuntimeEpoch: 1},
			store.ResourceLimits{PoolVersion: other.Version, Now: time.Now().UnixMilli()})
	})
	f.s.agents.activeLeases = func(w *store.Writer) ([]store.ResourceLease, error) {
		l, err := w.ResourceLease(held)
		if err != nil || l.State == "released" {
			return nil, err
		}
		return []store.ResourceLease{l}, nil
	}
	if started, err := budget.TryAgentSummary(f.ctx, f.ref, never); err != nil || started {
		t.Fatalf("summary exceeded its pool limit: %v %v", started, err)
	}
	f.write(func(w *store.Writer) error {
		return w.ReleaseResourceLease(store.LeaseRelease{LeaseID: held, RuntimeEpoch: 1, Kind: "exited", EvidenceID: "finished-inference"})
	})

	runs := 0
	run := func(context.Context) error {
		leases, err := f.st.ActiveResourceLeases(f.ctx)
		if err != nil || len(leases) != 1 || leases[0].Kind != store.WorkInference || leases[0].Pool != other.Binding || leases[0].TaskID != "" || leases[0].AgentID != "" {
			t.Fatalf("summary did not hold just the compactor pool: %+v %v", leases, err)
		}
		runs++
		return nil
	}
	if started, err := budget.TryAgentSummary(f.ctx, f.ref, run); err != nil || !started || runs != 1 {
		t.Fatalf("idle compactor pool did not admit one summary: started=%v runs=%d err=%v", started, runs, err)
	}
	if leases, err := f.st.ActiveResourceLeases(f.ctx); err != nil || len(leases) != 0 {
		t.Fatalf("summary success leaked a lease: %+v %v", leases, err)
	}

	limit := &provider.APIError{Status: 429, RetryAfter: "120", ReceivedAt: time.Now()}
	started, err := budget.TryAgentSummary(f.ctx, f.ref, func(context.Context) error { return limit })
	if !started || !errors.Is(err, limit) {
		t.Fatalf("summary was blocked by a machine slot or lost its error: %v %v", started, err)
	}
	if leases, err := f.st.ActiveResourceLeases(f.ctx); err != nil || len(leases) != 0 {
		t.Fatalf("summary failure leaked a lease: %+v %v", leases, err)
	}
	if p, err := f.st.QuotaPool(f.ctx, other.Binding.PoolID); err != nil || p.CooldownUntil <= time.Now().UnixMilli() || p.ThrottleEpoch != other.ThrottleEpoch+1 {
		t.Fatalf("trusted 429 did not cool the compactor pool: %+v %v", p, err)
	}
	if p, err := f.st.QuotaPool(f.ctx, f.ref.Pool.PoolID); err != nil || p.CooldownUntil != 0 {
		t.Fatalf("a summary throttled the unrelated execution pool: %+v %v", p, err)
	}
	if started, err := budget.TryAgentSummary(f.ctx, f.ref, never); err != nil || started {
		t.Fatalf("summary waited on or bypassed cooldown: %v %v", started, err)
	}
}
