package hub

import (
	"context"
	"fmt"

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

// publishGitRework is only for fresh publication. The caller supplies a live
// ledger admission binding both lease IDs and the exact publish_pending intent;
// observation and queueing remain separate, never a fallback to another CAS.
func (h agentCandidateHost) publishGitRework(ctx context.Context, e autowork.DeliveryEntry, priorLeaseID, leaseID string, admit autowork.ReworkGitPublishAdmission) error {
	if e.Revision <= 1 || admit == nil {
		return store.ErrBotConflict
	}
	old, _, _, err := h.verifiedReworkArtifact(ctx, e.TaskID, e.Revision-1)
	if err != nil {
		return err
	}
	next, _, _, err := h.verifiedReworkArtifact(ctx, e.TaskID, e.Revision)
	if err != nil {
		return err
	}
	if old.leaseID != priorLeaseID || next.leaseID != leaseID || old.agentID != next.agentID || old.incarnation != next.incarnation ||
		old.sessionID != next.sessionID || old.intent.CopyID != next.intent.CopyID || next.intent.Version != e.Version || next.intent.RuntimeEpoch != old.intent.RuntimeEpoch+1 {
		return store.ErrBotConflict
	}
	return h.queue.authority.bridge.PublishAgentGitRework(ctx, e, h.opts, func(w *store.Writer, candidate store.MergeCandidate) (autowork.ReworkGitSource, error) {
		pin, err := admit(w, candidate)
		if err != nil {
			return pin, err
		}
		if pin != reworkSourcePin(old, candidate.SourceBaseOID) {
			return pin, store.ErrBotConflict
		}
		return pin, nil
	})
}
