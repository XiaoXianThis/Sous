package autowork

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

func sameAgentSession(a, b store.AgentRef) bool {
	return a.ID == b.ID && a.TaskID == b.TaskID && a.BotID == b.BotID && a.ProjectID == b.ProjectID &&
		a.ConversationID == b.ConversationID && a.DelegationID == b.DelegationID && a.CopyID == b.CopyID &&
		a.HelperID == b.HelperID && a.AdapterVersion == b.AdapterVersion && a.Pool == b.Pool &&
		a.RuntimeEpoch == b.RuntimeEpoch && a.SessionIncarnation == b.SessionIncarnation && a.ACPSessionID == b.ACPSessionID
}

func requireClosedQuotaTurn(w *store.Writer, id string) error {
	if _, err := w.ActiveAgentPrompt(id); !errors.Is(err, store.ErrNotFound) {
		if err != nil {
			return err
		}
		return store.ErrBotConflict
	}
	if _, err := w.AgentInterrupt(id, 0); !errors.Is(err, store.ErrNotFound) {
		if err != nil {
			return err
		}
		return store.ErrBotConflict
	}
	return nil
}

func (s *Service) sealAgentContinuation(ctx context.Context, w *store.Writer, claim *agentClaim) error {
	if err := checkAgentContinuation(w, claim.lease); err != nil {
		return err
	}
	ref, err := w.Agent(claim.lease.AgentID)
	if err != nil {
		return err
	}
	claim.resumingQuota = ref.State == "waiting_quota"
	if claim.resumingQuota {
		if err := requireClosedQuotaTurn(w, ref.ID); err != nil {
			return err
		}
		if err := bindQuotaContinuation(ctx, w, claim, ref); err != nil {
			return err
		}
		ref.State = "ready"
		if err := w.PutAgent(ref, ref.Version); err != nil {
			return err
		}
		ref, err = w.Agent(ref.ID)
		if err != nil {
			return err
		}
	}
	claim.continuation = &ref
	if err := s.agents.seal(ctx, w, *claim); err != nil {
		return err
	}
	live, err := w.Agent(ref.ID)
	if err != nil {
		return err
	}
	if !sameAgentSession(ref, live) || live.State == "waiting_quota" {
		return store.ErrBotConflict
	}
	if claim.resumingQuota {
		if err := checkQuotaContinuation(w, *claim, live); err != nil {
			return err
		}
	}
	claim.continuation = &live
	return checkAgentContinuation(w, claim.lease)
}

func checkedQuotaLease(w *store.Writer, claim AgentClaim) (store.ResourceLease, error) {
	l, err := w.ResourceLease(claim.Lease.ID)
	if err != nil {
		return l, err
	}
	pinned := claim.Lease
	if l.Kind != store.WorkExecution || pinned.Kind != l.Kind || l.State == "released" ||
		l.AcquiredSeq != pinned.AcquiredSeq || l.RuntimeEpoch != pinned.RuntimeEpoch || l.TaskID != pinned.TaskID ||
		l.AgentID != pinned.AgentID || l.BotID != pinned.BotID || l.ProjectID != pinned.ProjectID || l.Pool != pinned.Pool {
		return l, store.ErrBotConflict
	}
	return l, nil
}

func checkedQuotaSession(ctx context.Context, w *store.Writer, ref store.AgentRef, claim AgentClaim) (store.AgentRef, error) {
	l, err := checkedQuotaLease(w, claim)
	if err != nil {
		return store.AgentRef{}, err
	}
	a, err := w.Agent(ref.ID)
	if err != nil {
		return a, err
	}
	if !sameAgentSession(a, ref) || a.Pool != l.Pool {
		return a, store.ErrBotConflict
	}
	return a, CheckAgentEffect(ctx, w, AgentPromptSend, a, l.ID)
}

func agentThrottle(claim AgentClaim, observationID string, now time.Time, upstream *provider.UpstreamError) (store.ThrottleObservation, error) {
	obs, ok := upstreamThrottle(agentClaim{lease: claim.Lease, throttleEpoch: claim.ThrottleEpoch}, observationID, now, upstream)
	if !ok || observationID == "" || upstream.ReceivedAt.IsZero() || upstream.ReceivedAt.After(now) {
		return obs, store.ErrBotConflict
	}
	return obs, nil
}

// ObserveAgentThrottle records a trusted upstream 429 without releasing the
// execution lease. A runtime can cool the pool immediately while it checks
// whether the current prompt and all write-capable work can be safely paused.
func (s *Service) ObserveAgentThrottle(ctx context.Context, claim AgentClaim, observationID string, upstream *provider.UpstreamError) error {
	now := time.Now()
	obs, err := agentThrottle(claim, observationID, now, upstream)
	if err != nil {
		return err
	}
	_, err = s.log.Write(ctx, func(w *store.Writer) error {
		if _, err := checkedQuotaLease(w, claim); err != nil {
			return err
		}
		_, err := observeQuota(w, now, obs)
		return err
	})
	return err
}

// PauseAgentForQuota commits waiting_quota and releases the execution lease
// together. The installed host's receipt reader must resolve evidenceID to
// a same-session quiescence fact. An ACK or OS/VM proof of exit is not this
// receipt. Settle the prompt and its deliveries first; this API does not
// infer whether anything was sent or read. Use the same observation ID and
// upstream metadata if ObserveAgentThrottle already recorded the 429.
func (s *Service) PauseAgentForQuota(ctx context.Context, ref store.AgentRef, claim AgentClaim, observationID string, upstream *provider.UpstreamError, evidenceID string) error {
	s.mu.Lock()
	hooks := s.agents
	s.mu.Unlock()
	if evidenceID == "" || hooks == nil || hooks.quotaReceipt == nil {
		return store.ErrBotConflict
	}
	now := time.Now()
	obs, err := agentThrottle(claim, observationID, now, upstream)
	if err != nil {
		return err
	}
	_, err = s.log.Write(ctx, func(w *store.Writer) error {
		a, err := checkedQuotaSession(ctx, w, ref, claim)
		if err != nil {
			return err
		}
		switch a.State {
		case "ready", "running", "idle", "waiting_answer":
		default:
			return store.ErrBotConflict
		}
		if err := requireClosedQuotaTurn(w, a.ID); err != nil {
			return err
		}
		receipt, err := hooks.quotaReceipt(ctx, w, evidenceID)
		if errors.Is(err, store.ErrNotFound) {
			return store.ErrBotConflict
		}
		if err != nil {
			return err
		}
		proof, err := checkQuotaQuiesce(ctx, w, a, claim.Lease, receipt, evidenceID)
		if err != nil {
			return err
		}
		if _, err := observeQuota(w, now, obs); err != nil {
			return err
		}
		a.State = "waiting_quota"
		if err := w.PutAgent(a, a.Version); err != nil {
			return err
		}
		return w.ReleaseResourceLease(store.LeaseRelease{LeaseID: claim.Lease.ID, RuntimeEpoch: a.RuntimeEpoch, Kind: "paused", EvidenceID: proof})
	})
	return err
}

// RecordAgentQuotaSuccess counts a host-verified successful model turn once,
// after the owning prompt is durably done and before releasing its lease. The
// caller must have actual model success evidence, not just an ACP response.
func (s *Service) RecordAgentQuotaSuccess(ctx context.Context, ref store.AgentRef, claim AgentClaim, promptKey string) error {
	_, err := s.log.Write(ctx, func(w *store.Writer) error {
		a, err := checkedQuotaSession(ctx, w, ref, claim)
		if err != nil {
			return err
		}
		p, err := w.AgentPromptByKey(a.ID, promptKey)
		if err != nil {
			return err
		}
		if p.State != "done" || p.RuntimeEpoch != a.RuntimeEpoch || p.SessionIncarnation != a.SessionIncarnation ||
			p.Version <= claim.Lease.AcquiredSeq {
			return store.ErrBotConflict
		}
		var observedAt int64
		if err := w.Tx().QueryRowContext(ctx, `SELECT ts FROM events WHERE seq=? AND type=?`, p.Version, event.BotAgentPromptState).Scan(&observedAt); err != nil {
			return err
		}
		// Version is this turn's terminal event. Same-turn retries must carry
		// the same ID and timestamp; a new lease cannot count an old turn.
		id := sha256.Sum256(fmt.Appendf(nil, "quota-success:%s:%d", a.ID, p.TurnNo))
		_, err = observeQuota(w, time.Now(), store.ThrottleObservation{ID: fmt.Sprintf("%x", id), Kind: "success",
			LeaseID: claim.Lease.ID, PoolID: a.Pool.PoolID, RuntimeEpoch: a.RuntimeEpoch, ThrottleEpoch: claim.ThrottleEpoch, ObservedAt: observedAt})
		return err
	})
	return err
}
