package autowork

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

func TestAgentVerificationSlotExcludesLegacyClaimAndWakesOnFailure(t *testing.T) {
	f := newBotWorkFixture(t)
	f.s.Slots = 1
	queued, err := f.delegate(f.args, f.turn)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-f.s.wake:
	default:
	}
	failed := errors.New("verification failed after drain")
	err = f.s.WithAgentVerificationSlot(f.ctx, func() error {
		if _, err := f.s.claim(f.ctx, func() {}); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("legacy work exceeded the shared machine limit: %v", err)
		}
		if leases, err := f.st.ActiveResourceLeases(f.ctx); err != nil || len(leases) != 0 || len(f.s.occupied) != 0 {
			t.Fatalf("verification took a durable lease or project reservation: %+v %v", leases, err)
		}
		return failed
	})
	if !errors.Is(err, failed) {
		t.Fatalf("lost verification error: %v", err)
	}
	select {
	case <-f.s.wake:
	default:
		t.Fatal("returning the slot did not wake the scheduler")
	}
	if j, err := f.s.claim(f.ctx, func() {}); err != nil || j.ID != queued.TaskID {
		t.Fatalf("verification leaked a machine slot: %+v %v", j, err)
	}
	assertVerificationWaitsForCapacity(t, f.s, f.ctx)
}

func TestAgentVerificationSlotRetainsOnlyUnprovenDrain(t *testing.T) {
	f := newBotWorkFixture(t)
	f.s.Slots = 2
	unproven := fmt.Errorf("host cleanup failed: %w", ErrAgentVerificationDrainUnproven)
	if err := f.s.WithAgentVerificationSlot(f.ctx, func() error { return unproven }); err != unproven {
		t.Fatalf("lost the host drain error: %v", err)
	}
	select {
	case <-f.s.wake:
		t.Fatal("unproven drain signaled an available slot")
	default:
	}
	ctx, cancel := context.WithCancel(f.ctx)
	defer cancel()
	if err := f.s.WithAgentVerificationSlot(ctx, func() error {
		assertVerificationWaitsForCapacity(t, f.s, f.ctx)
		cancel()
		return ctx.Err() // An ordinary cancellation returns the drained runner's slot.
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("lost ordinary cancellation: %v", err)
	}
	if err := f.s.WithAgentVerificationSlot(f.ctx, func() error {
		assertVerificationWaitsForCapacity(t, f.s, f.ctx)
		return nil
	}); err != nil {
		t.Fatalf("unproven drain did not retain exactly one slot: %v", err)
	}
}

func TestAgentVerificationSlotWaitsForDrainingExecutionNotInference(t *testing.T) {
	f := newAgentStopFixture(t, false)
	f.s.Slots = 1
	assertVerificationWaitsForCapacity(t, f.s, f.ctx)
	f.write(func(w *store.Writer) error {
		p, err := quotaPoolForBinding(w, store.PoolBinding{Source: store.PoolProvider, SourceRef: "verify-summary", BindingRevision: 1}, "Summary")
		if err != nil {
			return err
		}
		if err := w.AcquireResourceLease(store.ResourceLease{ID: "verify-inference", Kind: store.WorkInference, Pool: p.Binding, RuntimeEpoch: 1},
			store.ResourceLimits{PoolVersion: p.Version, Now: time.Now().UnixMilli()}); err != nil {
			return err
		}
		return w.DrainResourceLease(f.lease.ID, f.lease.RuntimeEpoch)
	})
	assertVerificationWaitsForCapacity(t, f.s, f.ctx)
	ctx, cancel := context.WithTimeout(f.ctx, 3*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- f.s.WithAgentVerificationSlot(ctx, func() error {
			live, err := f.st.ActiveResourceLeases(ctx)
			if err == nil && (len(live) != 1 || live[0].Kind != store.WorkInference) {
				return errors.New("verification started before execution drained or displaced inference")
			}
			return err
		})
	}()
	f.write(func(w *store.Writer) error {
		return w.ReleaseResourceLease(store.LeaseRelease{LeaseID: f.lease.ID, RuntimeEpoch: f.lease.RuntimeEpoch, Kind: "exited", EvidenceID: "verified-test-drain"})
	})
	if err := <-done; err != nil {
		t.Fatalf("durable drain did not admit waiting verification: %v", err)
	}
}

func TestBotSlotCapacityUsesSchedulerOccupancy(t *testing.T) {
	f := newAgentStopFixture(t, false)
	f.s.agents = &agentScheduleHooks{}
	f.s.Slots = 4
	botID, projectID := f.lease.BotID, f.lease.ProjectID
	check := func(cap int, want [4]int) {
		t.Helper()
		configured, free, limit, headroom, err := f.s.BotSlotCapacity(f.ctx, botID, projectID, cap)
		if got := [4]int{configured, free, limit, headroom}; err != nil || got != want {
			t.Fatalf("configured/free/limit/headroom = %v, want %v (%v)", got, want, err)
		}
	}
	check(10, [4]int{4, 3, 4, 3})
	check(2, [4]int{4, 3, 2, 1})
	if err := f.s.WithAgentVerificationSlot(f.ctx, func() error {
		check(10, [4]int{4, 2, 4, 2})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	f.s.agents = nil
	check(10, [4]int{4, 3, 1, 0})
}

func assertVerificationWaitsForCapacity(t *testing.T, s *Service, ctx context.Context) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 40*time.Millisecond)
	defer cancel()
	if err := s.WithAgentVerificationSlot(ctx, func() error {
		return errors.New("verification started with no free machine slot")
	}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("verification did not wait for capacity: %v", err)
	}
}
