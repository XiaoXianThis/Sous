package store

import (
	"context"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
)

const botMergeApprovalSchema = `
CREATE TABLE bot_merge_approvals (
 id TEXT NOT NULL PRIMARY KEY,
 task_id TEXT NOT NULL,
 candidate_rev INTEGER NOT NULL,
 approval_seq INTEGER NOT NULL UNIQUE REFERENCES events(seq),
 consumed_by TEXT NOT NULL DEFAULT '',
 FOREIGN KEY(task_id,candidate_rev) REFERENCES bot_merge_entries(task_id,candidate_rev)
);
`

// ManualMergeApproval is a user's approval of one exact merge result, not a
// request to enqueue the candidate. At is Unix milliseconds; ConsumedBy is
// read-only and is set by the one successful consumption.
type ManualMergeApproval struct {
	ID, ProjectID, TaskID                     string
	Revision, PolicyRev, At                   int64
	TargetRef, CandidateOID, CandidateTreeOID string
	TargetOID                                 string `json:",omitempty"` // Approved Git target tip, independent of the result tree.
	ManifestDigest, ConsumedBy                string
	ReviewSeq                                 int64 `json:",omitempty"` // Store-stamped for rework only
}

type manualMergeApprovalUse struct {
	ID, MergeEntryID string
}

// RecordManualMergeApproval is only for the authenticated user entry point.
// The caller resolves the exact pins approved by the user, not model inputs.
func (w *Writer) RecordManualMergeApproval(a ManualMergeApproval) error {
	if a.ReviewSeq != 0 {
		return ErrBotConflict
	}
	if _, rework, err := w.BotReworkDelivery(a.TaskID, a.Revision); err != nil {
		return err
	} else if rework {
		c, err := w.MergeCandidate(a.TaskID, a.Revision)
		if err != nil {
			return err
		}
		a.ReviewSeq = c.ReviewSeq
	}
	ev := event.New(event.BotAgentMergeApproved, event.ActorUser, "", a)
	ev.TaskID, ev.TS = a.TaskID, a.At
	_, err := w.Append(ev)
	return err
}

func readManualMergeApproval(ctx context.Context, q botQuerier, id string) (ManualMergeApproval, error) {
	return agentRecord[ManualMergeApproval](ctx, q, `SELECT json_set(e.payload,'$.ConsumedBy',a.consumed_by)
 FROM bot_merge_approvals a JOIN events e ON e.seq=a.approval_seq
 WHERE a.id=? AND e.type=? AND e.actor=?`, id, event.BotAgentMergeApproved, event.ActorUser)
}

func (w *Writer) ManualMergeApproval(id string) (ManualMergeApproval, error) {
	return readManualMergeApproval(w.ctx, w.tx, id)
}

// ConsumeManualMergeApproval is for the final authority writer after it
// compares the approval to the exact prepared result and current policy.
// Even a repeat with the same mergeEntryID is a conflict, not a new grant.
func (w *Writer) ConsumeManualMergeApproval(id, mergeEntryID string) error {
	if !w.botAgents {
		return ErrBotAgentsDisabled
	}
	a, err := w.ManualMergeApproval(id)
	if err != nil {
		return err
	}
	_, err = w.appendAgentFact(event.BotAgentMergeApprovalUsed, a.TaskID, 0, manualMergeApprovalUse{id, mergeEntryID})
	return err
}

func projectManualMergeApproval(w *Writer, ev event.Event, a ManualMergeApproval) error {
	if !agentKey(a.ID) || a.TaskID != ev.TaskID || a.Revision <= 0 || a.PolicyRev <= 0 || a.At <= 0 || a.At != ev.TS || a.ConsumedBy != "" {
		return ErrBotConflict
	}
	if a.TargetRef == "" {
		if a.TargetOID != "" || a.CandidateOID != "" || a.CandidateTreeOID != "" || !agentKey(a.ManifestDigest) {
			return ErrBotConflict
		}
	} else if a.TargetRef == "HEAD" || !agentKey(a.TargetRef) || !agentKey(a.TargetOID) || !agentKey(a.CandidateOID) || !agentKey(a.CandidateTreeOID) || a.ManifestDigest != "" {
		return ErrBotConflict
	}
	c, err := w.MergeCandidate(a.TaskID, a.Revision)
	if err != nil {
		return errOrConflictUnlessDB(err)
	}
	if err := w.CheckDeliveryUnfrozen(c.TaskID, c.Revision); err != nil {
		return err
	}
	// An unchanged result tree does not prove that the target tip is unchanged.
	// Seal the displayed target now so the final writer can compare both pins.
	if c.ProjectID != a.ProjectID || c.RuntimeEpoch <= 0 || c.TargetRef != a.TargetRef || c.CandidateOID != a.CandidateOID ||
		a.TargetRef != "" && (c.State != "blocked" || c.ExpectedTargetOID != a.TargetOID) ||
		a.TargetRef == "" && c.ManifestDigest != a.ManifestDigest {
		return ErrBotConflict
	}
	i, rework, err := w.BotReworkDelivery(c.TaskID, c.Revision)
	if err != nil {
		return err
	}
	if rework {
		if i.State != BotReworkAwaitingApproval || c.BlockedCode != mergeReviewRequired || c.ExpectedResultOID != "" || a.ReviewSeq != c.ReviewSeq ||
			a.ReviewSeq <= i.BranchAttemptSeq || a.ReviewSeq >= ev.Seq || !matchesReworkApproval(c, a) {
			return ErrBotConflict
		}
		if err := w.checkBotReworkReview(c); err != nil {
			return err
		}
		var duplicate bool
		if err := w.tx.QueryRowContext(w.ctx, `SELECT EXISTS(SELECT 1 FROM bot_merge_approvals m JOIN events e ON e.seq=m.approval_seq
 WHERE m.task_id=? AND m.candidate_rev=? AND json_extract(e.payload,'$.ReviewSeq')=?)`, c.TaskID, c.Revision, a.ReviewSeq).Scan(&duplicate); err != nil || duplicate {
			return errOrConflict(err)
		}
	} else if a.ReviewSeq != 0 {
		return ErrBotConflict
	}
	return w.agentExec(`INSERT INTO bot_merge_approvals(id,task_id,candidate_rev,approval_seq) VALUES(?,?,?,?)
 ON CONFLICT(id) DO NOTHING`, a.ID, a.TaskID, a.Revision, ev.Seq)
}

func projectManualMergeApprovalUse(w *Writer, ev event.Event, p manualMergeApprovalUse) error {
	if !agentKey(p.ID) || !agentKey(p.MergeEntryID) {
		return ErrBotConflict
	}
	a, err := w.ManualMergeApproval(p.ID)
	if err != nil {
		return errOrConflictUnlessDB(err)
	}
	if a.TaskID != ev.TaskID {
		return ErrBotConflict
	}
	if err := w.CheckDeliveryUnfrozen(a.TaskID, a.Revision); err != nil {
		return err
	}
	// Older Git approvals have no target tip to compare. They remain readable
	// as history, but can't be spent. Legacy plain-directory approvals can.
	return w.agentExec(`UPDATE bot_merge_approvals SET consumed_by=? WHERE id=? AND task_id=? AND consumed_by='' AND approval_seq<?
 AND EXISTS(SELECT 1 FROM events e WHERE e.seq=approval_seq AND json_extract(e.payload,'$.TargetRef')<>'HEAD'
 AND CASE WHEN json_extract(e.payload,'$.TargetRef')='' THEN COALESCE(json_extract(e.payload,'$.TargetOID'),'')=''
 ELSE json_extract(e.payload,'$.TargetOID')<>'' END)`,
		p.MergeEntryID, p.ID, ev.TaskID, ev.Seq)
}

func matchesReworkApproval(c MergeCandidate, a ManualMergeApproval) bool {
	return a.TaskID == c.TaskID && a.ProjectID == c.ProjectID && a.Revision == c.Revision && a.TargetRef == c.TargetRef &&
		a.TargetOID == c.ExpectedTargetOID && a.CandidateOID == c.CandidateOID && a.CandidateTreeOID == c.CandidateTreeOID && a.PolicyRev == c.PolicyVersion
}
