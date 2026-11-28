package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
)

// MergeReviewVerdict is evidence, not authority. The caller separately checks
// the candidate's queue state, current policy and owner authorization.
type MergeReviewVerdict struct {
	Passed, Rejected, Retryable bool
	Reason                      string
}

// ReadMergeReview reads the latest supervisor review of this candidate's
// artifact. A pass also has to match the displayed target and prospective
// Git tree, the published review sequence, and the policy it was reviewed under.
// before limits historical notices to evidence available when they were written.
func ReadMergeReview(ctx context.Context, q conflictReader, c MergeCandidate, before int64) (out MergeReviewVerdict, err error) {
	var seq, policy int64
	var target, tree, result string
	var hard, verified, independent, pass, required int
	err = q.QueryRowContext(ctx, `SELECT seq,COALESCE(json_extract(payload,'$.policy_version'),0),
 COALESCE(json_extract(payload,'$.candidate.TargetOID'),''),COALESCE(json_extract(payload,'$.candidate.CandidateTreeOID'),''),
 COALESCE(json_extract(payload,'$.result_oid'),''),COALESCE(json_extract(payload,'$.hard_gate_ok'),-1),
 COALESCE(json_extract(payload,'$.verified'),-1),COALESCE(json_extract(payload,'$.independent_ok'),-1),
 COALESCE(json_extract(payload,'$.pass'),-1),COALESCE(json_extract(payload,'$.require_independent'),0),COALESCE(json_extract(payload,'$.reason'),'')
 FROM events WHERE task_id=? AND type=? AND actor=? AND (?=0 OR seq<?)
 AND json_extract(payload,'$.candidate.TaskID')=? AND json_extract(payload,'$.candidate.ProjectID')=?
 AND json_extract(payload,'$.candidate.Revision')=? AND json_extract(payload,'$.candidate.ManifestDigest')=?
 AND json_extract(payload,'$.candidate.TargetRef')=? AND COALESCE(json_extract(payload,'$.candidate.CandidateOID'),'')=?
 ORDER BY seq DESC LIMIT 1`, c.TaskID, event.TaskReviewed, event.ActorSupervisor, before, before,
		c.TaskID, c.ProjectID, c.Revision, c.ManifestDigest, c.TargetRef, c.CandidateOID).
		Scan(&seq, &policy, &target, &tree, &result, &hard, &verified, &independent, &pass, &required, &out.Reason)
	if errors.Is(err, sql.ErrNoRows) {
		return MergeReviewVerdict{}, nil
	}
	if err != nil {
		return MergeReviewVerdict{}, err
	}
	if hard != 1 || verified != 1 || seq < c.ReviewSeq || policy <= 0 {
		return MergeReviewVerdict{}, nil
	}
	pinsMatch := c.ExpectedTargetOID == target && c.CandidateTreeOID == tree && (c.ExpectedResultOID == "" || c.ExpectedResultOID == result)
	if c.TargetRef != "" {
		pinsMatch = pinsMatch && target != "" && tree != "" && c.CandidateOID != ""
	}
	out.Passed = seq == c.ReviewSeq && policy == c.PolicyVersion && pinsMatch && independent == 1 && pass == 1
	out.Rejected = independent == 0 && pass == 0 && (pinsMatch || c.TargetRef != "" && target != "" && tree != "" && !hasApprovalPins(c))
	out.Retryable = out.Rejected && seq == c.ReviewSeq && required == 1
	return out, nil
}

// MergeReviewAtNotice validates a historical approval without using the live
// task state or changing immutable messages. The queue entry as of that notice
// supplies the displayed pins, even if the task subsequently merged or retried.
func MergeReviewAtNotice(ctx context.Context, q conflictReader, taskID string, before int64) (MergeReviewVerdict, error) {
	var raw []byte
	err := q.QueryRowContext(ctx, `SELECT json_extract(payload,'$.value') FROM events WHERE task_id=? AND type=? AND seq<?
 ORDER BY seq DESC LIMIT 1`, taskID, event.BotAgentMergePut, before).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return MergeReviewVerdict{}, nil
	}
	if err != nil {
		return MergeReviewVerdict{}, err
	}
	var c MergeCandidate
	if err := json.Unmarshal(raw, &c); err != nil {
		return MergeReviewVerdict{}, err
	}
	if c.State != "blocked" || c.BlockedCode != mergeReviewRequired || c.ReviewSeq <= 0 {
		return MergeReviewVerdict{}, nil
	}
	return ReadMergeReview(ctx, q, c, before)
}
