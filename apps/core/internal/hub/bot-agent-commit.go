package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/autowork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

type agentCandidateHost struct {
	queue *agentLaunchQueue
	opts  autowork.StoreMergeHostOptions
}

func (h agentCandidateHost) finish(ctx context.Context, claim autowork.AgentClaim, ref store.AgentRef, work agentQueuedWork,
	proc *agentRunnerProcess, final agentFinalResult) error {
	if final.drain.LeaseID != claim.Lease.ID || final.result.Changes <= 0 {
		return store.ErrBotConflict
	}
	q := h.queue
	authorize := func(w *store.Writer) (autowork.AgentJobAuthority, error) {
		a, err := q.authority.bridge.AuthorizeAgentJob(ctx, w, ref.TaskID, botchat.AgentPrompt)
		if err != nil {
			return a, err
		}
		if !sameAgentSession(a.Agent, ref) || !a.ExpiresAt.After(time.Now()) {
			return a, botchat.ErrDenied
		}
		return a, autowork.CheckAgentEffect(ctx, w, autowork.AgentPromptSend, ref, claim.Lease.ID)
	}
	var a autowork.AgentJobAuthority
	var c store.CopyLease
	_, err := q.log.Write(ctx, func(w *store.Writer) error {
		var err error
		a, err = authorize(w)
		if err != nil {
			return err
		}
		c, err = w.CopyLease(ref.CopyID)
		return err
	})
	if err != nil {
		return err
	}
	if c.DirectoryEpoch != a.Epoch || c.TaskID != ref.TaskID || c.AgentID != ref.ID || c.ProjectID != ref.ProjectID ||
		c.RuntimeEpoch != ref.RuntimeEpoch || c.Mode == store.CopySharedRO {
		return store.ErrBotConflict
	}
	if err := moveAgentArtifact(q.runner.cfg.Home, proc, ref, final); err != nil {
		return err
	}
	e := autowork.DeliveryEntry{MergeCandidate: store.MergeCandidate{TaskID: ref.TaskID, ProjectID: ref.ProjectID, CopyID: c.ID,
		Revision: c.CandidateRev, RuntimeEpoch: ref.RuntimeEpoch, TargetRef: c.TargetRef, SourceBaseOID: c.SourceBaseOID},
		PhysicalKey: c.PhysicalKey, DirectoryEpoch: c.DirectoryEpoch}
	if c.Mode == store.CopyIsolatedRW {
		e, err = q.service.BuildGitCandidate(ctx, a.Directory, work.title, e, final.result)
	} else if c.Mode == store.CopySerialRW {
		var plan autowork.PlainDeliveryPlan
		plan, err = q.service.PreparePlainDelivery(final.result)
		e.State, e.ManifestDigest = autowork.MergeQueued, plan.ManifestDigest()
		if err == nil {
			e.TextLines = plan.TextLineCounts()
		}
	} else {
		return store.ErrBotConflict
	}
	if err != nil {
		return err
	}
	_, err = q.log.Write(ctx, func(w *store.Writer) error {
		bound, err := authorize(w)
		if err != nil {
			return err
		}
		if bound.Directory != a.Directory || bound.Identity != a.Identity || bound.Epoch != a.Epoch {
			return botchat.ErrDenied
		}
		live, err := w.CopyLease(c.ID)
		if err != nil {
			return err
		}
		if live != c {
			return store.ErrBotConflict
		}
		point := final.checkpoint(c)
		point.Seq, err = w.RecordCheckpointAfter(point, claim.Lease.AcquiredSeq)
		if err != nil {
			return err
		}
		if e.TargetRef == "" {
			e.ReadySeq = point.Seq
		}
		e, err = autowork.WriteStoreCandidateIntent(w, e, point)
		if err != nil {
			return err
		}
		if err := q.service.FinishAgentWork(ctx, w, claim.Lease, e, &final.result); err != nil {
			return err
		}
		owner, err := w.Agent(ref.ID)
		if err != nil {
			return err
		}
		owner.State = "ended"
		if err := w.PutAgent(owner, owner.Version); err != nil {
			return err
		}
		if err := w.ReleaseResourceLease(store.LeaseRelease{LeaseID: claim.Lease.ID, RuntimeEpoch: ref.RuntimeEpoch,
			Kind: "exited", EvidenceID: final.drain.ID}); err != nil {
			return err
		}
		live, err = w.CopyLease(c.ID)
		if err != nil {
			return err
		}
		live.State = "retained"
		if err := w.PutCopyLease(live, live.Version); err != nil {
			return err
		}
		e.MergeCandidate, err = w.MergeCandidate(e.TaskID, e.Revision)
		return err
	})
	if err != nil || e.TargetRef == "" {
		return err
	}
	// Only the fresh durable intent admits publication. If the call is
	// ambiguous, leave it reserved for observation, never send it again.
	if err := q.authority.bridge.PublishAgentGitCandidate(ctx, e, h.opts); err != nil {
		return err
	}
	if !autowork.ObserveGitCandidate(ctx, a.Directory, e) {
		return autowork.ErrDeliveryUncertain
	}
	return h.queueObservedBranch(ctx, e)
}

func (h agentCandidateHost) queueObservedBranch(ctx context.Context, e autowork.DeliveryEntry) error {
	proof := store.PublishEvidence{TaskID: e.TaskID, CandidateRev: e.Revision, IntentSeq: e.Version, RuntimeEpoch: e.RuntimeEpoch,
		Kind: "branch", Outcome: "applied", ObservedResultOID: e.CandidateOID, ObservedResultTreeOID: e.SourceTreeOID,
		ManifestDigest: e.ManifestDigest, EvidenceID: fmt.Sprintf("git-branch:%s:%d", e.TaskID, e.Revision), ObservedAt: time.Now().UnixMilli()}
	_, err := h.queue.log.Write(ctx, func(w *store.Writer) error {
		c, err := w.MergeCandidate(e.TaskID, e.Revision)
		if err != nil {
			return err
		}
		if c.Version != e.Version || c.State != "branch_intended" {
			return store.ErrBotConflict
		}
		v, err := w.MergeQueue(c.ProjectID)
		if err != nil {
			return err
		}
		e.State, e.ReadySeq = autowork.MergeQueued, c.Version
		_, err = autowork.WriteDeliveryProjection(w, e.ProjectID, v.Version,
			autowork.DeliveryQueueChange{Entries: []autowork.DeliveryEntry{e}, Evidence: &proof}, nil)
		return err
	})
	return err
}

func (h agentCandidateHost) artifacts(ctx context.Context, e autowork.DeliveryEntry) (guestwork.Result, error) {
	var out guestwork.Result
	st := h.queue.log.Store
	ref, err := st.AgentForTask(ctx, e.TaskID)
	if err != nil {
		return out, err
	}
	if ref.ProjectID != e.ProjectID || ref.CopyID != e.CopyID || ref.RuntimeEpoch != e.RuntimeEpoch || e.SourceCheckpointSeq <= 0 {
		return out, store.ErrBotConflict
	}
	// The latest checkpoint is not necessarily the sample this candidate bound.
	var raw []byte
	if err := st.DB().QueryRowContext(ctx, `SELECT record FROM bot_agent_checkpoints WHERE seq=? AND copy_id=?`,
		e.SourceCheckpointSeq, e.CopyID).Scan(&raw); err != nil {
		return out, err
	}
	var sample store.Checkpoint
	if err := json.Unmarshal(raw, &sample); err != nil {
		return out, err
	}
	if sample.Seq != e.SourceCheckpointSeq || sample.CopyID != e.CopyID || sample.CandidateRev != e.Revision ||
		sample.RuntimeEpoch != e.RuntimeEpoch || sample.ManifestDigest == "" {
		return out, store.ErrBotConflict
	}
	var found bool
	for _, role := range []string{"launch", "load", "brief"} {
		p := agentRunnerProcess{out: filepath.Join(h.queue.runner.cfg.Home, "agent-runs", fmt.Sprintf("%s-%d-%s", ref.ID, ref.RuntimeEpoch, role))}
		var transfer agentArtifactTransfer
		if err := p.receipt("artifact-transfer.json", &transfer); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return out, err
		}
		if found || !agentArtifactName.MatchString(transfer.Name) || transfer.TaskID != ref.TaskID || transfer.AgentID != ref.ID ||
			transfer.RuntimeEpoch != ref.RuntimeEpoch || transfer.Incarnation != ref.SessionIncarnation ||
			transfer.Digest != sample.ManifestDigest || transfer.LeaseID == "" {
			return out, store.ErrBotConflict
		}
		var observed agentCheckpointReceipt
		if err := p.receipt("copy-checkpoint.json", &observed); err != nil {
			return out, err
		}
		if observed.ManifestDigest != sample.ManifestDigest || !slices.Equal(observed.Paths, sample.Paths) {
			return out, store.ErrBotConflict
		}
		if err := p.receipt("copy-result.json", &out); err != nil {
			return out, err
		}
		if out.Directory != transfer.Name || out.VerifyExit != 0 || out.Changes <= 0 || out.Changes != len(observed.Paths) {
			return out, store.ErrBotConflict
		}
		found = true
	}
	if !found {
		return out, store.ErrNotFound
	}
	return out, nil
}

func (h agentCandidateHost) backupDir(_ context.Context, e autowork.DeliveryEntry) (string, error) {
	name := fmt.Sprintf("%s-%d", e.TaskID, e.Revision)
	if !filepath.IsLocal(name) || filepath.Base(name) != name || e.Revision <= 0 {
		return "", store.ErrBotConflict
	}
	parent := filepath.Join(h.queue.runner.cfg.Home, "agent-delivery-backups")
	if err := os.Mkdir(parent, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return "", err
	}
	if st, err := os.Lstat(parent); err != nil || !st.IsDir() || st.Mode().Perm()&0o077 != 0 {
		return "", errors.New("unsafe agent backup directory")
	}
	return filepath.Join(parent, name), nil
}
