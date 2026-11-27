package hub

import (
	"context"
	"fmt"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/autowork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/localrun"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

func reworkSourcePin(p reworkArtifactProof, targetOID string) autowork.ReworkGitSource {
	c := p.intent
	return autowork.ReworkGitSource{Revision: c.Revision, IntentSeq: c.Version, Epoch: c.RuntimeEpoch,
		CheckpointSeq: c.SourceCheckpointSeq, OID: c.CandidateOID, ManifestDigest: c.ManifestDigest, TargetOID: targetOID}
}

// prepareGitRework is not a mount grant. The scheduler provides an admission
// that checks the claimed rework row and exact lease inside the effect writer.
func (h agentCandidateHost) prepareGitRework(ctx context.Context, e autowork.DeliveryEntry, pin localrun.AgentReworkCopyPin,
	priorLeaseID, drainEvidenceID string, admit autowork.ReworkGitPrepareAdmission, stage autowork.StageReworkGitCopy) (localrun.AgentReworkCopyReceipt, error) {
	p, _, _, err := h.verifiedReworkArtifact(ctx, e.TaskID, e.Revision)
	if err != nil {
		return localrun.AgentReworkCopyReceipt{}, err
	}
	if p.leaseID != priorLeaseID || drainEvidenceID != fmt.Sprintf("vm-fence:%s:%d:%s", p.agentID, p.intent.RuntimeEpoch, p.leaseID) ||
		pin.OldCheckpointDigest != p.checkpoint.ManifestDigest {
		return localrun.AgentReworkCopyReceipt{}, store.ErrBotConflict
	}
	return h.queue.authority.bridge.PrepareAgentGitRework(ctx, e, h.opts, reworkSourcePin(p, pin.TargetOID), pin, admit, stage)
}

// publishGitRework is only for fresh publication by the live execution path.
// Startup may observe the branch but must never call this method.
func (h agentCandidateHost) publishGitRework(ctx context.Context, e autowork.DeliveryEntry, intent store.BotReworkIntent, admit autowork.ReworkGitPublishAdmission) error {
	if admit == nil {
		return store.ErrBotConflict
	}
	old, err := h.checkGitReworkArtifacts(ctx, e, intent)
	if err != nil {
		return err
	}
	return h.queue.authority.bridge.PublishAgentGitRework(ctx, e, h.opts, intent, func(w *store.Writer, live store.BotReworkIntent, candidate store.MergeCandidate) (autowork.ReworkGitSource, error) {
		pin, err := admit(w, live, candidate)
		if err != nil {
			return pin, err
		}
		if pin != reworkSourcePin(old, candidate.SourceBaseOID) {
			return pin, store.ErrBotConflict
		}
		return pin, nil
	})
}

func (h agentCandidateHost) checkGitReworkArtifacts(ctx context.Context, e autowork.DeliveryEntry, intent store.BotReworkIntent) (reworkArtifactProof, error) {
	if e.Revision <= 1 || e.TaskID != intent.TaskID || e.Revision != intent.NextRev {
		return reworkArtifactProof{}, store.ErrBotConflict
	}
	old, _, _, err := h.verifiedReworkArtifact(ctx, e.TaskID, e.Revision-1)
	if err != nil {
		return old, err
	}
	next, _, _, err := h.verifiedReworkArtifact(ctx, e.TaskID, e.Revision)
	if err != nil {
		return old, err
	}
	if old.leaseID != intent.PriorLeaseID || next.leaseID != intent.LeaseID || old.agentID != intent.AgentID || old.agentID != next.agentID ||
		old.incarnation != intent.SessionIncarnation || old.incarnation != next.incarnation || old.sessionID != next.sessionID ||
		old.intent.CopyID != intent.CopyID || next.intent.CopyID != intent.CopyID || old.intent.Revision != intent.SourceRev ||
		old.intent.CandidateOID != intent.SourceOID || old.intent.ManifestDigest != intent.SourceManifest || old.intent.SourceCheckpointSeq != intent.SourceCheckpointSeq ||
		old.intent.RuntimeEpoch != intent.SourceEpoch || next.intent.Version != e.Version || next.intent.RuntimeEpoch != intent.RuntimeEpoch ||
		next.intent.RuntimeEpoch != old.intent.RuntimeEpoch+1 {
		return old, store.ErrBotConflict
	}
	return old, nil
}

// sealAgentReworkCandidate takes the candidate built from verified artifact
// bytes and the independent exit receipt from the matching host process. The
// ACP terminal alone cannot checkpoint, end the agent, or release its lease.
func (l storeAgentReworkLedger) sealAgentReworkCandidate(ctx context.Context, claim agentReworkClaim, e autowork.DeliveryEntry, point store.Checkpoint, exit autowork.AgentDrainEvidence) (store.BotReworkIntent, error) {
	var out store.BotReworkIntent
	if exit.ID != fmt.Sprintf("vm-fence:%s:%d:%s", claim.AgentID, claim.Epoch, claim.LeaseID) || exit.Source != "vm" ||
		exit.TaskID != claim.Pin.TaskID || exit.AgentID != claim.AgentID || exit.LeaseID != claim.LeaseID || exit.RuntimeEpoch != claim.Epoch || exit.SessionIncarnation != claim.Incarnation {
		return out, store.ErrBotConflict
	}
	_, err := l.log.Write(ctx, func(w *store.Writer) error {
		if err := l.check(ctx, w, claim, reworkCollect); err != nil {
			return err
		}
		i, lease, err := readAgentReworkClaim(w, claim)
		if err != nil {
			return err
		}
		p, err := reworkPrompt(w, claim, fmt.Sprintf("rework:%d", i.IntentSeq))
		if err != nil {
			return err
		}
		processed, err := reworkPromptProcessed(ctx, w, p)
		if err != nil {
			return err
		}
		if !processed {
			return errReworkPromptUnknown
		}
		if e.TaskID != i.TaskID || e.ProjectID != i.ProjectID || e.CopyID != i.CopyID || e.Revision != i.NextRev || e.RuntimeEpoch != i.RuntimeEpoch ||
			e.State != "branch_intended" || e.BranchRef != i.BranchRef || e.TargetRef != i.TargetRef || e.SourceBaseOID != i.TargetOID || e.CandidateOID == i.SourceOID ||
			point.CopyID != i.CopyID || point.RuntimeEpoch != i.RuntimeEpoch || point.CandidateRev != i.NextRev || point.Seq != 0 || len(point.Paths) == 0 {
			return store.ErrBotConflict
		}
		point.Seq, err = w.RecordCheckpointAfter(point, p.Version)
		if err != nil {
			return err
		}
		if _, err := autowork.WriteStoreCandidateIntent(w, e, point); err != nil {
			return err
		}
		a, err := w.Agent(i.AgentID)
		if err != nil {
			return err
		}
		a.State = "ended"
		if err := w.PutAgent(a, a.Version); err != nil {
			return err
		}
		if err := w.ReleaseResourceLease(store.LeaseRelease{LeaseID: lease.ID, RuntimeEpoch: i.RuntimeEpoch, Kind: "exited", EvidenceID: exit.ID}); err != nil {
			return err
		}
		copy, err := w.CopyLease(i.CopyID)
		if err != nil {
			return err
		}
		copy.State = "retained"
		if err := w.PutCopyLease(copy, copy.Version); err != nil {
			return err
		}
		out, err = w.AdvanceBotRework(i.TaskID, i.IntentSeq, i.Version, store.BotReworkPublishPending, exit.ID, time.Now().UnixMilli())
		return err
	})
	if err != nil {
		return store.BotReworkIntent{}, err
	}
	return out, nil
}

// observeGitRework never invokes CAS. An exact applied observation advances
// the journal and queues the new candidate atomically; other OIDs block it.
func (h agentCandidateHost) observeGitRework(ctx context.Context, e autowork.DeliveryEntry, intent store.BotReworkIntent) error {
	if _, err := h.checkGitReworkArtifacts(ctx, e, intent); err != nil {
		return err
	}
	return h.queue.authority.bridge.ObserveAgentGitRework(ctx, e, h.opts, intent, func(w *store.Writer, obs autowork.GitBranchObservation) error {
		return settleGitReworkObservation(w, intent, obs, time.Now().UnixMilli())
	})
}

func settleGitReworkObservation(w *store.Writer, i store.BotReworkIntent, obs autowork.GitBranchObservation, now int64) error {
	if _, err := w.CheckBotReworkAuthority(i, now); err != nil {
		return err
	}
	c, err := w.MergeCandidate(i.TaskID, i.NextRev)
	if err != nil {
		return err
	}
	if i.State != store.BotReworkPublishPending || i.BranchAttemptSeq <= i.BranchIntentSeq || i.BranchIntentSeq != c.Version || c.State != "branch_intended" {
		return store.ErrBotConflict
	}
	switch obs.Outcome {
	case "unchanged", "conflict":
		_, err := w.AdvanceBotRework(i.TaskID, i.IntentSeq, i.Version, store.BotReworkBlocked, "git-branch-"+obs.Outcome, now)
		return err
	case "applied":
		if obs.OID != c.CandidateOID || obs.TreeOID != c.SourceTreeOID {
			return store.ErrBotConflict
		}
	default:
		return autowork.ErrDeliveryUncertain
	}
	proof := store.PublishEvidence{TaskID: c.TaskID, CandidateRev: c.Revision, IntentSeq: c.Version, RuntimeEpoch: c.RuntimeEpoch,
		Kind: "branch", Outcome: "applied", ExpectedTargetOID: c.ExpectedTargetOID, ObservedResultOID: obs.OID, ObservedResultTreeOID: obs.TreeOID,
		ManifestDigest: c.ManifestDigest, EvidenceID: fmt.Sprintf("git-rework-branch:%d", i.BranchAttemptSeq), ObservedAt: now}
	q, err := w.MergeQueue(c.ProjectID)
	if err != nil {
		return err
	}
	c.State, c.ReadySeq = autowork.MergeQueued, c.Version
	if _, err := w.ApplyMergeQueueChange(c.ProjectID, q.Version, store.MergeQueueChange{Entries: []store.MergeCandidate{c}, Evidence: &proof}); err != nil {
		return err
	}
	_, err = w.AdvanceBotRework(i.TaskID, i.IntentSeq, i.Version, store.BotReworkReviewPending, proof.EvidenceID, now)
	return err
}
