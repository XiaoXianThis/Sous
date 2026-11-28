package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/ids"
)

// MergeTodo describes the current candidate behind a blocked-change todo.
// Paths are verified candidate-relative data, not part of the message text.
type MergeTodo struct {
	TaskID    string   `json:"task_id"`
	Revision  int64    `json:"revision"`
	Code      string   `json:"code"`
	Reason    string   `json:"reason,omitempty"`
	Paths     []string `json:"paths,omitempty"`
	PathCount int      `json:"path_count"`
	// Approval marks a reviewed, pinned result that waits only for the user.
	// It is derived from the candidate, never taken from the caller.
	Approval bool `json:"approval,omitempty"`
	// ReviewStatus records wording separately from approval authority.
	ReviewReason      string `json:"review_reason,omitempty"`
	ReviewStatus      string `json:"review_status,omitempty"`
	CandidateOID      string `json:"candidate_oid,omitempty"`
	FailureGeneration int64  `json:"failure_generation,omitempty"`
}

func mergeStableKey(taskID string, revision int64, agentID string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("%s\x00%d\x00%s", taskID, revision, agentID))))
}

type mergeNoticeFact struct {
	TaskID, AgentID, MessageID string
	Revision                   int64
}

func mergeNoticeMessage(ctx context.Context, q botQuerier, taskID string, revision int64, agentID string) (string, error) {
	var id string
	err := q.QueryRowContext(ctx, `SELECT message_id FROM bot_merge_agent_notices WHERE task_id=? AND candidate_rev=? AND agent_id=?`,
		taskID, revision, agentID).Scan(&id)
	return id, botNotFound(err)
}

func (s *Store) MergeAgentNotice(ctx context.Context, taskID string, revision int64, agentID string) (string, error) {
	return mergeNoticeMessage(ctx, s.db, taskID, revision, agentID)
}

// PutMergeAgentNotice writes one data-only piggyback message. Its key is
// (taskID, revision, agentID), never a model-supplied message or idempotency key.
func (w *Writer) PutMergeAgentNotice(taskID string, revision int64, agentID string) (messageID string, created bool, err error) {
	if !w.botAgents {
		return "", false, ErrBotAgentsDisabled
	}
	if id, err := mergeNoticeMessage(w.ctx, w.tx, taskID, revision, agentID); !errors.Is(err, ErrNotFound) {
		return id, false, err
	}
	id := "merge-" + mergeStableKey(taskID, revision, agentID)
	fact := mergeNoticeFact{TaskID: taskID, Revision: revision, AgentID: agentID, MessageID: id}
	err = w.botAgentSavepoint(func() error {
		candidate, a, c, err := w.mergeNoticeTarget(fact)
		if err != nil {
			return err
		}
		base := event.New(event.MessageAssistant, event.ActorSystem, c.ThreadID, event.MessagePayload{
			MessageID: id, Content: "主干更新了：" + candidate.ExpectedResultOID,
		})
		if _, _, err := w.AppendBotMessage(base, event.BotMessageRoutedPayload{
			ConversationID: c.ID, MessageID: id, From: "system", Origin: "system", Kind: "info", Delivery: string(DeliveryPiggyback),
			About: []event.BotObject{{Type: "task", ID: taskID}}, Routes: []event.BotRoute{{Recipient: "agent:" + a.ID, Authority: "data"}},
		}); err != nil {
			return err
		}
		_, err = w.appendAgentFact(event.BotAgentMergeNotified, taskID, 0, fact)
		return err
	})
	if err != nil {
		return "", false, err
	}
	return id, true, nil
}

func (w *Writer) mergeNoticeTarget(p mergeNoticeFact) (MergeCandidate, AgentRef, Conversation, error) {
	c, err := w.MergeCandidate(p.TaskID, p.Revision)
	if err != nil {
		return c, AgentRef{}, Conversation{}, err
	}
	a, err := w.Agent(p.AgentID)
	if err != nil {
		return c, a, Conversation{}, err
	}
	if c.State != "merged" || c.TargetRef == "" || !agentKey(c.ExpectedResultOID) || a.ProjectID != c.ProjectID || a.TaskID == c.TaskID ||
		!agentOneOf(a.State, "ready", "running", "idle", "waiting_quota", "waiting_answer") {
		return c, a, Conversation{}, ErrBotConflict
	}
	conv, err := w.Conversation(a.ConversationID)
	if err == nil && conv.ArchivedAt != 0 {
		err = ErrBotConflict
	}
	return c, a, conv, err
}

func projectMergeAgentNotice(w *Writer, ev event.Event, p mergeNoticeFact) error {
	if p.TaskID != ev.TaskID || p.MessageID != "merge-"+mergeStableKey(p.TaskID, p.Revision, p.AgentID) {
		return ErrBotConflict
	}
	_, a, c, err := w.mergeNoticeTarget(p)
	if err != nil {
		return err
	}
	if err := w.checkAgentDelegation(a.DelegationID, a.BotID, a.ProjectID, ev.TS); err != nil {
		return err
	}
	var valid bool
	err = w.tx.QueryRowContext(w.ctx, `SELECT EXISTS(SELECT 1 FROM bot_messages b JOIN bot_inbox i ON i.message_id=b.id
 WHERE b.id=? AND b.conversation_id=? AND b.sender='system' AND b.origin='system' AND b.kind='info' AND b.delivery='piggyback'
 AND i.recipient=? AND i.authority='data' AND i.copy=0)`, p.MessageID, c.ID, "agent:"+a.ID).Scan(&valid)
	if err != nil || !valid {
		return errOrConflict(err)
	}
	return w.agentExec(`INSERT INTO bot_merge_agent_notices(task_id,candidate_rev,agent_id,message_id) VALUES(?,?,?,?)`,
		p.TaskID, p.Revision, p.AgentID, p.MessageID)
}

const (
	mergeTodoKind      = "blocked_change"
	mergeTodoPathLimit = 100
)

type mergeTodoFlags struct {
	Presentation string     `json:"presentation"`
	MergeTodo    *MergeTodo `json:"merge_todo,omitempty"`
}

func readMergeTodoFlags(flags string) (*MergeTodo, error) {
	var f mergeTodoFlags
	err := json.Unmarshal([]byte(flags), &f)
	return f.MergeTodo, err
}

func reviewCandidateOID(oid string) bool {
	if len(oid) != 40 && len(oid) != 64 {
		return false
	}
	_, err := hex.DecodeString(oid)
	return err == nil
}

func retryableReviewCandidate(c MergeCandidate) bool {
	return c.State == "blocked" && c.BlockedCode == "review_failed" && c.ReviewSeq > 0 && c.ReadySeq > 0 && c.RuntimeEpoch > 0 &&
		strings.HasPrefix(c.TargetRef, "refs/heads/") && reviewCandidateOID(c.CandidateOID) && c.ExpectedResultOID == "" && !hasApprovalPins(c)
}

func mergeTodoReason(code string) string {
	switch code {
	case "merge_conflict":
		return "conflict"
	case "target_moved":
		return "ref_moved"
	case "review_required", "authorization_changed":
		return "needs_review"
	case "verify_failed", "verify_unproven":
		return code
	}
	return ""
}

func mergeTodoText(t MergeTodo) string {
	if !agentOneOf(t.Code, "merge_conflict", "user_changes_overlap", "apply_uncertain", "unverified_candidate", "preflight_failed",
		"unverified_preflight", "review_failed", "review_required", "authorization_changed", "target_moved", "verify_failed", "verify_unproven") {
		return ""
	}
	if (agentOneOf(t.Code, "verify_failed", "verify_unproven") || agentOneOf(t.Reason, "verify_failed", "verify_unproven")) && t.Code != t.Reason {
		return ""
	}
	const uncertainText = "无法确认写回结果，已停止自动重试，请核对目标与保留的候选。"
	switch t.Reason {
	case "":
		if t.Code == "apply_uncertain" { // Legacy notification code, not a Reason.
			return uncertainText
		}
		return "改动尚未通过交付检查，候选已保留，请检查后再决定。"
	case "conflict", "tracked_local_changes", "untracked_local_path", "mixed_local_changes", "local_path_already_exists", "original_changed":
		return "候选改动与目标有冲突，改动已保留，请检查后再决定。"
	case "writeback_not_confirmed", "recovery_evidence_incomplete":
		return uncertainText
	case "ref_moved":
		return "目标分支已移动，候选改动已保留，请核对后再决定。"
	case "needs_review":
		if t.Approval {
			return "审查已通过，等你确认合并"
		}
		switch t.ReviewStatus {
		case "pending":
			return "等待审查"
		case "changed":
			return "候选已更新，需要重新审查"
		default:
			return "等待审查或确认"
		}
	case "review_failed":
		if t.Code != "review_failed" {
			return ""
		}
		return "审查未通过"
	case "verify_failed":
		return "合并结果的检查未通过；候选已保留，请检查后再决定。"
	case "verify_unproven":
		return "合并结果的两次检查都被中断，未取得检查回执；候选已保留，请人工检查。"
	default:
		return ""
	}
}

// MergeTodoFromNotice reads metadata from a persisted system message's flags.
func MergeTodoFromNotice(flags string) *MergeTodo {
	t, err := readMergeTodoFlags(flags)
	if err != nil || t == nil || !validMergeTodo(*t, mergeTodoPathLimit) {
		return nil
	}
	return t
}

// MergeReviewTitle reads a review status from a persisted system message's flags.
func MergeReviewTitle(flags string) string {
	if t := MergeTodoFromNotice(flags); t != nil && agentOneOf(t.Reason, "needs_review", "review_failed") {
		return mergeTodoText(*t)
	}
	return ""
}

func matchesMergeTodoText(t MergeTodo, body string) bool {
	if body == mergeTodoText(t) {
		return true
	}
	if t.Reason == "review_failed" {
		return body == "独立审查未通过，候选改动已保留。你可以要求重新审查。"
	}
	if t.Reason != "needs_review" {
		return false
	}
	// Replay historical notices without rewriting immutable message text.
	switch {
	case t.Approval:
		return body == "改动已通过审查，等你确认合并；候选已保留。"
	case t.ReviewStatus == "pending":
		return body == "交付等待审查，候选已保留，请检查后再决定。"
	default:
		return body == "交付需要重新审查，候选已保留，请检查后再决定。"
	}
}

func validMergeTodo(t MergeTodo, limit int) bool {
	if t.Reason == "review_failed" {
		if t.Approval || t.ReviewStatus != "" || len(t.ReviewReason) > 4096 ||
			(t.CandidateOID != "" || t.FailureGeneration != 0) && (!reviewCandidateOID(t.CandidateOID) || t.FailureGeneration <= 0) {
			return false
		}
	} else if t.CandidateOID != "" || t.FailureGeneration != 0 || t.ReviewReason != "" {
		return false
	}
	if !agentKey(t.TaskID) || t.Revision <= 0 || mergeTodoText(t) == "" || t.PathCount < len(t.Paths) || !agentPaths(t.Paths, limit) {
		return false
	}
	for _, p := range t.Paths {
		for _, part := range strings.Split(p, "/") {
			if strings.TrimRight(part, ". ") == "" { // Includes dot segments disguised by Windows trimming.
				return false
			}
		}
	}
	return true
}

func (w *Writer) mergeTodoConversation(t MergeTodo) (Conversation, error) {
	c, err := w.MergeCandidate(t.TaskID, t.Revision)
	if err != nil {
		return Conversation{}, err
	}
	if !agentOneOf(c.State, "blocked", "conflict", "uncertain") ||
		c.BlockedCode == mergeReviewRequired && hasApprovalPins(c) && !agentOneOf(t.Reason, "needs_review", "review_failed") {
		return Conversation{}, ErrBotConflict
	}
	var latest int64
	if err := w.tx.QueryRowContext(w.ctx, `SELECT MAX(candidate_rev) FROM bot_merge_entries WHERE task_id=?`, t.TaskID).
		Scan(&latest); err != nil || latest != t.Revision {
		return Conversation{}, errOrConflict(err)
	}
	a, err := w.agentWorkOwner(t.TaskID)
	if err != nil {
		return Conversation{}, err
	}
	if !a.p3() || !a.Active || a.ProjectID != c.ProjectID {
		return Conversation{}, ErrBotConflict
	}
	return w.BotMainConversation(a.BotID)
}

func (w *Writer) PutMergeTodo(t MergeTodo) (BotTodo, error) {
	if !w.botAgents {
		return BotTodo{}, ErrBotAgentsDisabled
	}
	if t.Reason == "" {
		t.Reason = mergeTodoReason(t.Code)
	}
	if t.PathCount == 0 {
		t.PathCount = len(t.Paths)
	}

	var out BotTodo
	err := w.botAgentSavepoint(func() error {
		conv, err := w.mergeTodoConversation(t)
		if err != nil {
			return err
		}
		c, err := w.MergeCandidate(t.TaskID, t.Revision)
		if err != nil {
			return err
		}
		verdict, err := ReadMergeReview(w.ctx, w.tx, c, 0)
		if err != nil {
			return err
		}
		t.CandidateOID, t.FailureGeneration, t.ReviewReason = "", 0, ""
		if t.Reason == "review_failed" || t.Reason == "needs_review" && verdict.Rejected {
			if !verdict.Rejected {
				return ErrBotConflict
			}
			t.Reason, t.Code, t.ReviewReason = "review_failed", "review_failed", verdict.Reason
			if verdict.Retryable && retryableReviewCandidate(c) {
				t.CandidateOID, t.FailureGeneration = c.CandidateOID, c.Version
			}
		}
		t.Approval = t.Code == mergeReviewRequired && t.Reason == "needs_review" && verdict.Passed
		t.ReviewStatus = ""
		if t.Reason == "needs_review" && !t.Approval {
			t.ReviewStatus = "pending"
			var oid, digest string
			err := w.tx.QueryRowContext(w.ctx, `SELECT COALESCE(json_extract(payload,'$.candidate.CandidateOID'),''),
 json_extract(payload,'$.candidate.ManifestDigest') FROM events
 WHERE task_id=? AND type=? AND actor=? AND json_extract(payload,'$.verified')=1
 AND json_extract(payload,'$.candidate.Revision')<? AND json_extract(payload,'$.candidate.ManifestDigest')<>''
 ORDER BY seq DESC LIMIT 1`, c.TaskID, event.TaskReviewed, event.ActorSupervisor, c.Revision).Scan(&oid, &digest)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if err == nil && (oid != c.CandidateOID || digest != c.ManifestDigest) {
				t.ReviewStatus = "changed"
			}
		}
		// Validate every supplied path before clipping the display prefix.
		if !validMergeTodo(t, 2048) {
			return ErrBotConflict
		}
		t.Paths = slices.Clone(t.Paths[:min(len(t.Paths), mergeTodoPathLimit)])
		out = BotTodo{Kind: mergeTodoKind, SourceID: t.TaskID, BotID: conv.BotID, MergeTodo: &t}
		var flags string
		err = botNotFound(w.tx.QueryRowContext(w.ctx, `SELECT t.id,t.conversation_id,t.message_id,t.created_at,t.closed_at,COALESCE(b.flags,'{}')
 FROM bot_todos t JOIN conversations c ON c.id=t.conversation_id LEFT JOIN bot_messages b ON b.id=t.message_id
 WHERE t.kind=? AND t.source_id=? AND c.bot_id=?`, mergeTodoKind, t.TaskID, conv.BotID).
			Scan(&out.ID, &out.ConversationID, &out.MessageID, &out.CreatedAt, &out.ClosedAt, &flags))
		var same bool
		if err == nil {
			old, err := readMergeTodoFlags(flags)
			if err != nil {
				return err
			}
			same = out.ConversationID == conv.ID && old != nil && old.Revision == t.Revision && old.TaskID == t.TaskID && old.Code == t.Code &&
				old.Reason == t.Reason && old.CandidateOID == t.CandidateOID && old.FailureGeneration == t.FailureGeneration &&
				old.Approval == t.Approval && old.ReviewReason == t.ReviewReason && old.ReviewStatus == t.ReviewStatus && old.PathCount == t.PathCount && slices.Equal(old.Paths, t.Paths)
			if same && out.ClosedAt == 0 {
				return nil
			}
		} else if !errors.Is(err, ErrNotFound) {
			return err
		} else {
			out.ID = "merge-todo-" + mergeStableKey(t.TaskID, 0, "todo")
		}
		if !same {
			out.ConversationID, out.MessageID = conv.ID, ids.New()
			base := event.New(event.MessageAssistant, event.ActorSystem, conv.ThreadID, event.MessagePayload{
				MessageID: out.MessageID, Content: mergeTodoText(t),
			})
			out.CreatedAt = base.TS
			flags, err := json.Marshal(mergeTodoFlags{Presentation: "todo", MergeTodo: &t})
			if err != nil {
				return err
			}
			if _, _, err := w.AppendBotMessage(base, event.BotMessageRoutedPayload{
				ConversationID: conv.ID, MessageID: out.MessageID, From: "system", Origin: "system", Kind: "info",
				Flags: flags, About: []event.BotObject{{Type: "task", ID: t.TaskID}},
				Routes: []event.BotRoute{{Recipient: "user", Authority: "data"}},
			}); err != nil {
				return err
			}
		}
		out.ClosedAt = 0
		if _, err := w.Append(event.New(event.BotTodoChanged, event.ActorSystem, "", event.BotTodoChangedPayload{
			TodoID: out.ID, Kind: out.Kind, SourceID: out.SourceID, ConversationID: out.ConversationID, MessageID: out.MessageID, Action: "upsert",
		})); err != nil {
			return err
		}
		if t.Approval {
			// This wakes the owner about an approval; the title is not a result.
			return w.AppendAgentTaskReport(conv, t.TaskID, TaskReportReviewRequired, mergeTodoText(t), "", TaskReportReviewNotice, false, TaskReportApproval)
		}
		return nil
	})
	if err != nil {
		return BotTodo{}, err
	}
	return out, nil
}

// Only an owned, current P3 notice can move a blocked-change todo's anchor.
// Earlier messages remain immutable and cannot become the current todo again.
func projectMergeTodoUpsert(w *Writer, ev event.Event, p event.BotTodoChangedPayload, m ConversationMessage, t MergeTodo) error {
	if !w.botAgents {
		return ErrBotAgentsDisabled
	}
	if ev.Actor != event.ActorSystem || p.SourceID != t.TaskID || !validMergeTodo(t, mergeTodoPathLimit) ||
		m.Legacy || m.From != "system" || m.Origin != "system" || m.BotKind != "info" || !matchesMergeTodoText(t, m.Content) ||
		!slices.Contains(m.About, event.BotObject{Type: "task", ID: t.TaskID}) {
		return ErrBotConflict
	}
	conv, err := w.mergeTodoConversation(t)
	if err != nil {
		return err
	}
	if t.Reason == "review_failed" && t.FailureGeneration > 0 {
		c, err := w.MergeCandidate(t.TaskID, t.Revision)
		if err != nil || !retryableReviewCandidate(c) || c.CandidateOID != t.CandidateOID || c.Version != t.FailureGeneration {
			return errOrConflict(err)
		}
	}
	if conv.ID != p.ConversationID || conv.ThreadID != m.ThreadID || conv.ArchivedAt != 0 {
		return ErrBotConflict
	}
	var actual bool
	if err := w.tx.QueryRowContext(w.ctx, `SELECT EXISTS(SELECT 1 FROM bot_inbox i JOIN events e ON e.seq=i.message_seq
 WHERE i.message_id=? AND i.recipient='user' AND i.copy=0 AND i.authority='data' AND e.type=? AND e.actor=?)`,
		m.ID, event.MessageAssistant, event.ActorSystem).Scan(&actual); err != nil || !actual {
		return errOrConflict(err)
	}
	return requireBotRow(w.tx.ExecContext(w.ctx, `INSERT INTO bot_todos(id,kind,source_id,conversation_id,message_id,created_at) VALUES(?,?,?,?,?,?)
 ON CONFLICT(kind,source_id) DO UPDATE SET conversation_id=excluded.conversation_id,message_id=excluded.message_id,created_at=excluded.created_at,closed_at=0
 WHERE bot_todos.id=excluded.id AND EXISTS(SELECT 1 FROM conversations c WHERE c.id=bot_todos.conversation_id AND c.bot_id=?)
 AND (bot_todos.message_id=excluded.message_id OR (SELECT event_seq FROM messages WHERE id=bot_todos.message_id)<?)`,
		p.TodoID, p.Kind, p.SourceID, p.ConversationID, p.MessageID, m.CreatedAt, conv.BotID, m.Seq))
}

// appendMergeCompletion leaves the historical todo intact and records the
// verified outcome in the same transaction that closes it.
func (w *Writer) appendMergeCompletion(c MergeCandidate) error {
	owner, err := w.agentWorkOwner(c.TaskID)
	if err != nil {
		return err
	}
	conv, err := w.BotMainConversation(owner.BotID)
	if errors.Is(err, ErrNotFound) || err == nil && conv.ArchivedAt != 0 {
		return nil
	}
	if err != nil {
		return err
	}
	outcome := "已写回项目"
	if c.TargetRef != "" {
		outcome = "已合并到项目"
	}
	return w.AppendAgentTaskReport(conv, c.TaskID, "merged", "改动"+outcome+"。", outcome, outcome+"，无需跟进", true, TaskReportDelivery)
}

func (w *Writer) closeMergeTodo(ev event.Event, taskID, botID string) error {
	p := event.BotTodoChangedPayload{Kind: "blocked_change", SourceID: taskID, Action: "remove"}
	err := w.tx.QueryRowContext(w.ctx, `SELECT t.id,t.conversation_id,t.message_id FROM bot_todos t JOIN conversations c ON c.id=t.conversation_id
 WHERE t.kind=? AND t.source_id=? AND c.bot_id=? AND t.closed_at=0`, p.Kind, taskID, botID).Scan(&p.TodoID, &p.ConversationID, &p.MessageID)
	if errors.Is(botNotFound(err), ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return w.queueBotPublic(event.BotTodoChanged, "", ev.TS, p)
}

func readMergeBranchIntent(ctx context.Context, q botQuerier, taskID string, revision int64) (MergeCandidate, error) {
	var seq int64
	var data string
	err := q.QueryRowContext(ctx, `SELECT seq,json_extract(payload,'$.value') FROM events
 WHERE task_id=? AND type=? AND json_extract(payload,'$.value.Revision')=? AND json_extract(payload,'$.value.State')='branch_intended'
 ORDER BY seq LIMIT 1`, taskID, event.BotAgentMergePut, revision).Scan(&seq, &data)
	if err != nil {
		return MergeCandidate{}, botNotFound(err)
	}
	var c MergeCandidate
	if err := json.Unmarshal([]byte(data), &c); err != nil {
		return MergeCandidate{}, err
	}
	c.Version = seq
	return c, nil
}

// MergeBranchIntent reads the immutable pre-publication snapshot, even after
// the candidate has moved on. Version is the intent's event sequence.
func (s *Store) MergeBranchIntent(ctx context.Context, taskID string, revision int64) (MergeCandidate, error) {
	return readMergeBranchIntent(ctx, s.db, taskID, revision)
}

func (w *Writer) MergeBranchIntent(taskID string, revision int64) (MergeCandidate, error) {
	return readMergeBranchIntent(w.ctx, w.tx, taskID, revision)
}

func (s *Store) MergePublishEvidence(ctx context.Context, taskID string, revision, intentSeq int64) (PublishEvidence, error) {
	return readMergePublishEvidence(ctx, s.db, taskID, revision, intentSeq)
}

func (w *Writer) MergePublishEvidence(taskID string, revision, intentSeq int64) (PublishEvidence, error) {
	return readMergePublishEvidence(w.ctx, w.tx, taskID, revision, intentSeq)
}

func readMergePublishEvidence(ctx context.Context, q botQuerier, taskID string, revision, intentSeq int64) (PublishEvidence, error) {
	return agentRecord[PublishEvidence](ctx, q, `SELECT record FROM bot_merge_publications WHERE task_id=? AND candidate_rev=? AND intent_seq=?`, taskID, revision, intentSeq)
}
