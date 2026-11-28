package hub

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/autowork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/httpapi"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

// These read ports use the HTTP caller's snapshot; the response's last_seq
// must cover the same facts as its warnings, task and merge pin.
type agentDeliveryViews struct{}

func (agentDeliveryViews) WorkWarnings(ctx context.Context, tx *sql.Tx, botID, projectID string,
	activeOnly bool, after httpapi.WarningPosition, limit int) ([]httpapi.WorkWarningView, error) {
	rows, err := tx.QueryContext(ctx, `SELECT w.record,e.ts,l.title,h.title,COALESCE(a.id,''),COALESCE(a.conversation_id,''),COALESCE(b.id,''),COALESCE(b.conversation_id,'')
	 FROM bot_scope_warnings w JOIN events e ON e.seq=json_extract(w.record,'$.Version')
	 JOIN auto_work l ON l.id=w.task_lo AND l.bot_id=?1 AND l.project_id=w.project_id AND l.execution_protocol=?3
	 JOIN auto_work h ON h.id=w.task_hi AND h.bot_id=?1 AND h.project_id=w.project_id AND h.execution_protocol=?3
	 LEFT JOIN bot_agent_sessions a ON a.task_id=l.id AND a.bot_id=l.bot_id
	 LEFT JOIN bot_agent_sessions b ON b.task_id=h.id AND b.bot_id=h.bot_id
	 WHERE w.project_id=?2 AND (NOT ?4 OR w.active=1) AND (?5=0 OR e.ts<?5 OR e.ts=?5 AND w.id>?6)
	 ORDER BY e.ts DESC,w.id LIMIT ?7`, botID, projectID, store.BotAgentWorkProtocol, activeOnly, after.UpdatedAt, after.ID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []httpapi.WorkWarningView{}
	for rows.Next() {
		var v httpapi.WorkWarningView
		var lo, hi httpapi.WorkWarningTask
		var raw []byte
		var warning store.ScopeWarning
		if err := rows.Scan(&raw, &v.UpdatedAt, &lo.Title, &hi.Title, &lo.AgentID, &lo.ConversationID, &hi.AgentID, &hi.ConversationID); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(raw, &warning); err != nil {
			return nil, err
		}
		lo.TaskID, hi.TaskID = warning.TaskLo, warning.TaskHi
		v.ID, v.ProjectID, v.Kind = warning.ID, warning.ProjectID, warning.Kind
		v.Revision, v.AnchorMessageID = warning.Version, warning.AnchorMessage
		v.Tasks, v.Paths, v.PathCount = []httpapi.WorkWarningTask{lo}, warning.Paths, max(warning.PathTotal, warning.PathCount)
		if hi.TaskID != lo.TaskID {
			v.Tasks = append(v.Tasks, hi)
		}
		if warning.Active {
			v.State = "active"
		} else {
			v.State = "resolved"
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

type agentMergeSnapshot struct {
	candidate               store.MergeCandidate
	policy                  int64
	verify                  string
	priorApproval           bool
	verdict                 store.MergeReviewVerdict
	reason, warning         string
	liveDirAndBot, workDone bool
}

func readAgentMergeSnapshot(ctx context.Context, tx *sql.Tx, id string) (out agentMergeSnapshot, err error) {
	var raw []byte
	err = tx.QueryRowContext(ctx, `SELECT m.record,b.perm_version,a.verify,COALESCE(json_extract(msg.flags,'$.merge_todo.approval'),0),
	 COALESCE(json_extract(msg.flags,'$.merge_todo.reason'),''),
	 COALESCE((SELECT w.id FROM bot_scope_warnings w WHERE w.project_id=a.project_id AND w.active=1 AND w.kind='merge_conflict' AND (w.task_lo=a.id OR w.task_hi=a.id) ORDER BY w.id LIMIT 1),''),
	 p.archived_at=0 AND b.archived_at=0 AND b.kind='lead' AND g.project_id IS NOT NULL,
	 a.state=?2 AND t.status=?3
	 FROM bot_merge_entries m JOIN auto_work a ON a.id=m.task_id AND a.project_id=m.project_id
	 JOIN tasks t ON t.id=a.id JOIN bots b ON b.id=a.bot_id AND b.project_id=a.project_id JOIN projects p ON p.id=a.project_id
	 LEFT JOIN auto_work_grants g ON g.project_id=a.project_id AND g.epoch=a.epoch
	 LEFT JOIN bot_todos d ON d.kind='blocked_change' AND d.source_id=a.id AND d.closed_at=0
	 LEFT JOIN bot_messages msg ON msg.id=d.message_id AND json_extract(msg.flags,'$.merge_todo.revision')=m.candidate_rev
	 WHERE m.task_id=?1 AND a.execution_protocol=?4 ORDER BY m.candidate_rev DESC LIMIT 1`,
		id, autowork.StateDone, event.TaskDone, store.BotAgentWorkProtocol).Scan(&raw, &out.policy, &out.verify, &out.priorApproval, &out.reason, &out.warning, &out.liveDirAndBot, &out.workDone)
	if err != nil {
		return out, err
	}
	if err := json.Unmarshal(raw, &out.candidate); err != nil {
		return out, err
	}
	out.verdict, err = store.ReadMergeReview(ctx, tx, out.candidate, 0)
	if err != nil {
		return out, err
	}
	if out.candidate.State == autowork.MergeBlocked && out.verdict.Rejected && (out.reason == "needs_review" || out.candidate.BlockedCode == "review_failed") {
		out.reason = "review_failed"
	}
	if out.liveDirAndBot && out.workDone && out.reason == "needs_review" {
		err = tx.QueryRowContext(ctx, `WITH RECURSIVE origins(id,depth) AS (
 SELECT ?1,0 UNION ALL SELECT e.task_id,origins.depth+1 FROM origins JOIN events e
 ON json_extract(e.payload,'$.followup_task_id')=origins.id AND e.type='bot.agent.merge.owner_action'
 AND e.actor='user' AND json_extract(e.payload,'$.action')='resolve_conflict' WHERE origins.depth<64
 ), grants(id,bot,project,depth) AS (
 SELECT a.delegation_id,a.bot_id,a.project_id,0 FROM origins JOIN auto_work a ON a.id=origins.id
 UNION ALL SELECT d.parent_id,g.bot,g.project,g.depth+1 FROM grants g JOIN bot_delegations d ON d.id=g.id
 WHERE d.parent_id IS NOT NULL AND g.depth<64
 ) SELECT NOT EXISTS(SELECT 1 FROM grants LEFT JOIN bot_delegations d ON d.id=grants.id
 WHERE d.id IS NULL OR d.bot_id<>grants.bot OR d.project_id<>grants.project OR d.state<>'active' OR d.expires_at<=?2 OR grants.depth>=64)
 AND NOT EXISTS(SELECT 1 FROM origins WHERE depth>=64)
 AND NOT EXISTS(SELECT 1 FROM origins o JOIN auto_work a ON a.id=o.id JOIN bot_delegations d ON d.id=a.delegation_id
 JOIN auto_work child ON child.id=?1 JOIN bot_delegations leaf ON leaf.id=child.delegation_id
 WHERE o.depth>0 AND (d.scope<>leaf.scope OR d.assignee<>leaf.assignee OR a.state<>'done'))
 AND EXISTS(SELECT 1 FROM bot_agent_copies c WHERE c.id=?3 AND c.task_id=?1 AND c.state='retained'
 AND json_extract(c.record,'$.RuntimeEpoch')=?4 AND json_extract(c.record,'$.CandidateRev')=?5)`,
			id, time.Now().UnixMilli(), out.candidate.CopyID, out.candidate.RuntimeEpoch, out.candidate.Revision).Scan(&out.liveDirAndBot)
	}
	return out, err
}

func (s agentMergeSnapshot) selection() *httpapi.MergeSelection {
	c := s.candidate
	if !s.verdict.Passed || !s.liveDirAndBot || !s.workDone || s.policy <= 0 || c.PolicyVersion != s.policy || c.ReadySeq <= 0 || c.ReviewSeq <= 0 ||
		c.State != autowork.MergeBlocked || c.BlockedCode != "review_required" || s.reason != "needs_review" || s.warning != "" {
		return nil
	}
	out := &httpapi.MergeSelection{CandidateRev: c.Revision, ApprovalVersion: httpapi.MergeApprovalVersion(c, s.policy)}
	if c.TargetRef == "" {
		if c.ManifestDigest == "" {
			return nil
		}
		out.ManifestDigest = c.ManifestDigest
	} else {
		// SourceTreeOID is the raw helper tree, not the reviewed merge tree.
		if !strings.HasPrefix(c.TargetRef, "refs/heads/") || c.CandidateOID == "" || c.CandidateTreeOID == "" || c.ExpectedTargetOID == "" {
			return nil
		}
		out.TargetOID, out.CandidateOID, out.CandidateTreeOID = c.ExpectedTargetOID, c.CandidateOID, c.CandidateTreeOID
	}
	return out
}

func (agentDeliveryViews) TaskMerge(ctx context.Context, tx *sql.Tx, taskID string) (*httpapi.TaskMergeView, error) {
	s, err := readAgentMergeSnapshot(ctx, tx, taskID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	c := s.candidate
	out := &httpapi.TaskMergeView{State: c.State, CandidateRev: c.Revision, TargetBranch: strings.TrimPrefix(c.TargetRef, "refs/heads/"),
		BranchRef: c.BranchRef, BlockedCode: s.reason, WarningID: s.warning, Approval: s.selection()}
	if s.reason == "review_failed" {
		out.ReviewReason = s.verdict.Reason
	}
	out.ReviewRefreshPending, err = store.PlainReviewRefreshPending(ctx, tx, c)
	if err != nil {
		return nil, err
	}
	if c.TargetRef == "" && c.ManualReviewAfter > 0 && c.State == autowork.MergeBlocked &&
		c.BlockedCode != "" && c.BlockedCode != "review_required" && (s.reason == "" || s.reason == "needs_review") {
		out.BlockedCode = c.BlockedCode
	}
	if out.Approval == nil && s.verdict.Passed && s.liveDirAndBot && s.workDone && s.reason == "needs_review" && s.warning == "" && s.priorApproval {
		if pin := store.PlainReviewRefreshPin(c, s.policy); pin != nil {
			reviewed, err := store.PlainReviewRefreshEvidence(ctx, tx, c)
			if err != nil {
				return nil, err
			}
			if !reviewed {
				out.BlockedCode = "review_failed"
			} else if strings.TrimSpace(s.verify) != "" {
				out.BlockedCode = "verify_unproven"
			} else {
				out.ReviewRefresh = pin
			}
		}
	}
	if link, err := store.ReadConflictFollowup(ctx, tx, taskID, true); err == nil && link.Revision == c.Revision {
		out.ContinuationTaskID = link.TaskID
	} else if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	return out, nil
}

func (agentDeliveryViews) ManualMerge(ctx context.Context, w *store.Writer, taskID string) (httpapi.ManualMergeCandidate, error) {
	var out httpapi.ManualMergeCandidate
	// HTTP has authenticated a fresh owner. The snapshot still has to bind
	// that action to a live task, directory grant, policy and queue entry.
	s, err := readAgentMergeSnapshot(ctx, w.Tx(), taskID)
	if errors.Is(err, sql.ErrNoRows) {
		var visible bool
		err = w.Tx().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM auto_work a JOIN bots b ON b.id=a.bot_id AND b.project_id=a.project_id
		 JOIN tasks t ON t.id=a.id WHERE a.id=? AND a.execution_protocol=?)`, taskID, store.BotAgentWorkProtocol).Scan(&visible)
		if err != nil {
			return out, err
		}
		if visible {
			return out, botchat.ErrManualMergeNeedsReview
		}
		return out, store.ErrNotFound
	}
	if err != nil {
		return out, err
	}
	selected := s.selection()
	if selected == nil {
		return out, botchat.ErrManualMergeNeedsReview
	}
	c, err := w.MergeCandidate(taskID, selected.CandidateRev)
	if err != nil {
		return out, err
	}
	if c.Version != s.candidate.Version {
		return out, botchat.ErrStaleVersion
	}
	q, err := w.MergeQueue(c.ProjectID)
	if err != nil {
		return out, err
	}
	out.QueueVersion, out.RuntimeEpoch = q.Version, c.RuntimeEpoch
	out.Approval = store.ManualMergeApproval{ProjectID: c.ProjectID, TaskID: taskID, TargetRef: c.TargetRef, Revision: c.Revision,
		PolicyRev: s.policy, TargetOID: selected.TargetOID, CandidateOID: selected.CandidateOID, CandidateTreeOID: selected.CandidateTreeOID, ManifestDigest: selected.ManifestDigest}
	return out, nil
}
