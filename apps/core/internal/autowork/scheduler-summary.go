package autowork

import (
	"context"
	"errors"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/ids"
	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
	"github.com/XiaoXianThis/Sous/apps/core/internal/workquota"
)

// AgentSummaryQuota implements supervisor.AgentSummaryBudget for one verified
// compactor source. Wire it to the same model binding that performs run; when
// that binding changes, replace the adapter rather than reusing the old pin.
// The summarized agent's own execution binding is not the compactor source.
type AgentSummaryQuota struct {
	service *Service
	pin     store.PoolBinding
	label   string
}

func (s *Service) AgentSummaryBudget(compactor store.PoolBinding, label string) AgentSummaryQuota {
	return AgentSummaryQuota{service: s, pin: compactor, label: label}
}

// TryAgentSummary holds a pool-only lease for one synchronous model call. The
// callback must not leave model requests running after it returns. A full or
// cooling pool, or a foreground waiter for this pool, returns false, nil. No
// pending item, cooldown timer or cursor is created when the one-shot claim skips.
func (b AgentSummaryQuota) TryAgentSummary(ctx context.Context, _ store.AgentRef, run func(context.Context) error) (started bool, err error) {
	s := b.service
	if s == nil {
		return false, nil
	}
	claim, err := b.tryClaim(ctx, run != nil)
	if err != nil || claim.lease.ID == "" {
		return false, err
	}
	defer func() {
		settle, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		_, releaseErr := s.log.Write(settle, func(w *store.Writer) error {
			return w.ReleaseResourceLease(store.LeaseRelease{
				LeaseID: claim.lease.ID, RuntimeEpoch: claim.lease.RuntimeEpoch, Kind: "exited", EvidenceID: "summary-return:" + claim.lease.ID,
			})
		})
		err = errors.Join(err, releaseErr)
		if releaseErr == nil {
			s.poke()
		}
	}()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	err = run(ctx)
	var upstream *provider.APIError
	if errors.As(err, &upstream) && upstream != nil {
		now := time.Now()
		if obs, limited := upstreamThrottle(claim, "summary-throttle:"+claim.lease.ID, now, &provider.UpstreamError{
			Status: upstream.Status, RetryAfter: upstream.RetryAfter, ResetAt: upstream.ResetAt, ReceivedAt: upstream.ReceivedAt,
		}); limited {
			settle, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			_, observeErr := s.log.Write(settle, func(w *store.Writer) error {
				_, err := observeQuota(w, now, obs)
				return err
			})
			err = errors.Join(err, observeErr)
		}
	}
	return true, err
}

func (b AgentSummaryQuota) tryClaim(ctx context.Context, hasRun bool) (agentClaim, error) {
	s := b.service
	if !s.mu.TryLock() {
		return agentClaim{}, nil // a foreground scan may be committing right now
	}
	defer s.mu.Unlock()
	if !s.agents.complete() || !s.log.Store.BotAgentsEnabled() {
		return agentClaim{}, nil
	}
	if !hasRun {
		return agentClaim{}, errors.New("agent summary: missing model callback")
	}
	slots := s.Slots
	if slots <= 0 {
		slots = workstationDefaultSlots()
	}
	var claim agentClaim
	_, err := s.log.Write(ctx, func(w *store.Writer) error {
		p, err := s.QuotaPoolForBinding(w, b.pin, b.label)
		if err != nil {
			return err
		}
		now := time.Now()
		if !quotaPolicy(p).RetryAt(now).IsZero() {
			return nil
		}
		ready, live, legacy, err := s.agentQueueSnapshot(ctx, w, now, p.Binding.PoolID)
		if err != nil {
			return err
		}
		snapshot, _, _, err := agentQuotaSnapshot(w, slots, ready, live, legacy)
		if err != nil {
			return err
		}
		id := ids.New()
		snapshot.Pools[p.Binding.PoolID] = quotaPolicy(p)
		snapshot.Candidates = append(snapshot.Candidates, workquota.Candidate{TaskID: id, PoolID: p.Binding.PoolID, Priority: workquota.BackgroundSummary})
		d := workquota.Choose(now, snapshot)
		if d.Next == nil || d.Next.Priority != workquota.BackgroundSummary {
			return nil
		}
		// WorkInference is pool-only in A's existing DTO: it has no task or
		// agent ID and never advances a foreground cursor. Its durable priority
		// field is only used to order execution; keep that encoding unchanged.
		lease := store.ResourceLease{ID: id, Kind: store.WorkInference, Pool: p.Binding, RuntimeEpoch: 1}
		if err := w.AcquireResourceLease(lease, store.ResourceLimits{PoolVersion: p.Version, Now: now.UnixMilli()}); err != nil {
			return err
		}
		claim = agentClaim{lease: lease, throttleEpoch: p.ThrottleEpoch}
		return nil
	})
	if err != nil {
		return agentClaim{}, err
	}
	return claim, nil
}
