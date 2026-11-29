package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
)

type deliveryAction struct {
	Refresh      *PlainReviewRefresh `json:"review_refresh,omitempty"`
	CandidateOID string              `json:"candidate_oid,omitempty"`
	Action       string              `json:"action"`
	Revision     int64               `json:"candidate_rev"`
	Version      int64               `json:"candidate_version"`
	Followup     string              `json:"followup_task_id,omitempty"`
	Target       string              `json:"handoff_target_oid,omitempty"`
}

type ConflictFollowup struct {
	Original, TaskID, TargetOID string
	Revision, Version, Seq      int64
}

type conflictReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// ReadConflictFollowup returns the durable owner instruction in either direction.
func ReadConflictFollowup(ctx context.Context, q conflictReader, taskID string, byOriginal bool) (out ConflictFollowup, err error) {
	key := `json_extract(payload,'$.followup_task_id')`
	if byOriginal {
		key = `task_id`
	}
	err = q.QueryRowContext(ctx, `SELECT task_id,json_extract(payload,'$.followup_task_id'),
 json_extract(payload,'$.candidate_rev'),json_extract(payload,'$.candidate_version'),seq,
 COALESCE(json_extract(payload,'$.handoff_target_oid'),'') FROM events
 WHERE type='bot.agent.merge.owner_action' AND actor='user' AND json_extract(payload,'$.action')='resolve_conflict'
 AND `+key+`=? ORDER BY seq DESC LIMIT 1`, taskID).Scan(&out.Original, &out.TaskID, &out.Revision, &out.Version, &out.Seq, &out.TargetOID)
	return out, botNotFound(err)
}

// ConflictSourceDelegation is the original leaf that continues to cap a copied grant.
func (w *Writer) ConflictSourceDelegation(taskID string) (link ConflictFollowup, d BotDelegation, err error) {
	link, err = ReadConflictFollowup(w.ctx, w.tx, taskID, false)
	if err != nil {
		return
	}
	owner, err := w.agentWorkOwner(link.Original)
	if err != nil {
		return link, d, errOrConflictUnlessDB(err)
	}
	if !owner.p3() || !owner.Active || owner.State != "done" {
		return link, d, ErrBotConflict
	}
	d, err = w.BotDelegation(owner.DelegationID)
	return link, d, errOrConflictUnlessDB(err)
}

func (w *Writer) LinkConflictFollowup(c MergeCandidate, taskID, targetOID string) (int64, error) {
	if !agentKey(targetOID) {
		return 0, ErrBotConflict
	}
	ev := event.New(event.BotAgentDeliveryAction, event.ActorUser, "", deliveryAction{Action: "resolve_conflict", Revision: c.Revision, Version: c.Version, Followup: taskID, Target: targetOID})
	ev.TaskID = c.TaskID
	saved, err := w.Append(ev)
	return saved.Seq, err
}

// ApplyDeliveryAction records a fresh owner's decision about an open todo.
// No action here runs Git or grants write-back authority.
func (w *Writer) ApplyDeliveryAction(taskID, action string, revision int64) (int64, error) {
	c, err := agentRecord[MergeCandidate](w.ctx, w.tx, `SELECT record FROM bot_merge_entries WHERE task_id=? ORDER BY candidate_rev DESC LIMIT 1`, taskID)
	if err != nil {
		return 0, err
	}
	if revision != c.Revision || action == "retry_review" {
		return 0, ErrBotConflict
	}
	ev := event.New(event.BotAgentDeliveryAction, event.ActorUser, "", deliveryAction{Action: action, Revision: revision, Version: c.Version})
	ev.TaskID = taskID
	written, err := w.Append(ev)
	return written.Seq, err
}

// RetryDeliveryReview uses the generation the owner actually saw, not the
// latest version at request time. Reusing an old pin cannot consume a new failure.
func (w *Writer) RetryDeliveryReview(taskID string, revision int64, oid string, generation int64) (int64, error) {
	ev := event.New(event.BotAgentDeliveryAction, event.ActorUser, "", deliveryAction{Action: "retry_review", Revision: revision, Version: generation, CandidateOID: oid})
	ev.TaskID = taskID
	written, err := w.Append(ev)
	return written.Seq, err
}

// PlainReviewRefresh pins a policy-invalidated approval preview, not authority.
type PlainReviewRefresh struct {
	Revision       int64  `json:"candidate_rev"`
	ManifestDigest string `json:"manifest_digest"`
	Generation     string `json:"invalidation_generation"`
}

var (
	ErrPlainRefreshUnproven      = errors.New("plain review verification unproven")
	ErrPlainRefreshPolicyChanged = errors.New("plain review policy changed before publication")
	ErrPlainRefreshDenied        = errors.New("plain review authorization unavailable")
)

func PlainReviewRefreshPin(c MergeCandidate, policy int64) *PlainReviewRefresh {
	if c.TargetRef != "" || c.State != "blocked" || c.BlockedCode != mergeReviewRequired ||
		c.RuntimeEpoch <= 0 || c.ReadySeq <= 0 || c.ReviewSeq <= 0 || c.PolicyVersion <= 0 || policy <= c.PolicyVersion ||
		len(c.ManifestDigest) != 64 || !validManualMergeCandidate(c) {
		return nil
	}
	if _, err := hex.DecodeString(c.ManifestDigest); err != nil {
		return nil
	}
	sum := sha256.Sum256([]byte(fmt.Sprintf("sous.plain-review-refresh.v1\x00%q/%q/%q/%q/%d/%d/%d/%d/%d/%d",
		c.ProjectID, c.TaskID, c.CopyID, c.ManifestDigest, c.Revision, c.RuntimeEpoch, c.Version, c.ReviewSeq, c.PolicyVersion, policy)))
	return &PlainReviewRefresh{c.Revision, c.ManifestDigest, hex.EncodeToString(sum[:])}
}

func (w *Writer) RefreshPlainDeliveryReview(taskID string, pin PlainReviewRefresh) (int64, error) {
	c, err := w.MergeCandidate(taskID, pin.Revision)
	if err != nil {
		return 0, errOrConflictUnlessDB(err)
	}
	ev := event.New(event.BotAgentDeliveryAction, event.ActorUser, "", deliveryAction{Action: "refresh_review", Revision: pin.Revision, Version: c.Version, Refresh: &pin})
	ev.TaskID = taskID
	saved, err := w.Append(ev)
	return saved.Seq, err
}

func (w *Writer) checkPlainReviewRefresh(c MergeCandidate, owner agentWorkOwner, todo *MergeTodo, pin *PlainReviewRefresh, at int64) error {
	if pin == nil || !todo.Approval || todo.Reason != "needs_review" || todo.Code != mergeReviewRequired {
		return ErrBotConflict
	}
	var policy, latest int64
	var verify string
	var granted, warning, done bool
	err := w.tx.QueryRowContext(w.ctx, `SELECT b.perm_version,a.verify,t.status='done',
 (SELECT MAX(candidate_rev) FROM bot_merge_entries WHERE task_id=a.id),
 EXISTS(SELECT 1 FROM auto_work_grants WHERE project_id=a.project_id AND epoch=a.epoch),
 EXISTS(SELECT 1 FROM bot_scope_warnings WHERE project_id=a.project_id AND active=1 AND kind='merge_conflict' AND (task_lo=a.id OR task_hi=a.id))
 FROM auto_work a JOIN bots b ON b.id=a.bot_id AND b.kind='lead' JOIN tasks t ON t.id=a.id WHERE a.id=?`, c.TaskID).
		Scan(&policy, &verify, &done, &latest, &granted, &warning)
	if err != nil {
		return errOrConflictUnlessDB(botNotFound(err))
	}
	expected := PlainReviewRefreshPin(c, policy)
	if !done || warning || latest != c.Revision || expected == nil || *expected != *pin {
		return ErrBotConflict
	}
	copy, err := w.CopyLease(c.CopyID)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return ErrPlainRefreshDenied
		}
		return err
	}
	if !granted || copy.State != "retained" || copy.Mode != CopySerialRW || copy.TargetRef != "" || copy.PhysicalKey == "" || copy.BaseManifestDigest == "" ||
		copy.TaskID != c.TaskID || copy.ProjectID != c.ProjectID || copy.RuntimeEpoch != c.RuntimeEpoch || copy.CandidateRev != c.Revision || copy.DirectoryEpoch != owner.DirectoryEpoch {
		return ErrPlainRefreshDenied
	}
	if err := w.checkAgentDelegation(owner.DelegationID, owner.BotID, c.ProjectID, at); err != nil {
		if errors.Is(err, ErrBotConflict) || errors.Is(err, ErrNotFound) {
			return ErrPlainRefreshDenied
		}
		return err
	}
	reviewed, err := PlainReviewRefreshEvidence(w.ctx, w.tx, c)
	if err != nil {
		return err
	}
	if !reviewed {
		return ErrBotConflict
	}
	if strings.TrimSpace(verify) != "" {
		return ErrPlainRefreshUnproven
	}
	return nil
}

// PlainReviewRefreshEvidence checks that the old preview used a trusted
// review of this exact manifest, not merely a nonzero review sequence.
func PlainReviewRefreshEvidence(ctx context.Context, q *sql.Tx, c MergeCandidate) (bool, error) {
	var reviewed bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM events WHERE seq=? AND type=? AND actor=? AND task_id=?
 AND json_extract(payload,'$.candidate.TaskID')=? AND json_extract(payload,'$.candidate.ProjectID')=?
 AND json_extract(payload,'$.candidate.Revision')=? AND json_extract(payload,'$.candidate.ManifestDigest')=?
 AND json_extract(payload,'$.candidate.TargetRef')='' AND json_extract(payload,'$.policy_version')=?
 AND json_extract(payload,'$.hard_gate_ok')=1 AND json_extract(payload,'$.verified')=1)`,
		c.ReviewSeq, event.TaskReviewed, event.ActorSupervisor, c.TaskID, c.TaskID, c.ProjectID, c.Revision, c.ManifestDigest, c.PolicyVersion).Scan(&reviewed)
	return reviewed, err
}

// PlainReviewRefreshPending distinguishes an owner-requested refresh from
// normal delivery and the later, separately authorized manual merge.
func PlainReviewRefreshPending(ctx context.Context, tx *sql.Tx, c MergeCandidate) (string, error) {
	if c.TargetRef != "" || c.ManualReviewAfter <= 0 || !agentOneOf(c.State, "queued", "reviewing") {
		return "", nil
	}
	var pending bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM events e
 WHERE e.seq=? AND e.task_id=? AND e.type=? AND e.actor=? AND json_extract(e.payload,'$.action')='refresh_review'
 AND json_extract(e.payload,'$.review_refresh.candidate_rev')=? AND json_extract(e.payload,'$.review_refresh.manifest_digest')=?
 AND NOT EXISTS(SELECT 1 FROM bot_merge_manual_intents i WHERE i.task_id=e.task_id AND i.candidate_rev=?
 AND json_extract(i.record,'$.Version')>e.seq))`, c.ManualReviewAfter, c.TaskID, event.BotAgentDeliveryAction, event.ActorUser, c.Revision, c.ManifestDigest, c.Revision).Scan(&pending)
	if err != nil || !pending {
		return "", err
	}
	return c.State, nil
}

// Called only after verified publication has projected the resolution as merged.
func (w *Writer) supersedeResolvedConflicts(merged MergeCandidate) error {
	for task := merged.TaskID; ; {
		link, err := ReadConflictFollowup(w.ctx, w.tx, task, false)
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		c, err := w.MergeCandidate(link.Original, link.Revision)
		if err != nil || c.State != "conflict" || c.Version != link.Version || c.ProjectID != merged.ProjectID || c.TargetRef != merged.TargetRef {
			return errOrConflict(err)
		}
		c.State = "superseded"
		if err := w.PutMergeCandidate(c, c.Version); err != nil {
			return err
		}
		task = c.TaskID
	}
}

func projectDeliveryAction(w *Writer, ev event.Event, a deliveryAction) error {
	c, err := w.MergeCandidate(ev.TaskID, a.Revision)
	if a.Action == "retry_review" && errors.Is(err, ErrNotFound) {
		return ErrBotConflict
	}
	if err != nil || c.Version != a.Version || !agentOneOf(c.State, "blocked", "conflict") || c.RuntimeEpoch <= 0 {
		return errOrConflict(err)
	}
	if err := w.CheckDeliveryUnfrozen(c.TaskID, c.Revision); err != nil {
		return err
	}
	owner, err := w.agentWorkOwner(c.TaskID)
	if err != nil || !owner.p3() || !owner.Active || owner.State != "done" || owner.ProjectID != c.ProjectID {
		if a.Action == "refresh_review" && (err == nil || errors.Is(err, ErrNotFound)) {
			return ErrPlainRefreshDenied
		}
		return errOrConflict(err)
	}
	var flags string
	err = botNotFound(w.tx.QueryRowContext(w.ctx, `SELECT m.flags FROM bot_todos t
 JOIN conversations v ON v.id=t.conversation_id AND v.bot_id=? AND v.archived_at=0
 JOIN conversation_members u ON u.conversation_id=v.id AND u.participant='user'
 JOIN bot_messages m ON m.id=t.message_id AND m.sender='system' AND m.origin='system'
 WHERE t.kind='blocked_change' AND t.source_id=? AND t.closed_at=0`, owner.BotID, c.TaskID).Scan(&flags))
	if err != nil {
		return errOrConflictUnlessDB(err)
	}
	todo := MergeTodoFromNotice(flags)
	if todo == nil || todo.TaskID != c.TaskID || todo.Revision != c.Revision {
		return ErrBotConflict
	}
	if a.CandidateOID != "" && a.Action != "retry_review" || a.Refresh != nil && a.Action != "refresh_review" {
		return ErrBotConflict
	}
	if (a.Followup != "" || a.Target != "") && a.Action != "resolve_conflict" || a.Target != "" && !agentKey(a.Target) {
		return ErrBotConflict
	}
	switch a.Action {
	case "resolve_conflict":
		if c.State != "conflict" || todo.Reason != "conflict" || c.ReadySeq == 0 || !strings.HasPrefix(c.TargetRef, "refs/heads/") || a.Followup == c.TaskID {
			return ErrBotConflict
		}
		var valid bool
		err := w.tx.QueryRowContext(w.ctx, `SELECT EXISTS(SELECT 1 FROM auto_work a JOIN bot_delegations d ON d.id=a.delegation_id
 JOIN bot_delegations parent ON parent.id=? WHERE a.id=? AND a.project_id=? AND a.bot_id=? AND a.epoch=?
 AND a.state='queued' AND a.execution_protocol=? AND a.first_seq=? AND a.kind='dev'
 AND d.assignee=parent.assignee AND d.scope=parent.scope AND d.source_seq=parent.source_seq AND d.expires_at<=parent.expires_at
 AND COALESCE(d.parent_id,'')=COALESCE(parent.parent_id,'')
 AND NOT EXISTS(SELECT 1 FROM bot_merge_entries newer WHERE newer.task_id=? AND newer.candidate_rev>?))`,
			owner.DelegationID, a.Followup, owner.ProjectID, owner.BotID, owner.DirectoryEpoch, BotAgentWorkProtocol, c.Version, c.TaskID, c.Revision).Scan(&valid)
		if err != nil || !valid {
			return errOrConflict(err)
		}
		return w.closeMergeTodo(ev, c.TaskID, owner.BotID)
	case "discard":
		c.State = "rejected"
	case "refresh_review":
		if err := w.checkPlainReviewRefresh(c, owner, todo, a.Refresh, ev.TS); err != nil {
			return err
		}
		c.State, c.ManualReviewAfter = "queued", ev.Seq
		c.ReviewSeq, c.PolicyVersion = 0, 0
	case "requeue", "retry_review":
		if c.State != "blocked" || !strings.HasPrefix(c.TargetRef, "refs/heads/") || c.ReadySeq == 0 {
			return ErrBotConflict
		}
		if a.Action == "retry_review" {
			if !retryableReviewCandidate(c) || todo.Reason != "review_failed" ||
				todo.CandidateOID != c.CandidateOID || a.CandidateOID != c.CandidateOID || todo.FailureGeneration != a.Version {
				return ErrBotConflict
			}
			c.RetryReviewAfter = ev.Seq
		} else if c.BlockedCode != "target_moved" || todo.Reason != "ref_moved" {
			return ErrBotConflict
		}
		copy, err := w.CopyLease(c.CopyID)
		if err != nil || copy.State != "retained" || copy.Mode != CopyIsolatedRW || copy.CandidateRev != c.Revision ||
			copy.DirectoryEpoch != owner.DirectoryEpoch || copy.RuntimeEpoch != c.RuntimeEpoch {
			return errOrConflict(err)
		}
		var active bool
		if err := w.tx.QueryRowContext(w.ctx, `SELECT EXISTS(SELECT 1 FROM auto_work_grants WHERE project_id=? AND epoch=?)`, c.ProjectID, owner.DirectoryEpoch).Scan(&active); err != nil || !active {
			return errOrConflict(err)
		}
		if err := w.checkAgentDelegation(owner.DelegationID, owner.BotID, owner.ProjectID, ev.TS); err != nil {
			if errors.Is(err, ErrNotFound) {
				return ErrBotConflict
			}
			return err
		}
		c.State, c.ManualReviewAfter = "queued", ev.Seq
		c.ExpectedTargetOID, c.ExpectedResultOID, c.CandidateTreeOID = "", "", ""
		c.ReviewSeq, c.PolicyVersion = 0, 0
	default:
		return ErrBotConflict
	}
	if err := projectMergeCandidate(w, ev, agentChange[MergeCandidate]{c, a.Version}); err != nil {
		return err
	}
	if c.State == "queued" {
		return w.closeMergeTodo(ev, c.TaskID, owner.BotID)
	}
	return nil
}
