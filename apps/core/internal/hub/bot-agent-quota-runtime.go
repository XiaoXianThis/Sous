package hub

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/autowork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/localrun"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

const agentQuotaContinueText = "模型额度已恢复。请在原会话继续原任务；按需读取收件箱，不要重复已经完成的操作。"

var errAgentQuotaParked = errors.New("agent parked with host quiescence evidence")

func agentQuotaBinding(ref store.AgentRef, lease string) localrun.AgentQuotaBinding {
	return localrun.AgentQuotaBinding{TaskID: ref.TaskID, AgentID: ref.ID, LeaseID: lease,
		RuntimeEpoch: ref.RuntimeEpoch, SessionIncarnation: ref.SessionIncarnation}
}

func (r *desktopAgentRuntime) pauseQuota(ctx context.Context, worker *agentWorker, claim autowork.AgentClaim, out agentWireOutcome) error {
	ref := worker.actor.ref
	receipt, err := worker.proc.quota.quiesce(ctx, agentQuotaBinding(ref, claim.Lease.ID))
	if err != nil {
		return r.failQuota(ctx, worker, claim, err)
	}
	r.mu.Lock()
	worker.pause = receipt
	r.mu.Unlock()
	if err := r.queue.service.PauseAgentForQuota(ctx, ref, claim, out.throttleID, out.upstream, receipt.ID); err != nil {
		return r.failQuota(ctx, worker, claim, err)
	}
	return errAgentQuotaParked
}

// The receipt exists only while its original runner and consumer are live.
// C commits it with the old lease release; a restart cannot restore this map.
func (r *desktopAgentRuntime) quotaReceipt(_ context.Context, _ *store.Writer, id string) (autowork.AgentQuotaQuiesceReceipt, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, worker := range r.workers {
		p := worker.pause
		if p.ID == id && id != "" && workerLive(worker) {
			return autowork.AgentQuotaQuiesceReceipt{ID: p.ID, TaskID: p.TaskID, AgentID: p.AgentID, LeaseID: p.LeaseID,
				RuntimeEpoch: p.RuntimeEpoch, SessionIncarnation: p.SessionIncarnation, Seq: p.Seq}, nil
		}
	}
	return autowork.AgentQuotaQuiesceReceipt{}, store.ErrNotFound
}

func workerLive(worker *agentWorker) bool {
	select {
	case <-worker.done:
		return false
	case <-worker.proc.done:
		return false
	default:
		return true
	}
}

type parkedQuotaAgent struct {
	worker *agentWorker
	pause  localrun.AgentQuotaReceipt
	lease  store.ResourceLease
}

func (r *desktopAgentRuntime) parkedQuotaAgents() []parkedQuotaAgent {
	r.mu.Lock()
	defer r.mu.Unlock()
	var parked []parkedQuotaAgent
	for _, worker := range r.workers {
		if worker.pause.ID != "" {
			parked = append(parked, parkedQuotaAgent{worker, worker.pause, worker.claim.Lease})
		}
	}
	return parked
}

func (r *desktopAgentRuntime) readyQuota(ctx context.Context, w *store.Writer) ([]autowork.AgentReady, error) {
	var ready []autowork.AgentReady
	for _, p := range r.parkedQuotaAgents() {
		ref := p.worker.actor.ref
		if !workerLive(p.worker) || p.pause.AgentQuotaBinding != agentQuotaBinding(ref, p.lease.ID) {
			continue
		}
		live, err := w.Agent(ref.ID)
		if err != nil {
			return nil, err
		}
		if !sameAgentSession(ref, live) || live.State != "waiting_quota" {
			continue
		}
		if _, err := r.queue.authority.authorize(ctx, w, live, botchat.AgentSend); err != nil {
			if errors.Is(err, botchat.ErrDenied) {
				continue
			}
			return nil, err
		}
		old, err := w.ResourceLease(p.lease.ID)
		if err != nil {
			return nil, err
		}
		if old.State != "released" || old.AcquiredSeq != p.lease.AcquiredSeq {
			continue
		}
		ready = append(ready, autowork.AgentReady{EnqueueSeq: p.worker.work.enqueueSeq, BotLimit: desktopAgentBotLimit,
			Lease: store.ResourceLease{Kind: store.WorkExecution, TaskID: ref.TaskID, BotID: ref.BotID, ProjectID: ref.ProjectID,
				AgentID: ref.ID, Pool: ref.Pool, RuntimeEpoch: ref.RuntimeEpoch, Priority: old.Priority}})
	}
	return ready, nil
}

func (r *desktopAgentRuntime) quotaContinuation(claim autowork.AgentClaim) (parkedQuotaAgent, error) {
	if claim.Continuation == nil || !claim.ResumingQuota || claim.QuotaContinueKey == "" || claim.QuotaPauseSeq <= 0 {
		return parkedQuotaAgent{}, store.ErrBotConflict
	}
	for _, p := range r.parkedQuotaAgents() {
		if sameAgentSession(p.worker.actor.ref, *claim.Continuation) && p.pause.Seq == claim.QuotaPauseSeq &&
			p.pause.AgentQuotaBinding == agentQuotaBinding(*claim.Continuation, p.lease.ID) && claim.Lease.ID != p.lease.ID {
			return p, nil
		}
	}
	return parkedQuotaAgent{}, store.ErrBotConflict
}

func quotaPromptHash(claim autowork.AgentClaim) string {
	return fmt.Sprintf("%x", sha256.Sum256(fmt.Appendf(nil, "%s\n%d\n%s\n%s", claim.Lease.ID,
		claim.QuotaPauseSeq, claim.QuotaContinueKey, agentQuotaContinueText)))
}

func (r *desktopAgentRuntime) sealQuotaContinuation(ctx context.Context, w *store.Writer, claim autowork.AgentClaim) error {
	p, err := r.quotaContinuation(claim)
	if err != nil || !workerLive(p.worker) {
		return errors.Join(store.ErrBotConflict, err)
	}
	ref := *claim.Continuation
	if _, err := r.queue.authority.authorize(ctx, w, ref, botchat.AgentPrompt); err != nil {
		return err
	}
	if err := autowork.CheckAgentEffect(ctx, w, autowork.AgentPromptSend, ref, claim.Lease.ID); err != nil {
		return err
	}
	_, err = w.BeginAgentPrompt(store.PromptIntent{AgentID: ref.ID, RuntimeEpoch: ref.RuntimeEpoch,
		SessionIncarnation: ref.SessionIncarnation, Key: claim.QuotaContinueKey, Kind: "quota-continue", IntentHash: quotaPromptHash(claim)})
	return err
}

func (r *desktopAgentRuntime) runQuotaContinuation(ctx context.Context, claim autowork.AgentClaim) error {
	p, err := r.quotaContinuation(claim)
	if err != nil {
		return err
	}
	worker := p.worker
	parked := false
	defer func() {
		if !parked {
			r.unregister(worker)
			closeAgentProcess(ctx, worker.proc)
		}
	}()
	ref := *claim.Continuation
	var intent store.PromptIntent
	authorize := func(w *store.Writer) error {
		if _, err := r.queue.authority.authorize(ctx, w, ref, botchat.AgentPrompt); err != nil {
			return err
		}
		var err error
		intent, err = w.AgentPromptByKey(ref.ID, claim.QuotaContinueKey)
		if err != nil || intent.State != "intended" || intent.Kind != "quota-continue" || intent.IntentHash != quotaPromptHash(claim) ||
			intent.RuntimeEpoch != ref.RuntimeEpoch || intent.SessionIncarnation != ref.SessionIncarnation || intent.Version <= claim.Lease.AcquiredSeq {
			return errors.Join(store.ErrBotConflict, err)
		}
		return nil
	}
	// Stop locating the parked receipt before attempting thaw, not after an
	// ACK. A transport failure cannot authorize another continuation.
	r.mu.Lock()
	if worker.pause != p.pause {
		r.mu.Unlock()
		return r.failQuota(ctx, worker, claim, store.ErrBotConflict)
	}
	worker.pause, worker.claim = localrun.AgentQuotaReceipt{}, claim
	r.mu.Unlock()
	worker.actor.mu.Lock()
	worker.actor.leaseID = claim.Lease.ID
	worker.actor.mu.Unlock()
	if err := worker.proc.quota.resume(ctx, p.pause, claim.Lease.ID, func(send func() error) error {
		return autowork.WithAgentEffect(ctx, r.queue.log, autowork.AgentPromptSend, ref, claim.Lease.ID, authorize, send)
	}); err != nil {
		return r.failQuota(ctx, worker, claim, err)
	}
	err = r.runPrepared(ctx, claim, worker, worker.work, intent, true, agentQuotaContinueText)
	if errors.Is(err, errAgentQuotaParked) {
		parked = true
		return nil
	}
	if errors.Is(err, errAgentQuotaUnproven) {
		return err // pauseQuota already attempted terminal drain.
	}
	if err != nil {
		return r.failQuota(ctx, worker, claim, err)
	}
	return nil
}

// A failed quiesce or unclear thaw is a terminal fence, never a pause. The
// blocked todo is durable; only independent host drain releases an active lease.
func (r *desktopAgentRuntime) failQuota(ctx context.Context, worker *agentWorker, claim autowork.AgentClaim, cause error) error {
	worker.proc.quota.close()
	worker.proc.peer.Close()
	r.mu.Lock()
	worker.pause = localrun.AgentQuotaReceipt{}
	r.mu.Unlock()
	if ctx.Err() != nil {
		return errors.Join(errAgentQuotaUnproven, cause, ctx.Err())
	}
	settle, cancel := context.WithTimeout(ctx, 35*time.Second)
	defer cancel()
	ref := worker.actor.ref
	target := autowork.AgentStopTarget{Agent: ref, Lease: claim.Lease}
	proof, drainErr := r.stops().DrainAgent(settle, target)
	commit, end := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer end()
	_, err := r.queue.log.Write(commit, func(w *store.Writer) error {
		live, err := w.Agent(ref.ID)
		if err != nil || !sameAgentSession(live, ref) {
			return errors.Join(store.ErrBotConflict, err)
		}
		if err := r.queue.service.BlockAgentWork(commit, w, claim.Lease, "recovery_evidence_incomplete"); err != nil {
			return err // Revoked work remains owned by C's stop pass.
		}
		if drainErr == nil {
			turn, err := w.ActiveAgentPrompt(ref.ID)
			if err == nil {
				if err := w.EndAgentDeliveries(turn, "uncertain"); err != nil {
					return err
				}
				err = w.SetAgentPromptState(ref.ID, turn.TurnNo, ref.RuntimeEpoch, turn.Version, "interrupted")
			}
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				return err
			}
			if err := w.ReleaseResourceLease(store.LeaseRelease{LeaseID: claim.Lease.ID, RuntimeEpoch: ref.RuntimeEpoch,
				Kind: "exited", EvidenceID: proof.ID}); err != nil {
				return err
			}
		}
		live.State = "blocked"
		return w.PutAgent(live, live.Version)
	})
	return errors.Join(errAgentQuotaUnproven, cause, drainErr, err)
}

func (r *desktopAgentRuntime) closeQuotaWorkers(ctx context.Context) {
	r.mu.Lock()
	var workers []*agentWorker
	for _, worker := range r.workers {
		if worker.proc.quota != nil {
			workers = append(workers, worker)
		}
	}
	r.mu.Unlock()
	for _, worker := range workers {
		worker.proc.quota.close()
		worker.proc.peer.Close()
	}
	for _, worker := range workers {
		closeAgentProcess(ctx, worker.proc)
	}
}
