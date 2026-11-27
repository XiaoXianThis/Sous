package autowork

import (
	"context"
	"errors"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

// MarkAgentRunning is called after sealing the launch anchor, before mounting
// or starting a process. Recovery calls it after reserving the fenced owner
// against its existing interruption anchor. This does not authorize a send.
func (s *Service) MarkAgentRunning(ctx context.Context, w *store.Writer, claim AgentClaim, interruptionSeq int64) error {
	l, err := checkedQuotaLease(w, claim)
	if err != nil {
		return err
	}
	j, err := p3WorkInWriter(ctx, w, l.TaskID)
	if err != nil {
		return err
	}
	if j.Protocol != store.BotAgentWorkProtocol || l.State != "active" || j.Bot != l.BotID || j.Project != l.ProjectID ||
		(j.State != StateQueued && j.State != StateInterrupted && j.State != StateRunning) {
		return store.ErrBotConflict
	}
	ref, err := w.AgentForTask(j.ID)
	if err != nil {
		return err
	}
	pool, err := w.QuotaPool(l.Pool.PoolID)
	if err != nil {
		return err
	}
	if l.Pool != pool.Binding || ref.Pool != l.Pool || ref.RuntimeEpoch != l.RuntimeEpoch {
		return store.ErrBotConflict
	}
	action := AgentJobLaunch
	if l.AgentID == "" {
		if err := checkLaunchAnchor(ctx, w, l, AgentInterruption{Ref: ref, Seq: interruptionSeq}); err != nil {
			return err
		}
	} else {
		if l.AgentID != ref.ID || ref.State != "recovering" || ref.Version <= l.AcquiredSeq || interruptionSeq >= l.AcquiredSeq {
			return store.ErrBotConflict
		}
		if err := checkInterruptionEvent(ctx, w, ref.ID, ref.RuntimeEpoch, interruptionSeq); err != nil {
			return err
		}
		action = AgentJobRecover
	}
	if _, err := s.bot.AuthorizeAgentJob(ctx, w, j.ID, action); err != nil {
		return err
	}
	if j.State == StateRunning {
		return nil
	}
	return s.persistWorkState(ctx, w, j, StateRunning, "正在准备安全环境", nil, false)
}

// FinishAgentWork marks verified execution done, not merged. Use the entry
// returned by WriteStoreCandidateIntent in the existing writer. The merge
// queue still owns independent review, publication evidence and writeback.
func (s *Service) FinishAgentWork(ctx context.Context, w *store.Writer, lease store.ResourceLease, candidate DeliveryEntry, result *guestwork.Result) error {
	l, err := checkedQuotaLease(w, AgentClaim{Lease: lease})
	if err != nil {
		return err
	}
	j, err := p3WorkInWriter(ctx, w, l.TaskID)
	if err != nil {
		return err
	}
	if j.Protocol != store.BotAgentWorkProtocol || j.State != StateRunning || l.State != "active" ||
		result == nil || result.Changes <= 0 || result.VerifyExit != 0 {
		return store.ErrBotConflict
	}
	a, err := s.bot.AuthorizeAgentJob(ctx, w, j.ID, botchat.AgentPrompt)
	if err != nil {
		return err
	}
	if err := CheckAgentEffect(ctx, w, AgentPromptSend, a.Agent, l.ID); err != nil {
		return err
	}
	if err := requireClosedQuotaTurn(w, a.Agent.ID); err != nil {
		return err
	}
	if candidate.TaskID != j.ID || candidate.ProjectID != j.Project || candidate.CopyID != a.Agent.CopyID ||
		candidate.RuntimeEpoch != l.RuntimeEpoch || candidate.SourceCheckpointSeq <= l.AcquiredSeq {
		return store.ErrBotConflict
	}
	live, err := w.MergeCandidate(j.ID, candidate.Revision)
	if err != nil {
		return err
	}
	if live.ProjectID != candidate.ProjectID || live.CopyID != candidate.CopyID || live.RuntimeEpoch != candidate.RuntimeEpoch ||
		live.SourceCheckpointSeq != candidate.SourceCheckpointSeq || live.ManifestDigest != candidate.ManifestDigest ||
		live.TargetRef != candidate.TargetRef || live.BranchRef != candidate.BranchRef || live.CandidateOID != candidate.CandidateOID ||
		live.SourceTreeOID != candidate.SourceTreeOID || live.SourceBaseOID != candidate.SourceBaseOID || live.State != candidate.State ||
		(live.TargetRef != "" && live.State != "branch_intended") || (live.TargetRef == "" && live.State != MergeQueued) {
		return store.ErrBotConflict
	}
	r := *result
	r.Directory, r.Summary = "", "" // Do not persist worker paths or legacy text.
	return s.persistWorkState(ctx, w, j, StateDone, "执行已验证，等待改动审查。", &r, false)
}

// BlockAgentWork keeps the original work and copy for inspection. A lease is
// not released by this transition, even when the adapter cannot continue.
func (s *Service) BlockAgentWork(ctx context.Context, w *store.Writer, lease store.ResourceLease, reason string) error {
	l, err := checkedQuotaLease(w, AgentClaim{Lease: lease})
	if err != nil {
		return err
	}
	j, err := p3WorkInWriter(ctx, w, l.TaskID)
	if err != nil {
		return err
	}
	ref, err := w.AgentForTask(j.ID)
	if errors.Is(err, store.ErrNotFound) && l.AgentID == "" && (j.State == StateQueued || j.State == StateBlocked) && prelaunchBlockReason(reason) {
		return s.blockAgentWork(ctx, w, j, reason)
	}
	if err != nil {
		return err
	}
	if ref.RuntimeEpoch != l.RuntimeEpoch || ref.Pool != l.Pool || (l.AgentID != "" && l.AgentID != ref.ID) {
		return store.ErrBotConflict
	}
	return s.blockAgentWork(ctx, w, j, reason)
}

// BlockUnlaunchedAgentWork records a trusted host preflight result before any
// lease, copy mount or agent launch. It never probes Git in the writer and
// never invents or changes a target ref for a detached HEAD.
func (s *Service) BlockUnlaunchedAgentWork(ctx context.Context, w *store.Writer, taskID string, reason string) error {
	if !prelaunchBlockReason(reason) {
		return store.ErrBotConflict
	}
	j, err := p3WorkInWriter(ctx, w, taskID)
	if err != nil {
		return err
	}
	if j.Protocol != store.BotAgentWorkProtocol || (j.State != StateQueued && j.State != StateBlocked) {
		return store.ErrBotConflict
	}
	if j.State == StateQueued {
		if _, err := s.bot.AuthorizeAgentJob(ctx, w, j.ID, AgentJobLaunch); err != nil {
			return err
		}
	}
	if _, err := w.AgentForTask(j.ID); !errors.Is(err, store.ErrNotFound) {
		if err != nil {
			return err
		}
		return store.ErrBotConflict
	}
	if err := requireOnlyStopLease(ctx, w, j.ID, ""); err != nil {
		return err
	}
	return s.blockAgentWork(ctx, w, j, reason)
}

func prelaunchBlockReason(reason string) bool {
	return reason == "detached_head" || reason == "binding_changed" || reason == store.BlockedWorkReviewInput
}

func (s *Service) blockAgentWork(ctx context.Context, w *store.Writer, j job, reason string) error {
	switch reason {
	case guestwork.FailureVMStart, guestwork.FailureImage, guestwork.FailureCopy, guestwork.FailureNetwork, guestwork.FailureAgentInstall, guestwork.FailureRuntime,
		store.BlockedWorkReviewInput, store.BlockedWorkReviewDecision, store.BlockedWorkModelProtocolMismatch, store.BlockedWorkVerificationFailed, store.BlockedWorkVerificationMissing, store.BlockedWorkSessionEndedIdle, "detached_head", "binding_changed", "recovery_uncertain", "recovery_evidence_incomplete", "evidence_incomplete", "unreported_changes":
	default:
		return store.ErrBotConflict
	}
	if j.State != StateQueued && j.State != StateRunning && j.State != StateInterrupted && j.State != StateBlocked {
		return store.ErrBotConflict
	}
	allowed, _, err := agentDelegation(w, j, time.Now())
	if err != nil {
		return err
	}
	if !allowed {
		return botchat.ErrDenied
	}
	return s.persistBlockedAgentWork(ctx, w, j, reason)
}

// persistBlockedAgentWork records a verified block without granting authority
// to run. Startup may park a lost owner even if its delegation has expired.
func (s *Service) persistBlockedAgentWork(ctx context.Context, w *store.Writer, j job, reason string) error {
	if j.State == StateBlocked && j.Reason == reason {
		return nil
	}
	if err := s.persistWorkState(ctx, w, j, StateBlocked, reason, nil, false); err != nil {
		return err
	}
	_, err := w.PutBlockedWorkTodo(j.ID, reason)
	return err
}

func requireOnlyStopLease(ctx context.Context, w *store.Writer, taskID, id string) error {
	var other bool
	if err := w.Tx().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM bot_work_leases WHERE task_id=? AND state<>'released' AND id<>?)`, taskID, id).Scan(&other); err != nil {
		return err
	}
	if other {
		return store.ErrBotConflict
	}
	return nil
}

// CancelAgentWork completes a durable revocation after the runtime hook has
// settled open prompt and recovery intents. It checks exact host drain proof
// before releasing any lease and does not discard private copies.
func (s *Service) CancelAgentWork(ctx context.Context, w *store.Writer, target AgentStopTarget, evidence AgentDrainEvidence) error {
	if !evidence.matches(target) {
		return store.ErrBotConflict
	}
	j, err := p3WorkInWriter(ctx, w, target.taskID())
	if err != nil {
		return err
	}
	if err := checkStopTarget(w, j, target, true); err != nil {
		return err
	}
	_, stopped, err := agentDelegation(w, j, time.Now())
	if err != nil {
		return err
	}
	if !stopped {
		return store.ErrBotConflict
	}
	if err := requireOnlyStopLease(ctx, w, j.ID, target.Lease.ID); err != nil {
		return err
	}
	if target.Agent.ID == "" {
		if _, err := w.AgentForTask(j.ID); !errors.Is(err, store.ErrNotFound) {
			if err != nil {
				return err
			}
			return store.ErrBotConflict
		}
	} else {
		if err := requireClosedQuotaTurn(w, target.Agent.ID); err != nil {
			return err
		}
		var pending bool
		if err := w.Tx().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM bot_agent_recoveries WHERE agent_id=? AND state IN ('intended','accepted'))`, target.Agent.ID).Scan(&pending); err != nil {
			return err
		}
		if pending {
			return store.ErrBotConflict
		}
	}
	if target.Lease.ID != "" {
		l, err := w.ResourceLease(target.Lease.ID)
		if err != nil {
			return err
		}
		if l.State != "draining" && l.State != "released" {
			return store.ErrBotConflict
		}
		if err := w.ReleaseResourceLease(store.LeaseRelease{LeaseID: l.ID, RuntimeEpoch: l.RuntimeEpoch, Kind: "exited", EvidenceID: evidence.ID}); err != nil {
			return err
		}
	}
	if target.Agent.ID != "" {
		a, err := w.Agent(target.Agent.ID)
		if err != nil {
			return err
		}
		if a.State != "stopped" {
			a.State = "stopped"
			if err := w.PutAgent(a, a.Version); err != nil {
				return err
			}
		}
	}
	switch j.State {
	case StateQueued, StateRunning, StateInterrupted, StateBlocked, StateDone:
		if err := s.persistWorkState(ctx, w, j, StateCancelled, "助手已叫停。", nil, false); err != nil {
			return err
		}
	}
	return w.CloseBlockedWorkTodo(j.ID)
}
