package hub

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/localrun"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

// reworkArtifactProof is resolved by the host from committed records and never
// accepted from a request. It deliberately excludes the current session pointer.
type reworkArtifactProof struct {
	intent           store.MergeCandidate
	checkpoint       store.Checkpoint
	agentID, leaseID string
	sessionID        string
	incarnation      int64
}

// historicalGitArtifact reads exactly the requested candidate revision. A
// candidate need not still be on its branch or be the latest revision. This
// helper grants no new access: its caller must authorize the artifact read.
func (h agentCandidateHost) historicalGitArtifact(ctx context.Context, taskID string, revision int64) (guestwork.Result, localrun.Report, error) {
	_, r, report, err := h.verifiedReworkArtifact(ctx, taskID, revision)
	return r, report, err
}

func (h agentCandidateHost) verifiedReworkArtifact(ctx context.Context, taskID string, revision int64) (reworkArtifactProof, guestwork.Result, localrun.Report, error) {
	st := h.queue.log.Store
	intent, err := st.MergeBranchIntent(ctx, taskID, revision)
	if err != nil {
		return reworkArtifactProof{}, guestwork.Result{}, localrun.Report{}, err
	}
	proof, err := readReworkArtifactProof(ctx, st.DB(), intent)
	if err != nil {
		return reworkArtifactProof{}, guestwork.Result{}, localrun.Report{}, err
	}
	r, err := readReworkArtifactReceipts(h.queue.runner.cfg.Home, proof)
	if err != nil {
		return reworkArtifactProof{}, guestwork.Result{}, localrun.Report{}, err
	}
	report, err := h.queue.service.VerifyGitCandidateArtifact(ctx, intent, r, proof.checkpoint.Paths)
	if err != nil {
		return reworkArtifactProof{}, guestwork.Result{}, localrun.Report{}, err
	}
	return proof, r, report, nil
}

func readReworkArtifactProof(ctx context.Context, db *sql.DB, intent store.MergeCandidate) (p reworkArtifactProof, err error) {
	if intent.State != "branch_intended" || intent.TargetRef == "" || intent.SourceCheckpointSeq <= 0 ||
		intent.SourceCheckpointSeq >= intent.Version || intent.RuntimeEpoch <= 0 || intent.Revision <= 0 {
		return p, store.ErrBotConflict
	}
	p.intent = intent
	var raw []byte
	if err := db.QueryRowContext(ctx, `SELECT record FROM bot_agent_checkpoints WHERE seq=? AND copy_id=?`,
		intent.SourceCheckpointSeq, intent.CopyID).Scan(&raw); err != nil {
		return p, err
	}
	if err := json.Unmarshal(raw, &p.checkpoint); err != nil {
		return p, err
	}
	c := p.checkpoint
	if c.CopyID != intent.CopyID || c.Seq != intent.SourceCheckpointSeq || c.CandidateRev != intent.Revision ||
		c.RuntimeEpoch != intent.RuntimeEpoch || c.ManifestDigest == "" || len(c.Paths) == 0 {
		return p, store.ErrBotConflict
	}
	// Finish seals the branch intent, ended session and exiting lease in the
	// same transaction in that order. The final checkpoint is after acquisition
	// and before intent. Match the immutable ended session before lease release,
	// not the agent or copy projection which may already have a new generation.
	rows, err := db.QueryContext(ctx, `SELECT record FROM bot_work_leases
	 WHERE task_id=? AND kind='execution' AND state='released' AND acquired_seq<?
	 AND json_extract(record,'$.ReleasedSeq')>? AND json_extract(record,'$.RuntimeEpoch')=? LIMIT 2`,
		intent.TaskID, c.Seq, intent.Version, intent.RuntimeEpoch)
	if err != nil {
		return p, err
	}
	defer rows.Close()
	if !rows.Next() {
		return p, errors.Join(store.ErrNotFound, rows.Err())
	}
	if err := rows.Scan(&raw); err != nil {
		return p, err
	}
	var lease struct {
		store.ResourceLease
		Release *store.LeaseRelease `json:"release"`
	}
	if err := json.Unmarshal(raw, &lease); err != nil {
		return p, err
	}
	if rows.Next() || lease.Release == nil || lease.ID == "" || lease.ProjectID != intent.ProjectID ||
		lease.Release.LeaseID != lease.ID || lease.Release.RuntimeEpoch != intent.RuntimeEpoch || lease.Release.Kind != "exited" ||
		lease.Release.EvidenceID == "" {
		return p, store.ErrBotConflict
	}
	if err := rows.Close(); err != nil {
		return p, err
	}
	if err := rows.Err(); err != nil {
		return p, err
	}
	if err := db.QueryRowContext(ctx, `SELECT json_extract(payload,'$.value') FROM events
	 WHERE task_id=? AND type=? AND seq>? AND seq<? ORDER BY seq DESC LIMIT 1`,
		intent.TaskID, event.BotAgentSessionPut, intent.Version, lease.ReleasedSeq).Scan(&raw); err != nil {
		return p, err
	}
	var owner struct {
		store.AgentRef
		SessionID string `json:"acp_session_id"`
	}
	if err := json.Unmarshal(raw, &owner); err != nil {
		return p, err
	}
	if owner.ID == "" || owner.State != "ended" || owner.CopyID != intent.CopyID || owner.ProjectID != intent.ProjectID ||
		owner.TaskID != intent.TaskID || owner.BotID != lease.BotID || owner.RuntimeEpoch != intent.RuntimeEpoch ||
		owner.SessionIncarnation <= 0 || owner.SessionID == "" || (lease.AgentID != "" && lease.AgentID != owner.ID) ||
		lease.Release.EvidenceID != fmt.Sprintf("vm-fence:%s:%d:%s", owner.ID, owner.RuntimeEpoch, lease.ID) {
		return p, store.ErrBotConflict
	}
	p.agentID, p.leaseID, p.sessionID, p.incarnation = owner.ID, lease.ID, owner.SessionID, owner.SessionIncarnation
	return p, nil
}

func readReworkArtifactReceipts(home string, p reworkArtifactProof) (out guestwork.Result, err error) {
	if !filepath.IsLocal(p.agentID) || filepath.Base(p.agentID) != p.agentID || p.incarnation <= 0 || p.leaseID == "" {
		return out, store.ErrBotConflict
	}
	i, sample := p.intent, p.checkpoint
	var found bool
	for _, role := range []string{"launch", "load", "brief", "rework"} {
		proc := agentRunnerProcess{out: filepath.Join(home, "agent-runs", fmt.Sprintf("%s-%d-%s", p.agentID, i.RuntimeEpoch, role))}
		var transfer agentArtifactTransfer
		if err := proc.receipt("artifact-transfer.json", &transfer); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return out, err
		}
		if found || !agentArtifactName.MatchString(transfer.Name) || transfer.TaskID != i.TaskID || transfer.AgentID != p.agentID ||
			transfer.RuntimeEpoch != i.RuntimeEpoch || transfer.Incarnation != p.incarnation || transfer.LeaseID != p.leaseID ||
			transfer.Digest != sample.ManifestDigest {
			return guestwork.Result{}, store.ErrBotConflict
		}
		var checkpoint agentCheckpointReceipt
		if err := proc.receipt("copy-checkpoint.json", &checkpoint); err != nil {
			return out, err
		}
		if checkpoint.ManifestDigest != sample.ManifestDigest || !slices.Equal(checkpoint.Paths, sample.Paths) {
			return out, store.ErrBotConflict
		}
		if err := proc.receipt("copy-result.json", &out); err != nil {
			return guestwork.Result{}, err
		}
		if out.Directory != transfer.Name || out.VerifyExit != 0 || out.Changes <= 0 || out.Changes != len(sample.Paths) {
			return guestwork.Result{}, store.ErrBotConflict
		}
		found = true
	}
	if !found {
		return out, store.ErrNotFound
	}
	return out, nil
}
