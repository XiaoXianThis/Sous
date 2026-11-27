package hub

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/autowork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/localrun"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

func (r *desktopAgentRuntime) fenceStartup(ctx context.Context) error {
	var owners []store.AgentRef
	var leases []store.ResourceLease
	_, err := r.queue.log.Write(ctx, func(w *store.Writer) error {
		var err error
		owners, err = stopAgentSessions(ctx, w)
		if err != nil {
			return err
		}
		leases, err = activeAgentLeases(ctx, w)
		return err
	})
	if err != nil {
		return err
	}
	byTask := make(map[string]store.ResourceLease)
	for _, l := range leases {
		if l.Kind == store.WorkExecution {
			byTask[l.TaskID] = l
		}
	}
	for _, ref := range owners {
		l := byTask[ref.TaskID]
		if ref.State == "ended" && l.ID == "" {
			continue
		}
		delete(byTask, ref.TaskID)
		target := autowork.AgentStopTarget{Agent: ref, Lease: l}
		proof, err := r.drainStartupAgent(ctx, target)
		if err != nil {
			// Preserve the unresolved owner; startup cannot admit either dispatcher.
			return r.blockUnprovenAgentFence(ctx, target, err)
		}
		if err := r.noteAgentInterruption(ctx, target, proof); err != nil {
			return err
		}
	}
	if len(byTask) != 0 {
		return errors.New("cannot fence execution lease without its durable copy owner")
	}
	return nil
}

// A reconnect failure during startup can be transient. Retry the exact same
// owner against the same fence, without opening a replacement Guest or
// releasing the lease. Keep the original startup time budget.
func (r *desktopAgentRuntime) drainStartupAgent(ctx context.Context, target autowork.AgentStopTarget) (autowork.AgentDrainEvidence, error) {
	fence, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	proof, err := r.stops().DrainAgent(fence, target)
	if !errors.Is(err, localrun.ErrAgentFenceUnproven) {
		return proof, err
	}
	timer := time.NewTimer(250 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-fence.Done():
		return proof, err
	case <-timer.C:
		next, retryErr := r.stops().DrainAgent(fence, target)
		if fence.Err() != nil && retryErr != nil {
			return proof, errors.Join(err, retryErr)
		}
		return next, retryErr
	}
}

// Park the exact failed owner without synthesizing an interruption or freeing
// its slot. A revoked delegation still belongs to C's stop reconciliation.
func (r *desktopAgentRuntime) blockUnprovenAgentFence(ctx context.Context, t autowork.AgentStopTarget, cause error) error {
	if !errors.Is(cause, localrun.ErrAgentFenceUnproven) || t.Agent.ID == "" || t.Lease.ID == "" || ctx.Err() != nil {
		return cause
	}
	_, err := r.queue.log.Write(ctx, func(w *store.Writer) error {
		live, err := w.Agent(t.Agent.ID)
		if err != nil {
			return err
		}
		if !sameAgentSession(live, t.Agent) || live.State == "ended" || live.State == "stopped" || live.State == "closed" {
			return store.ErrBotConflict
		}
		if live.State != "blocked" {
			live.State = "blocked"
			if err := w.PutAgent(live, live.Version); err != nil {
				return err
			}
		}
		return r.queue.service.BlockAgentWork(ctx, w, t.Lease, "recovery_evidence_incomplete")
	})
	return errors.Join(cause, err)
}

func (r *desktopAgentRuntime) noteAgentInterruption(ctx context.Context, t autowork.AgentStopTarget, proof autowork.AgentDrainEvidence) error {
	a := t.Agent
	if proof.ID == "" || proof.TaskID != a.TaskID || proof.AgentID != a.ID || proof.RuntimeEpoch != a.RuntimeEpoch ||
		proof.SessionIncarnation != a.SessionIncarnation || proof.LeaseID != t.Lease.ID || proof.Source != "vm" {
		return store.ErrBotConflict
	}
	_, err := r.queue.log.Write(ctx, func(w *store.Writer) error {
		live, err := w.Agent(a.ID)
		if err != nil {
			return err
		}
		if !sameAgentSession(live, a) {
			return store.ErrBotConflict
		}
		var revoked bool
		for id, depth := live.DelegationID, 0; id != "" && depth < 64; depth++ {
			d, err := w.BotDelegation(id)
			if err != nil {
				return err
			}
			if d.State == string(botchat.DelegationStopped) {
				revoked = true
				break
			}
			id = d.ParentID
		}
		if revoked || live.State == "stopped" || live.State == "ended" || live.State == "closed" {
			return nil // C's explicit stop pass owns settlement of revocation.
		}
		turn, err := w.ActiveAgentPrompt(a.ID)
		if err == nil {
			if turn.CreatedEpoch == live.RuntimeEpoch {
				if err := w.EndAgentDeliveries(turn, "uncertain"); err != nil {
					return err
				}
				err = w.SetAgentPromptState(a.ID, turn.TurnNo, live.RuntimeEpoch, turn.Version, "interrupted")
			} else {
				err = w.ReconcileAgentPrompt(a.ID, turn.TurnNo, live.RuntimeEpoch, turn.Version, "interrupted")
			}
		}
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		if t.Lease.ID != "" {
			if err := w.ReleaseResourceLease(store.LeaseRelease{LeaseID: t.Lease.ID, RuntimeEpoch: live.RuntimeEpoch,
				Kind: "exited", EvidenceID: proof.ID}); err != nil {
				return err
			}
		}
		if live.State != "interrupted" && live.State != "blocked" {
			live.State = "interrupted"
			return w.PutAgent(live, live.Version)
		}
		return nil
	})
	return err
}

func agentInterruptionSeq(ctx context.Context, tx *sql.Tx, ref store.AgentRef) (int64, error) {
	var seq int64
	err := tx.QueryRowContext(ctx, `SELECT COALESCE(MIN(e.seq),0) FROM events e JOIN bot_agent_turns t
	 ON t.agent_id=json_extract(e.payload,'$.AgentID') AND t.turn_no=json_extract(e.payload,'$.TurnNo')
	 WHERE e.type='bot.agent.prompt.state' AND t.agent_id=?1 AND t.state='interrupted'
	 AND t.turn_no=(SELECT MAX(turn_no) FROM bot_agent_turns WHERE agent_id=t.agent_id)
	 AND json_extract(e.payload,'$.State')='interrupted'
	 AND (t.intent_key<>'launch-anchor' OR ?2=0)`, ref.ID, ref.SessionIncarnation).Scan(&seq)
	return seq, err
}

func startupAgentInterruptions(ctx context.Context, w *store.Writer) ([]autowork.StartupInterruption, error) {
	owners, err := stopAgentSessions(ctx, w)
	if err != nil {
		return nil, err
	}
	var out []autowork.StartupInterruption
	for _, a := range owners {
		if a.State != "interrupted" {
			continue
		}
		seq, err := agentInterruptionSeq(ctx, w.Tx(), a)
		if err != nil {
			return nil, err
		}
		idle := false
		if seq == 0 {
			if idle, err = agentIdleAtFence(ctx, w.Tx(), a); err != nil {
				return nil, err
			}
		}
		out = append(out, autowork.StartupInterruption{TaskID: a.TaskID, AgentID: a.ID, Seq: seq, Idle: idle})
	}
	return out, nil
}

// An owner fenced between turns has no interruption anchor: its latest turn
// ended done and nothing is active. That is a finished idle session, not
// missing evidence, and must not be replayed through a recovery prompt.
func agentIdleAtFence(ctx context.Context, tx *sql.Tx, ref store.AgentRef) (bool, error) {
	var idle bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM bot_agent_turns t WHERE t.agent_id=?1 AND t.state='done'
	 AND t.turn_no=(SELECT MAX(turn_no) FROM bot_agent_turns WHERE agent_id=?1))
	 AND NOT EXISTS(SELECT 1 FROM bot_agent_turns WHERE agent_id=?1 AND `+activeAgentTurnSQL+`)`, ref.ID).Scan(&idle)
	return idle, err
}

const activeAgentTurnSQL = `state IN ('intended','accepted','running','cancelling')`

func (r *desktopAgentRuntime) readyRecovery(ctx context.Context, w *store.Writer, now time.Time) ([]autowork.AgentReady, error) {
	owners, err := stopAgentSessions(ctx, w)
	if err != nil {
		return nil, err
	}
	var ready []autowork.AgentReady
	for _, a := range owners {
		if a.State != "interrupted" || a.Pool.Source != store.PoolProvider {
			continue
		}
		if _, ok := qualifiedAgentProfile(r.queue.authority.profile, a.HelperID, a.AdapterVersion); !ok {
			continue
		}
		source, err := r.queue.service.AgentHelperSource(ctx, w, a.HelperID)
		if err != nil {
			return nil, err
		}
		if source != guestwork.SourceSous {
			continue
		}
		p, err := w.QuotaPool(a.Pool.PoolID)
		if err != nil {
			return nil, err
		}
		if p.Binding != a.Pool {
			continue
		}
		dir, err := r.queue.authority.bridge.AuthorizeAgentJob(ctx, w, a.TaskID, autowork.AgentJobRecover)
		if errors.Is(err, botchat.ErrDenied) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if dir.Agent != a || !dir.ExpiresAt.After(now) {
			continue
		}
		seq, err := agentInterruptionSeq(ctx, w.Tx(), a)
		if err != nil {
			return nil, err
		}
		if seq == 0 {
			continue
		}
		ready = append(ready, autowork.AgentReady{EnqueueSeq: seq, InterruptionSeq: seq, BotLimit: desktopAgentBotLimit,
			Lease: store.ResourceLease{Kind: store.WorkExecution, AgentID: a.ID, TaskID: a.TaskID, BotID: a.BotID, ProjectID: a.ProjectID,
				Pool: a.Pool, RuntimeEpoch: a.RuntimeEpoch + 1, Priority: store.WorkNormal}})
	}
	return ready, nil
}

func (r *desktopAgentRuntime) reserveRecovery(ctx context.Context, w *store.Writer, l store.ResourceLease, n int64) (i autowork.AgentInterruption, copy store.CopyLease, err error) {
	a, err := w.Agent(l.AgentID)
	if err != nil {
		return i, copy, err
	}
	if a.State != "interrupted" || a.TaskID != l.TaskID || a.ProjectID != l.ProjectID || a.BotID != l.BotID || a.Pool != l.Pool || a.RuntimeEpoch+1 != l.RuntimeEpoch {
		return i, copy, store.ErrBotConflict
	}
	seq, err := agentInterruptionSeq(ctx, w.Tx(), a)
	if err != nil || seq == 0 || seq != n {
		return i, copy, errors.Join(store.ErrBotConflict, err)
	}
	dir, err := r.queue.authority.bridge.AuthorizeAgentJob(ctx, w, a.TaskID, autowork.AgentJobRecover)
	if err != nil {
		return i, copy, err
	}
	if dir.Agent != a || !dir.ExpiresAt.After(time.Now()) {
		return i, copy, botchat.ErrDenied
	}
	copy, err = w.CopyLease(a.CopyID)
	if err != nil {
		return i, copy, err
	}
	if copy.DirectoryEpoch != dir.Epoch || copy.RuntimeEpoch != a.RuntimeEpoch || copy.AgentID != a.ID || copy.State != "ready" || copy.BaseManifestDigest == "" {
		return i, copy, store.ErrBotConflict
	}
	copy.RuntimeEpoch = l.RuntimeEpoch
	if err := w.PutCopyLease(copy, copy.Version); err != nil {
		return i, copy, err
	}
	copy, err = w.CopyLease(copy.ID)
	if err != nil {
		return i, copy, err
	}
	a.State, a.RuntimeEpoch = "recovering", l.RuntimeEpoch
	if err := w.PutAgent(a, a.Version); err != nil {
		return i, copy, err
	}
	i.Seq = n
	i.Ref, err = w.Agent(a.ID)
	if err == nil {
		err = r.queue.service.MarkAgentRunning(ctx, w, autowork.AgentClaim{Lease: l}, n)
	}
	return i, copy, err
}

func (r *desktopAgentRuntime) authorizeRecovery(ctx context.Context, w *store.Writer, a autowork.RecoveryAdmission) (store.CopyLease, error) {
	ref := a.Interruption.Ref
	dir, err := r.queue.authority.bridge.AuthorizeAgentJob(ctx, w, ref.TaskID, autowork.AgentJobRecover)
	if err != nil {
		return store.CopyLease{}, err
	}
	if !sameAgentSession(dir.Agent, ref) || !dir.ExpiresAt.After(time.Now()) {
		return store.CopyLease{}, botchat.ErrDenied
	}
	copy, err := w.CopyLease(ref.CopyID)
	if err != nil {
		return copy, err
	}
	pin := a.Copy
	if copy.DirectoryEpoch != dir.Epoch || copy.DirectoryEpoch != pin.DirectoryEpoch || copy.ID != pin.ID ||
		copy.PhysicalKey != pin.PhysicalKey || copy.BaseManifestDigest != pin.BaseManifestDigest || copy.Mode != pin.Mode ||
		copy.TargetRef != pin.TargetRef || copy.SourceBaseOID != pin.SourceBaseOID || copy.CandidateRev != pin.CandidateRev ||
		copy.RuntimeEpoch != ref.RuntimeEpoch || copy.AgentID != ref.ID || copy.TaskID != ref.TaskID || copy.ProjectID != ref.ProjectID {
		return copy, store.ErrBotConflict
	}
	return copy, nil
}
