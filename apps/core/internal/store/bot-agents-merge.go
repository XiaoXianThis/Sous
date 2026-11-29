package store

import (
	"context"
	"errors"
	"regexp"
	"slices"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
)

func (s *Store) MergeCandidates(ctx context.Context, projectID string, limit int) ([]MergeCandidate, error) {
	return agentRecords[MergeCandidate](ctx, s.db, `SELECT record FROM bot_merge_entries m WHERE project_id=?
 AND candidate_rev=(SELECT MAX(candidate_rev) FROM bot_merge_entries WHERE task_id=m.task_id)
 ORDER BY rank=0,rank,ready_seq=0,ready_seq,task_id LIMIT ?`, projectID, agentLimit(limit))
}

// MergeReviewPending reports whether the latest candidate awaits review.
func (s *Store) MergeReviewPending(ctx context.Context, taskID string) (bool, error) {
	var pending bool
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE((SELECT state='reviewing' OR (state='blocked' AND json_extract(record,'$.BlockedCode')=?)
 FROM bot_merge_entries WHERE task_id=? ORDER BY candidate_rev DESC LIMIT 1),0)`, mergeReviewRequired, taskID).Scan(&pending)
	return pending, err
}

func (w *Writer) MergeCandidate(taskID string, revision int64) (MergeCandidate, error) {
	return agentRecord[MergeCandidate](w.ctx, w.tx, `SELECT record FROM bot_merge_entries WHERE task_id=? AND candidate_rev=?`, taskID, revision)
}

func (w *Writer) PutMergeCandidate(candidate MergeCandidate, expectedVersion int64) error {
	_, err := w.appendAgentFact(event.BotAgentMergePut, candidate.TaskID, 0, agentChange[MergeCandidate]{candidate, expectedVersion})
	return err
}

var mergeBranchRef = regexp.MustCompile(`^refs/heads/sous/[a-z0-9][a-z0-9-]{0,40}$`)

func projectMergeCandidate(w *Writer, ev event.Event, p agentChange[MergeCandidate]) error {
	c := p.Value
	if err := w.CheckDeliveryUnfrozen(c.TaskID, c.Revision); err != nil {
		return err
	}
	if c.State != "blocked" {
		c.BlockedCode = ""
	}
	if c.TaskID != ev.TaskID || c.Revision <= 0 || c.ReadySeq < 0 || c.ReadySeq >= ev.Seq || c.ReviewSeq < 0 || c.ReviewSeq >= ev.Seq ||
		c.SourceCheckpointSeq < 0 || c.SourceCheckpointSeq >= ev.Seq ||
		c.PolicyVersion < 0 || c.Rank < 0 || c.RuntimeEpoch < 0 || !agentKey(c.ManifestDigest) || len(c.Dependencies) > 256 ||
		!agentOneOf(c.State, "branch_intended", "queued", "reviewing", "apply_intended", "blocked", "conflict", "uncertain", "merged", "rejected", "superseded") ||
		c.BlockedCode != "" && (c.RuntimeEpoch == 0 || !agentKey(c.BlockedCode)) ||
		c.TextLines != nil && (c.TextLines.Added < 0 || c.TextLines.Removed < 0 || c.RuntimeEpoch == 0) {
		return ErrBotConflict
	}
	copy, err := readCopyLease(w.ctx, w.tx, c.CopyID)
	if err != nil {
		return err
	}
	if copy.TaskID != c.TaskID || copy.ProjectID != c.ProjectID || copy.TargetRef != c.TargetRef || copy.State == "deleted" || copy.Mode == CopySharedRO {
		return ErrBotConflict
	}
	if c.TargetRef != "" {
		if !agentKey(c.SourceBaseOID) || !agentKey(c.CandidateOID) || c.CandidateTreeOID != "" && !agentKey(c.CandidateTreeOID) {
			return ErrBotConflict
		}
		if c.RuntimeEpoch == 0 {
			// An existing v31 record has only the original candidate tree.
			if !agentKey(c.CandidateTreeOID) || c.SourceTreeOID != "" || c.BranchRef != "" {
				return ErrBotConflict
			}
		} else if !agentKey(c.SourceTreeOID) || !mergeBranchRef.MatchString(c.BranchRef) || c.BranchRef == c.TargetRef {
			return ErrBotConflict
		}
	} else if c.SourceBaseOID != "" || c.CandidateOID != "" || c.SourceTreeOID != "" || c.CandidateTreeOID != "" ||
		c.BranchRef != "" || c.ExpectedTargetOID != "" || c.ExpectedResultOID != "" {
		return ErrBotConflict
	}
	old, err := w.MergeCandidate(c.TaskID, c.Revision)
	if err := agentVersion(p.ExpectedVersion, old.Version, err); err != nil {
		return err
	}
	var latest int64
	if err := w.tx.QueryRowContext(w.ctx, `SELECT COALESCE(MAX(candidate_rev),0) FROM bot_merge_entries WHERE task_id=?`, c.TaskID).Scan(&latest); err != nil {
		return err
	}
	if c.ManualReviewAfter != old.ManualReviewAfter && (ev.Type != event.BotAgentDeliveryAction || c.ManualReviewAfter != ev.Seq ||
		old.State != "blocked" || !(agentOneOf(old.BlockedCode, "target_moved", "review_failed") || old.TargetRef == "" && old.BlockedCode == mergeReviewRequired) || c.State != "queued") {
		return ErrBotConflict
	}
	if c.RetryReviewAfter != old.RetryReviewAfter && (ev.Type != event.BotAgentDeliveryAction ||
		c.RetryReviewAfter != ev.Seq || c.ManualReviewAfter != ev.Seq || !retryableReviewCandidate(old) || c.State != "queued") {
		return ErrBotConflict
	}
	if old.Version == 0 {
		if c.Revision != latest+1 || copy.CandidateRev != c.Revision || copy.SourceBaseOID != c.SourceBaseOID ||
			!agentOneOf(c.State, "branch_intended", "queued", "blocked") || c.State == "branch_intended" && c.TargetRef == "" ||
			c.RuntimeEpoch > 0 && (c.SourceCheckpointSeq == 0 || c.RuntimeEpoch != copy.RuntimeEpoch || c.CandidateTreeOID != "" || c.ExpectedTargetOID != "" || c.TargetRef != "" && c.State != "branch_intended") {
			return ErrBotConflict
		}
		if c.SourceCheckpointSeq != 0 {
			var own bool
			if err := w.tx.QueryRowContext(w.ctx, `SELECT EXISTS(SELECT 1 FROM bot_agent_checkpoints WHERE seq=? AND copy_id=?
 AND json_extract(record,'$.CandidateRev')=? AND json_extract(record,'$.RuntimeEpoch')=?)`,
				c.SourceCheckpointSeq, c.CopyID, c.Revision, c.RuntimeEpoch).Scan(&own); err != nil || !own {
				return errOrConflict(err)
			}
		}
		if latest != 0 {
			prior, err := w.MergeCandidate(c.TaskID, latest)
			if err != nil {
				return err
			}
			if !agentOneOf(prior.State, "merged", "blocked", "conflict", "rejected", "superseded") {
				return ErrBotConflict
			}
		}
	} else if c.Revision != latest || old.CopyID != c.CopyID || old.SourceBaseOID != c.SourceBaseOID || old.CandidateOID != c.CandidateOID ||
		old.RuntimeEpoch != c.RuntimeEpoch || old.SourceTreeOID != c.SourceTreeOID || old.BranchRef != c.BranchRef ||
		old.ManifestDigest != c.ManifestDigest || old.SourceCheckpointSeq != c.SourceCheckpointSeq || !sameDeliveryLineCounts(old.TextLines, c.TextLines) ||
		old.ReadySeq != 0 && old.ReadySeq != c.ReadySeq ||
		!validMergeTransition(old.State, c.State) || !validMergePinChange(old, c) {
		return ErrBotConflict
	}
	// A new plain candidate is ready at its source checkpoint, whose copy,
	// revision and epoch were verified above. Checkpoint events are copy-scoped
	// and do not carry a task ID. Other readiness anchors remain task-scoped.
	plainCheckpointReady := old.Version == 0 && c.State == "queued" && c.TargetRef == "" && c.RuntimeEpoch > 0 && c.ReadySeq == c.SourceCheckpointSeq
	if c.ReadySeq != 0 && old.ReadySeq == 0 && !plainCheckpointReady {
		var own bool
		if err := w.tx.QueryRowContext(w.ctx, `SELECT EXISTS(SELECT 1 FROM events WHERE seq=? AND task_id=?)`, c.ReadySeq, c.TaskID).
			Scan(&own); err != nil || !own {
			return errOrConflict(err)
		}
	}
	if err := w.checkMergeDependencies(c); err != nil {
		return err
	}
	if c.State == "blocked" && c.BlockedCode == "review_failed" && c.ReviewSeq != 0 &&
		(old.State != c.State || old.BlockedCode != c.BlockedCode || c.ReviewSeq != old.ReviewSeq) {
		// The actionable failure must come from an actual independent verdict
		// on this candidate during this reviewing generation, not an error
		// in preflight, verification, authorization, or receipt persistence.
		var failed bool
		if err := w.tx.QueryRowContext(w.ctx, `SELECT EXISTS(SELECT 1 FROM events WHERE seq=? AND seq>? AND task_id=? AND type=? AND actor=?
 AND json_extract(payload,'$.candidate.ProjectID')=? AND json_extract(payload,'$.candidate.TaskID')=?
 AND json_extract(payload,'$.candidate.Revision')=? AND json_extract(payload,'$.candidate.TargetRef')=?
 AND json_extract(payload,'$.candidate.CandidateOID')=? AND json_extract(payload,'$.candidate.ManifestDigest')=?
 AND json_extract(payload,'$.hard_gate_ok')=1 AND json_extract(payload,'$.verified')=1
 AND json_extract(payload,'$.pass')=0 AND json_extract(payload,'$.independent_ok')=0)`,
			c.ReviewSeq, old.Version, c.TaskID, event.TaskReviewed, event.ActorSupervisor,
			c.ProjectID, c.TaskID, c.Revision, c.TargetRef, c.CandidateOID, c.ManifestDigest).Scan(&failed); err != nil || !failed || old.State != "reviewing" {
			return errOrConflict(err)
		}
	}
	if c.TargetRef == "" && c.ManualReviewAfter > 0 && old.State == "reviewing" && c.State == "blocked" && c.BlockedCode == mergeReviewRequired && c.ReviewSeq > 0 {
		// Publish only the new passing verdict and only while its policy is live.
		var current bool
		if err := w.tx.QueryRowContext(w.ctx, `SELECT EXISTS(SELECT 1 FROM auto_work a JOIN bots b ON b.id=a.bot_id
 JOIN events e ON e.task_id=a.id WHERE a.id=? AND a.state='done' AND trim(a.verify)='' AND b.archived_at=0 AND b.perm_version=?
 AND e.seq=? AND e.seq>? AND e.type=? AND e.actor=? AND json_extract(e.payload,'$.pass')=1
 AND json_extract(e.payload,'$.policy_version')=b.perm_version AND json_extract(e.payload,'$.candidate.ManifestDigest')=? )`,
			c.TaskID, c.PolicyVersion, c.ReviewSeq, old.Version, event.TaskReviewed, event.ActorSupervisor, c.ManifestDigest).Scan(&current); err != nil {
			return err
		}
		if !current {
			return ErrPlainRefreshPolicyChanged
		}
		owner, err := w.agentWorkOwner(c.TaskID)
		if err != nil {
			return err
		}
		var bound bool
		if err := w.tx.QueryRowContext(w.ctx, `SELECT EXISTS(SELECT 1 FROM auto_work_grants WHERE project_id=? AND epoch=?)`, c.ProjectID, owner.DirectoryEpoch).Scan(&bound); err != nil {
			return err
		}
		if !owner.Active || !bound || copy.State != "retained" || copy.DirectoryEpoch != owner.DirectoryEpoch || copy.RuntimeEpoch != c.RuntimeEpoch || copy.CandidateRev != c.Revision {
			return ErrPlainRefreshPolicyChanged
		}
		if err := w.checkAgentDelegation(owner.DelegationID, owner.BotID, c.ProjectID, ev.TS); err != nil {
			if errors.Is(err, ErrBotConflict) || errors.Is(err, ErrNotFound) {
				return ErrPlainRefreshPolicyChanged
			}
			return err
		}
	}
	if c.State == "apply_intended" {
		if c.ManualReviewAfter > 0 {
			intent, err := w.LatestManualMergeIntent(c.TaskID, c.Revision)
			if err != nil {
				return errOrConflictUnlessDB(err)
			}
			if intent.Version <= c.ManualReviewAfter {
				return ErrBotConflict
			}
		}
		if c.TargetRef == "HEAD" || c.ReadySeq == 0 || c.ReviewSeq == 0 || c.PolicyVersion == 0 || c.TargetRef != "" && (!agentKey(c.ExpectedTargetOID) || !agentKey(c.ExpectedResultOID)) ||
			c.RuntimeEpoch > 0 && (c.RuntimeEpoch != copy.RuntimeEpoch || c.TargetRef != "" && !agentKey(c.CandidateTreeOID)) {
			return ErrBotConflict
		}
		var own bool
		// The queue's trusted review binds the prospective diff to the
		// target/result below. Do not accept a predecessor's review, a
		// report, or a review from an earlier attempt as the journal anchor.
		if err := w.tx.QueryRowContext(w.ctx, `SELECT EXISTS(SELECT 1 FROM events WHERE seq=? AND seq>? AND task_id=? AND type=?)`,
			c.ReviewSeq, old.Version, c.TaskID, event.TaskReviewed).Scan(&own); err != nil || !own {
			return errOrConflict(err)
		}
		owner, err := w.agentWorkOwner(c.TaskID)
		if err != nil {
			return err
		}
		if !owner.p3() || !owner.Active || owner.DirectoryEpoch != copy.DirectoryEpoch {
			return ErrBotConflict
		}
		if err := w.checkAgentDelegation(owner.DelegationID, owner.BotID, owner.ProjectID, ev.TS); err != nil {
			return err
		}
	}
	if agentOneOf(old.State, "apply_intended", "uncertain", "branch_intended") {
		if c.State == "uncertain" || c.State == "merged" {
			if old.ExpectedTargetOID != c.ExpectedTargetOID || old.ExpectedResultOID != c.ExpectedResultOID || old.ReviewSeq != c.ReviewSeq ||
				old.PolicyVersion != c.PolicyVersion || !slices.Equal(old.Dependencies, c.Dependencies) {
				return ErrBotConflict
			}
		}
		if c.State != "uncertain" {
			proof, err := w.mergePublicationFor(old)
			if err != nil {
				return errOrConflictUnlessDB(err)
			}
			cleared := old.State == "apply_intended" && c.State == "blocked" && !hasApprovalPins(c) && hasApprovalPins(old)
			if cleared && proof.Outcome != "unchanged" ||
				c.State == "merged" && proof.Outcome != "applied" || old.State == "branch_intended" && c.State == "queued" && proof.Outcome != "applied" ||
				old.State != "branch_intended" && c.State != "merged" && !agentOneOf(proof.Outcome, "unchanged", "conflict") {
				return ErrBotConflict
			}
		}
	}
	c.Version = ev.Seq
	if err := w.agentExec(`INSERT INTO bot_merge_entries(task_id,candidate_rev,project_id,copy_id,physical_key,record) VALUES(?,?,?,?,?,?)
 ON CONFLICT(task_id,candidate_rev) DO UPDATE SET record=excluded.record`, c.TaskID, c.Revision, c.ProjectID, c.CopyID, copy.PhysicalKey, agentRecordJSON(c)); err != nil {
		return err
	}
	owner, err := w.agentWorkOwner(c.TaskID)
	if err != nil {
		return err
	}
	if agentOneOf(c.State, "merged", "rejected", "superseded") {
		if err := w.closeMergeTodo(ev, c.TaskID, owner.BotID); err != nil {
			return err
		}
	}
	return w.agentTeamChanged(ev, owner.BotID, c.TaskID, "", "merge")
}

func errOrConflictUnlessDB(err error) error {
	if errors.Is(err, ErrNotFound) {
		return ErrBotConflict
	}
	return err
}

const mergeReviewRequired = "review_required"

func sameDeliveryLineCounts(a, b *DeliveryLineCounts) bool {
	return a == nil && b == nil || a != nil && b != nil && *a == *b
}

func hasApprovalPins(c MergeCandidate) bool {
	return c.CandidateTreeOID != "" || c.ExpectedTargetOID != ""
}

func validMergePinChange(old, c MergeCandidate) bool {
	if c.RuntimeEpoch == 0 {
		return c.CandidateTreeOID == old.CandidateTreeOID
	}
	if c.BlockedCode == "target_moved" && hasApprovalPins(c) {
		return false
	}
	switch {
	case c.State == "apply_intended":
		return true // Validated against the new review below the transition check.
	case old.State == "reviewing" && c.State == "blocked":
		// Before an apply intent, only a trusted needs_review preflight may
		// publish a fresh pair for user approval. No result commit is pinned yet.
		return !hasApprovalPins(c) || c.BlockedCode == mergeReviewRequired && c.TargetRef != "HEAD" &&
			agentKey(c.CandidateTreeOID) && agentKey(c.ExpectedTargetOID) && c.ExpectedResultOID == ""
	case c.State == "conflict" && !agentOneOf(old.State, "apply_intended", "uncertain"):
		return !hasApprovalPins(c)
	case c.State == "queued":
		// Retain an already displayed tree or drop it, but never change it here.
		return (c.CandidateTreeOID == "" || c.CandidateTreeOID == old.CandidateTreeOID) &&
			(c.ExpectedTargetOID == "" || c.ExpectedTargetOID == old.ExpectedTargetOID)
	case old.State == "apply_intended" && c.State == "blocked":
		if !hasApprovalPins(c) {
			return true // Requires unchanged evidence for the exact apply intent.
		}
	}
	return c.CandidateTreeOID == old.CandidateTreeOID && c.ExpectedTargetOID == old.ExpectedTargetOID
}

func validMergeTransition(old, next string) bool {
	switch old {
	case "branch_intended":
		return agentOneOf(next, "queued", "blocked")
	case "queued":
		return agentOneOf(next, "queued", "reviewing", "blocked", "superseded", "rejected")
	case "reviewing":
		return agentOneOf(next, "apply_intended", "queued", "blocked", "conflict")
	case "apply_intended", "uncertain":
		return agentOneOf(next, "uncertain", "merged", "queued", "blocked", "conflict")
	case "blocked", "conflict":
		return agentOneOf(next, "queued", "blocked", "conflict", "rejected", "superseded")
	}
	return false
}

func (w *Writer) checkMergeDependencies(c MergeCandidate) error {
	seen := make(map[string]bool, len(c.Dependencies))
	for _, dep := range c.Dependencies {
		if dep.TaskID == c.TaskID || seen[dep.TaskID] || !agentOneOf(dep.Needs, "artifact_ready", "merged_base") {
			return ErrBotConflict
		}
		seen[dep.TaskID] = true
		a, err := w.agentWorkOwner(dep.TaskID)
		if err != nil {
			return err
		}
		if a.ProjectID != c.ProjectID || dep.Needs == "merged_base" && !a.p3() {
			return ErrBotConflict
		}
		var cycle bool
		err = w.tx.QueryRowContext(w.ctx, `WITH RECURSIVE descendants(id) AS (
 SELECT ? UNION SELECT json_extract(j.value,'$.TaskID') FROM descendants d
 JOIN bot_merge_entries m ON m.task_id=d.id AND m.candidate_rev=(SELECT MAX(candidate_rev) FROM bot_merge_entries WHERE task_id=d.id)
 JOIN json_each(m.record,'$.Dependencies') j WHERE j.type='object') SELECT EXISTS(SELECT 1 FROM descendants WHERE id=?)`, dep.TaskID, c.TaskID).Scan(&cycle)
		if err != nil || cycle {
			return errOrConflict(err)
		}
		if c.State == "apply_intended" {
			if ready, err := mergeDependencyReady(w.ctx, w.tx, dep); err != nil || !ready {
				return errOrConflict(err)
			}
		}
	}
	return nil
}

func mergeDependencyReady(ctx context.Context, q botQuerier, dep MergeDependency) (bool, error) {
	var ready bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM bot_merge_entries m WHERE task_id=?
 AND candidate_rev=(SELECT MAX(candidate_rev) FROM bot_merge_entries WHERE task_id=m.task_id)
 AND CASE WHEN ?='merged_base' THEN state='merged' ELSE ready_seq>0 END)
 OR (?='artifact_ready' AND EXISTS(SELECT 1 FROM auto_work WHERE id=? AND execution_protocol='' AND state='done'))`,
		dep.TaskID, dep.Needs, dep.Needs, dep.TaskID).Scan(&ready)
	return ready, err
}

func (w *Writer) mergePublicationFor(c MergeCandidate) (PublishEvidence, error) {
	seq, err := w.mergeIntentSeq(c)
	if err != nil {
		return PublishEvidence{}, err
	}
	return w.MergePublishEvidence(c.TaskID, c.Revision, seq)
}

func (w *Writer) mergeIntentSeq(c MergeCandidate) (int64, error) {
	if c.State != "uncertain" {
		return c.Version, nil
	}
	var seq int64
	err := w.tx.QueryRowContext(w.ctx, `SELECT seq FROM events WHERE type=? AND task_id=? AND seq<?
 AND json_extract(payload,'$.value.Revision')=? AND json_extract(payload,'$.value.State')='apply_intended' ORDER BY seq DESC LIMIT 1`,
		event.BotAgentMergePut, c.TaskID, c.Version, c.Revision).Scan(&seq)
	return seq, botNotFound(err)
}

func (w *Writer) RecordPublishEvidence(p PublishEvidence) error {
	if !w.botAgents {
		return ErrBotAgentsDisabled
	}
	old, err := w.MergePublishEvidence(p.TaskID, p.CandidateRev, p.IntentSeq)
	if err == nil && old == p {
		return nil
	}
	if err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	_, err = w.appendAgentFact(event.BotAgentPublishSeen, p.TaskID, p.ObservedAt, p)
	return err
}

func projectPublishEvidence(w *Writer, ev event.Event, p PublishEvidence) error {
	if p.TaskID != ev.TaskID || !agentKey(p.EvidenceID) || p.ObservedAt <= 0 || !agentOneOf(p.Outcome, "applied", "unchanged", "conflict", "uncertain") {
		return ErrBotConflict
	}
	c, err := w.MergeCandidate(p.TaskID, p.CandidateRev)
	if err != nil {
		return err
	}
	seq, err := w.mergeIntentSeq(c)
	if err != nil {
		return err
	}
	if p.IntentSeq != seq || p.ManifestDigest != c.ManifestDigest || p.ExpectedTargetOID != c.ExpectedTargetOID || p.RuntimeEpoch != c.RuntimeEpoch {
		return ErrBotConflict
	}
	switch {
	case c.State == "branch_intended" && p.Kind == "branch":
		if p.Outcome == "applied" && (p.ObservedResultOID != c.CandidateOID || c.RuntimeEpoch > 0 && p.ObservedResultTreeOID != c.SourceTreeOID) {
			return ErrBotConflict
		}
	case agentOneOf(c.State, "apply_intended", "uncertain") && (c.TargetRef != "" && p.Kind == "merge" || c.TargetRef == "" && p.Kind == "plain_apply"):
		if p.Outcome == "applied" && (p.ObservedResultOID != c.ExpectedResultOID || p.ObservedResultTreeOID != "" && p.ObservedResultTreeOID != c.CandidateTreeOID ||
			c.RuntimeEpoch > 0 && p.Kind == "merge" && p.ObservedResultTreeOID != c.CandidateTreeOID) {
			return ErrBotConflict
		}
	default:
		return ErrBotConflict
	}
	old, err := w.MergePublishEvidence(p.TaskID, p.CandidateRev, p.IntentSeq)
	if err == nil && (old.Outcome != "uncertain" || p.Outcome == "uncertain" || p.EvidenceID == old.EvidenceID || p.ObservedAt < old.ObservedAt) {
		return ErrBotConflict
	}
	if err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	return w.agentExec(`INSERT INTO bot_merge_publications(task_id,candidate_rev,intent_seq,evidence_id,record) VALUES(?,?,?,?,?)
 ON CONFLICT(task_id,candidate_rev,intent_seq) DO UPDATE SET evidence_id=excluded.evidence_id,record=excluded.record`,
		p.TaskID, p.CandidateRev, p.IntentSeq, p.EvidenceID, agentRecordJSON(p))
}

type scopeWarningRecord struct {
	ScopeWarning
	PathDigest string `json:"path_digest,omitempty"`
}

var scopeWarningDigest = regexp.MustCompile(`^[0-9a-f]{64}$`)

func (x *ScopeWarning) fillPathTotal() {
	if x.PathTotal == 0 {
		x.PathTotal = x.PathCount
	}
	if x.PathCount == 0 {
		x.PathCount = x.PathTotal
	}
}

func (s *Store) ScopeWarnings(ctx context.Context, projectID string, activeOnly bool, limit int) ([]ScopeWarning, error) {
	records, err := agentRecords[scopeWarningRecord](ctx, s.db, `SELECT record FROM bot_scope_warnings WHERE project_id=? AND (NOT ? OR active=1)
 ORDER BY id LIMIT ?`, projectID, activeOnly, agentLimit(limit))
	if err != nil {
		return nil, err
	}
	out := make([]ScopeWarning, 0, len(records))
	for _, record := range records {
		warning := record.ScopeWarning
		warning.PathDigest = record.PathDigest
		warning.fillPathTotal() // Records written before PathTotal only have PathCount.
		out = append(out, warning)
	}
	return out, nil
}

func (w *Writer) PutScopeWarning(warning ScopeWarning, expectedVersion int64) error {
	record := scopeWarningRecord{ScopeWarning: warning, PathDigest: warning.PathDigest}
	_, err := w.appendAgentFact(event.BotAgentWarningPut, warning.TaskLo, 0, agentChange[scopeWarningRecord]{record, expectedVersion})
	return err
}

func projectScopeWarning(w *Writer, ev event.Event, p agentChange[scopeWarningRecord]) error {
	x := p.Value
	x.ScopeWarning.fillPathTotal()
	if !agentKey(x.ID) || x.TaskLo != ev.TaskID || x.TaskLo > x.TaskHi || x.PathTotal != x.PathCount || x.PathTotal < len(x.Paths) || !agentPaths(x.Paths, 100) ||
		x.PathDigest != "" && !scopeWarningDigest.MatchString(x.PathDigest) ||
		!agentOneOf(x.Kind, "declared_overlap", "observed_overlap", "merge_conflict") || x.TaskLo == x.TaskHi && x.Kind != "merge_conflict" {
		return ErrBotConflict
	}
	old, err := agentRecord[scopeWarningRecord](w.ctx, w.tx, `SELECT record FROM bot_scope_warnings WHERE id=?`, x.ID)
	if err := agentVersion(p.ExpectedVersion, old.Version, err); err != nil {
		return err
	}
	if old.Version == 0 && !x.Active || old.Version != 0 && (old.ProjectID != x.ProjectID || old.TaskLo != x.TaskLo || old.TaskHi != x.TaskHi || old.Kind != x.Kind) {
		return ErrBotConflict
	}
	var botID string
	for i, task := range []string{x.TaskLo, x.TaskHi} {
		owner, err := w.agentWorkOwner(task)
		if err != nil {
			return err
		}
		if !owner.p3() || owner.ProjectID != x.ProjectID || botID != "" && botID != owner.BotID {
			return ErrBotConflict
		}
		botID = owner.BotID
		if seq := []int64{x.CheckpointLo, x.CheckpointHi}[i]; seq != 0 {
			var own bool
			if err := w.tx.QueryRowContext(w.ctx, `SELECT EXISTS(SELECT 1 FROM bot_agent_checkpoints p JOIN bot_agent_copies c ON c.id=p.copy_id WHERE p.seq=? AND c.task_id=?)`,
				seq, task).Scan(&own); err != nil || !own {
				return errOrConflict(err)
			}
		}
	}
	if x.AnchorMessage != "" {
		var own bool
		if err := w.tx.QueryRowContext(w.ctx, `SELECT EXISTS(SELECT 1 FROM bot_messages b JOIN conversations c ON c.id=b.conversation_id
 WHERE b.id=? AND c.bot_id=? AND (c.kind<>'agent' OR c.subject_id IN (?,?)))`, x.AnchorMessage, botID, x.TaskLo, x.TaskHi).Scan(&own); err != nil || !own {
			return errOrConflict(err)
		}
	}
	x.Version = ev.Seq
	if err := w.agentExec(`INSERT INTO bot_scope_warnings(id,project_id,task_lo,task_hi,kind,record) VALUES(?,?,?,?,?,?)
 ON CONFLICT(id) DO UPDATE SET record=excluded.record`, x.ID, x.ProjectID, x.TaskLo, x.TaskHi, x.Kind, agentRecordJSON(x)); err != nil {
		return err
	}
	action := "upsert"
	if !x.Active {
		action = "resolve"
	}
	return w.queueBotPublic(event.BotWorkWarningChanged, "", ev.TS, event.BotWorkWarningChangedPayload{
		BotID: botID, ProjectID: x.ProjectID, WarningID: x.ID, Revision: x.Version, Action: action,
	})
}
