package botchat

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/ids"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

type TodoKind string

const (
	TodoPlan          TodoKind = "plan"
	TodoAsk           TodoKind = "ask"
	TodoBlockedChange TodoKind = "blocked_change"
	TodoBlockedWork   TodoKind = "blocked_work"
	TodoAccess        TodoKind = "access"
)

type Todo struct {
	store.BotTodo
	Title    string     `json:"title"`
	Detail   string     `json:"detail,omitempty"`
	Deadline int64      `json:"deadline,omitempty"`
	Action   TodoAction `json:"action"`
}

type TodoAction struct {
	Type     string `json:"type"`
	ObjectID string `json:"object_id"`
	Kind     string `json:"kind,omitempty"`
	Label    string `json:"label,omitempty"`
}

// SyncPlanTodo must run in the same writer as the plan submission or decision.
// It re-reads the actual plan, preserving a single anchor for that plan version.
func (r *Router) SyncPlanTodo(ctx context.Context, w *store.Writer, planID string) error {
	return r.syncPlanTodo(ctx, w, r.now(), planID)
}

func (r *Router) syncPlanTodo(ctx context.Context, w *store.Writer, now time.Time, planID string) error {
	var project, topicID, title, status string
	err := w.Tx().QueryRowContext(ctx, `SELECT project_id,topic_id,title,status FROM plans WHERE id=?`, planID).Scan(&project, &topicID, &title, &status)
	if errors.Is(err, sql.ErrNoRows) || err == nil && status != event.PlanPending {
		return closeTodo(ctx, w, now, TodoPlan, planID)
	}
	if err != nil {
		return err
	}
	return r.ensureTodo(ctx, w, now, TodoPlan, planID, project, topicID, title, event.BotObject{Type: "plan", ID: planID})
}

// SyncApprovalTodo mirrors only decisions that are currently assigned to the
// owner, not automatic approval, ordinary failures, or pending worker queues.
func (r *Router) SyncApprovalTodo(ctx context.Context, w *store.Writer, approvalID string) error {
	return r.syncApprovalTodo(ctx, w, r.now(), approvalID)
}

func (r *Router) syncApprovalTodo(ctx context.Context, w *store.Writer, now time.Time, approvalID string) error {
	var title, project, taskID, status, review string
	err := w.Tx().QueryRowContext(ctx, `SELECT a.title,COALESCE(NULLIF(t.project_id,''),NULLIF(r.project_id,''),th.project_id,''),COALESCE(t.id,''),a.status,a.review
		FROM approvals a JOIN runs r ON r.id=a.run_id LEFT JOIN tasks t ON t.id=a.task_id LEFT JOIN threads th ON th.id=a.thread_id
		WHERE a.id=?`, approvalID).Scan(&title, &project, &taskID, &status, &review)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (status != "pending" || review != "user") {
		return closeTodo(ctx, w, now, TodoAccess, approvalID)
	}
	if err != nil {
		return err
	}
	var about event.BotObject
	if taskID != "" && project != "" && project != "misc" {
		about = event.BotObject{Type: "task", ID: taskID}
	}
	return r.ensureTodo(ctx, w, now, TodoAccess, approvalID, project, "", title, about)
}

// SyncWorkTodos is called in the same writer as a real AutoWork transition.
// needsChangeReview is asserted only by the delivery gate (a blocked change
// needing an owner decision), never inferred from a model report or reason.
func (r *Router) SyncWorkTodos(ctx context.Context, w *store.Writer, taskID string, needsChangeReview bool) error {
	return r.syncWorkTodos(ctx, w, r.now(), taskID, &needsChangeReview)
}

func (r *Router) syncWorkTodos(ctx context.Context, w *store.Writer, now time.Time, taskID string, needsChangeReview *bool) error {
	var project, topicID, title, state string
	var hasChanges bool
	err := w.Tx().QueryRowContext(ctx, `SELECT project_id,topic_id,title,state,
		COALESCE(json_extract(CAST(result AS TEXT),'$.changes'),0)>0 FROM auto_work WHERE id=?`, taskID).Scan(&project, &topicID, &title, &state, &hasChanges)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	var about event.BotObject
	if project != "" && project != "misc" {
		about = event.BotObject{Type: "task", ID: taskID}
	}
	if state == "awaiting_confirm" {
		if err := r.ensureTodo(ctx, w, now, TodoAccess, taskID, project, topicID, title, about); err != nil {
			return err
		}
	} else if err := closeTodo(ctx, w, now, TodoAccess, taskID); err != nil {
		return err
	}
	if state != "done" || !hasChanges || needsChangeReview != nil && !*needsChangeReview {
		return closeTodo(ctx, w, now, TodoBlockedChange, taskID)
	}
	if needsChangeReview != nil && *needsChangeReview {
		return r.ensureTodo(ctx, w, now, TodoBlockedChange, taskID, project, topicID, title, about)
	}
	return nil
}

type todoRef struct {
	id, conversationID, messageID string
	closedAt                      int64
}

func findTodo(ctx context.Context, w *store.Writer, kind TodoKind, sourceID string) (todoRef, error) {
	var a todoRef
	err := w.Tx().QueryRowContext(ctx, `SELECT id,conversation_id,message_id,closed_at FROM bot_todos WHERE kind=? AND source_id=?`, kind, sourceID).
		Scan(&a.id, &a.conversationID, &a.messageID, &a.closedAt)
	return a, notFound(err)
}

func changeTodo(w *store.Writer, now time.Time, threadID string, kind TodoKind, sourceID, convID, msgID, action string) error {
	return appendAt(w, now, event.BotTodoChanged, event.ActorSystem, threadID, event.BotTodoChangedPayload{
		TodoID: string(kind) + ":" + sourceID, Kind: string(kind), SourceID: sourceID, ConversationID: convID, MessageID: msgID, Action: action,
	})
}

func closeTodo(ctx context.Context, w *store.Writer, now time.Time, kind TodoKind, sourceID string) error {
	return closeTodoWithReason(ctx, w, now, kind, sourceID, "")
}

func closeTodoWithReason(ctx context.Context, w *store.Writer, now time.Time, kind TodoKind, sourceID, reason string) error {
	a, err := findTodo(ctx, w, kind, sourceID)
	if errors.Is(err, store.ErrNotFound) || err == nil && a.closedAt != 0 {
		return nil
	}
	if err != nil {
		return err
	}
	return appendAt(w, now, event.BotTodoChanged, event.ActorSystem, "", event.BotTodoChangedPayload{
		TodoID: a.id, Kind: string(kind), SourceID: sourceID, ConversationID: a.conversationID, MessageID: a.messageID, Action: "remove", ReasonCode: reason,
	})
}

func (r *Router) ensureTodo(ctx context.Context, w *store.Writer, now time.Time, kind TodoKind, sourceID, projectID, topicID, title string, about event.BotObject) error {
	a, err := findTodo(ctx, w, kind, sourceID)
	if err == nil {
		if a.closedAt == 0 {
			return nil
		}
		return appendAt(w, now, event.BotTodoChanged, event.ActorSystem, "", event.BotTodoChangedPayload{
			TodoID: a.id, Kind: string(kind), SourceID: sourceID, ConversationID: a.conversationID, MessageID: a.messageID, Action: "upsert",
		})
	}
	if !errors.Is(err, store.ErrNotFound) {
		return err
	}
	c, err := projectConversation(ctx, w, projectID, topicID)
	if errors.Is(err, store.ErrNotFound) || errors.Is(err, ErrArchived) {
		return nil // no safe writable timeline for this historical object
	}
	if err != nil {
		return err
	}
	msg, err := existingTodoAnchor(ctx, w, c, kind, sourceID)
	if errors.Is(err, store.ErrNotFound) {
		if strings.TrimSpace(title) == "" {
			title = map[TodoKind]string{TodoPlan: "方案待确认", TodoBlockedChange: "改动待处理", TodoAccess: "操作待授权"}[kind]
		}
		var abouts []event.BotObject
		if about.ID != "" {
			abouts = []event.BotObject{about}
		}
		out, err := appendMessage(ctx, w, now, c, Actor{Kind: ActorSystem, ID: "system"}, event.MessagePayload{Content: title}, event.BotMessageRoutedPayload{
			MessageID: ids.New(), Kind: string(KindInfo), About: abouts, Flags: encodeFlags(MessageFlags{Presentation: "todo"}),
			Routes: []event.BotRoute{inboxRoute(Actor{Kind: ActorSystem, ID: "system"}, Actor{Kind: ActorUser, ID: "user"}, RouteDirect, KindInfo, false, now, Actor{})},
		})
		if err != nil {
			return err
		}
		msg = out.MessageID
	} else if err != nil {
		return err
	}
	return changeTodo(w, now, c.ThreadID, kind, sourceID, c.ID, msg, "upsert")
}

func existingTodoAnchor(ctx context.Context, w *store.Writer, c store.Conversation, kind TodoKind, sourceID string) (string, error) {
	if kind != TodoPlan {
		return "", store.ErrNotFound
	}
	var id string
	err := w.Tx().QueryRowContext(ctx, `SELECT m.id FROM messages m WHERE m.kind=? AND json_extract(NULLIF(m.source,''),'$.plan_id')=?
		AND (m.thread_id=? OR EXISTS (SELECT 1 FROM conversation_legacy_parts p WHERE p.conversation_id=? AND p.thread_id=m.thread_id AND m.event_seq<=p.cutoff_seq))
		ORDER BY m.event_seq LIMIT 1`, event.KindPlanReview, sourceID, c.ThreadID, c.ID).Scan(&id)
	return id, notFound(err)
}

func projectConversation(ctx context.Context, w *store.Writer, projectID, topicID string) (store.Conversation, error) {
	b, err := w.BotForProject(projectID)
	if err != nil {
		return store.Conversation{}, err
	}
	if b.ArchivedAt != 0 {
		return store.Conversation{}, ErrArchived
	}
	if topicID != "" {
		var id string
		err := w.Tx().QueryRowContext(ctx, `SELECT id FROM conversations WHERE bot_id=? AND kind='topic' AND subject_id=? AND archived_at=0`, b.ID, topicID).Scan(&id)
		if err == nil {
			return w.Conversation(id)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return store.Conversation{}, err
		}
	}
	return w.BotMainConversation(b.ID)
}

// SystemConversation resolves a trusted legacy source thread to its bot
// conversation. An archived project does not fall through into the supervisor.
func SystemConversation(ctx context.Context, w *store.Writer, threadID string) (store.Conversation, error) {
	var id string
	err := w.Tx().QueryRowContext(ctx, `SELECT id FROM conversations WHERE thread_id=?
		UNION ALL SELECT conversation_id FROM conversation_legacy_parts WHERE thread_id=? LIMIT 1`, threadID, threadID).Scan(&id)
	if err == nil {
		return w.Conversation(id)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return store.Conversation{}, err
	}
	var project string
	if err := w.Tx().QueryRowContext(ctx, `SELECT project_id FROM threads WHERE id=?`, threadID).Scan(&project); err != nil {
		return store.Conversation{}, notFound(err)
	}
	return projectConversation(ctx, w, project, "")
}

// ExpireQuestions atomically closes due questions and emits at most one
// user-facing reminder for remind_once. It never wakes a bot or runs an action.
func (r *Router) ExpireQuestions(ctx context.Context) error {
	if !r.Log.Store.BotChatEnabled() {
		return store.ErrBotChatDisabled
	}
	_, err := r.Log.Write(ctx, func(w *store.Writer) error {
		now := r.now()
		rows, err := w.Tx().QueryContext(ctx, `SELECT t.source_id FROM bot_todos t JOIN bot_messages b ON b.id=t.source_id
			WHERE t.kind='ask' AND t.closed_at=0 AND b.kind='ask' AND b.deadline<=? AND NOT EXISTS(SELECT 1 FROM bot_collaboration_questions q WHERE q.user_message_id=b.id) ORDER BY b.deadline,t.id`, now.UnixMilli())
		if err != nil {
			return err
		}
		due, err := readIDs(rows)
		if err != nil {
			return err
		}
		for _, id := range due {
			var convID, action, state, origin string
			if err := w.Tx().QueryRowContext(ctx, `SELECT b.conversation_id,b.expires_action,i.state,b.origin FROM bot_messages b
				JOIN bot_inbox i ON i.message_id=b.id AND i.recipient='user' AND i.copy=0 WHERE b.id=?`, id).Scan(&convID, &action, &state, &origin); err != nil {
				return err
			}
			if origin == string(ActorAgent) {
				if !r.agentMessagingEnabled() {
					continue // disabled P3 cannot close the todo without its ask CAS
				}
				db, err := r.agentLedger(w)
				if err != nil {
					return err
				}
				ask, err := db.AgentAsk(id)
				if err != nil {
					return err
				}
				c, err := w.Conversation(convID)
				if err != nil {
					return err
				}
				if err := r.finishAgentAsk(ctx, w, db, c, ask, "expired", "", now); err != nil {
					return err
				}
				continue
			}
			if err := closeTodo(ctx, w, now, TodoAsk, id); err != nil {
				return err
			}
			if action == "remind_once" && state != "replied" {
				_, err := r.appendOutput(ctx, w, now, Output{ConversationID: convID, Actor: Actor{Kind: ActorSystem, ID: "system"},
					To: "user", Kind: KindInfo, Body: "这条提问已到期，尚未收到你的回答。", Refs: []string{id}, Presentation: "event", Notify: true})
				if err != nil && !errors.Is(err, ErrArchived) {
					return err
				}
			}
		}
		return nil
	})
	return err
}

// ReconcileTodos seeds outstanding legacy sources after backfill. Business
// writers should still call Sync*Todo for transitions that must be atomic.
func (r *Router) ReconcileTodos(ctx context.Context) error {
	if !r.Log.Store.BotChatEnabled() {
		return store.ErrBotChatDisabled
	}
	_, err := r.Log.Write(ctx, func(w *store.Writer) error {
		now := r.now()
		for _, set := range []struct {
			query string
			sync  func(context.Context, *store.Writer, time.Time, string) error
		}{
			{`SELECT id FROM plans WHERE status='pending' UNION SELECT source_id FROM bot_todos WHERE kind='plan' AND closed_at=0`, r.syncPlanTodo},
			{`SELECT id FROM approvals WHERE status='pending' AND review='user' UNION SELECT source_id FROM bot_todos WHERE kind='access' AND closed_at=0 AND NOT EXISTS (SELECT 1 FROM auto_work WHERE id=source_id)`, r.syncApprovalTodo},
			{`SELECT id FROM auto_work WHERE state='awaiting_confirm' UNION SELECT source_id FROM bot_todos WHERE closed_at=0 AND (kind='blocked_change' OR kind='access' AND EXISTS (SELECT 1 FROM auto_work WHERE id=source_id))`,
				func(ctx context.Context, w *store.Writer, now time.Time, id string) error {
					return r.syncWorkTodos(ctx, w, now, id, nil)
				}},
		} {
			rows, err := w.Tx().QueryContext(ctx, set.query)
			if err != nil {
				return err
			}
			sources, err := readIDs(rows)
			if err != nil {
				return err
			}
			for _, id := range sources {
				if err := set.sync(ctx, w, now, id); err != nil {
					return err
				}
			}
		}
		return syncLegacyAsks(ctx, w, now)
	})
	return err
}

// This is the real old run.ask bridge, not heuristic question detection. It
// does not advertise a new agent delivery API: answering uses the existing Run.
func syncLegacyAsks(ctx context.Context, w *store.Writer, now time.Time) error {
	const lifetime = 20 * time.Minute // nodehub.AskWaitMinutes
	rows, err := w.Tx().QueryContext(ctx, `SELECT m.id,e.thread_id,json_extract(e.payload,'$.key'),json_extract(e.payload,'$.quote')
		FROM events e JOIN runs r ON r.id=e.run_id JOIN messages m ON m.event_seq=e.seq
		WHERE e.type=? AND e.actor=? AND r.status='running' AND r.paused=0 AND r.archived=0 AND e.ts>? AND json_extract(e.payload,'$.kind')=?
		AND instr(json_extract(e.payload,'$.key'),'ask:'||r.id||':')=1 AND trim(json_extract(e.payload,'$.quote'))<>''
		AND NOT EXISTS(SELECT 1 FROM run_messages a WHERE a.run_id=r.id AND a.delivered=1 AND a.created_at>=e.ts) ORDER BY e.seq`,
		event.TriggerFired, event.ActorTrigger, now.Add(-lifetime).UnixMilli(), event.TriggerTask)
	if err != nil {
		return err
	}
	type entry struct{ message, thread, key, quote string }
	seen := map[string]bool{}
	active := map[string]bool{}
	var pending []entry
	for rows.Next() {
		var a entry
		if err := rows.Scan(&a.message, &a.thread, &a.key, &a.quote); err != nil {
			rows.Close()
			return err
		}
		if !seen[a.key] {
			seen[a.key] = true
			pending = append(pending, a)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, a := range pending {
		c, err := SystemConversation(ctx, w, a.thread)
		if errors.Is(err, ErrArchived) || errors.Is(err, store.ErrNotFound) || err == nil && c.ArchivedAt != 0 {
			continue
		}
		if err != nil {
			return err
		}
		active[a.message] = true
		if _, err := findTodo(ctx, w, TodoAsk, a.message); err == nil {
			continue
		} else if !errors.Is(err, store.ErrNotFound) {
			return err
		}
		anchor := a.message
		if _, err := w.ResolveMessage(c.ID, anchor); errors.Is(err, store.ErrNotFound) {
			actor, owner := Actor{Kind: ActorSystem, ID: "system"}, Actor{Kind: ActorUser, ID: "user"}
			out, err := appendMessage(ctx, w, now, c, actor, event.MessagePayload{Content: a.quote}, event.BotMessageRoutedPayload{
				MessageID: ids.New(), Kind: string(KindInfo), Flags: encodeFlags(MessageFlags{Presentation: "todo"}),
				Routes: []event.BotRoute{inboxRoute(actor, owner, RouteDirect, KindInfo, false, now, Actor{})},
			})
			if err != nil {
				return err
			}
			anchor = out.MessageID
		} else if err != nil {
			return err
		}
		if err := changeTodo(w, now, c.ThreadID, TodoAsk, a.message, c.ID, anchor, "upsert"); err != nil {
			return err
		}
	}
	rows, err = w.Tx().QueryContext(ctx, `SELECT t.source_id FROM bot_todos t JOIN messages m ON m.id=t.source_id
		JOIN events e ON e.seq=m.event_seq WHERE t.kind='ask' AND t.closed_at=0 AND e.type=?`, event.TriggerFired)
	if err != nil {
		return err
	}
	ids, err := readIDs(rows)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if !active[id] {
			if err := closeTodo(ctx, w, now, TodoAsk, id); err != nil {
				return err
			}
		}
	}
	return nil
}

// Todos annotates the storage rows with user actions. HTTP applies its owner
// check and derives the paging/counts envelope separately.
func (r *Router) Todos(ctx context.Context, kind TodoKind, botID string, limit int) ([]Todo, error) {
	return r.readTodos(ctx, r.Log.Store.DB(), kind, botID, limit)
}

// TodosInTx uses the caller's read snapshot for both the todo rows and any
// accompanying cursor or counts. The caller owns the transaction.
func (r *Router) TodosInTx(ctx context.Context, tx *sql.Tx, kind TodoKind, botID string, limit int) ([]Todo, error) {
	if tx == nil {
		return nil, ErrInvalid
	}
	return r.readTodos(ctx, tx, kind, botID, limit)
}

type todoReader interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func (r *Router) readTodos(ctx context.Context, q todoReader, kind TodoKind, botID string, limit int) ([]Todo, error) {
	if !r.Log.Store.BotChatEnabled() {
		return nil, store.ErrBotChatDisabled
	}
	agents := r.Log.Store.BotAgentsEnabled()
	switch kind {
	case "", TodoPlan, TodoAsk, TodoBlockedChange, TodoBlockedWork, TodoAccess:
	default:
		return nil, ErrInvalid
	}
	if botID != "" && !validID(botID) {
		return nil, ErrInvalid
	}
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	now := r.now().UnixMilli()
	rows, err := q.QueryContext(ctx, `SELECT t.id,t.kind,t.source_id,c.bot_id,t.conversation_id,t.message_id,t.created_at,
		CASE WHEN t.kind='blocked_work' THEN m.content ELSE COALESCE(p.title,a.title,j.title,NULLIF(json_extract(e.payload,'$.quote'),''),q.content,m.content) END,
		CASE WHEN cq.source_id IS NOT NULL THEN 0 ELSE COALESCE(b.deadline,CASE WHEN e.type='trigger.fired' THEN e.ts+1200000 END,0) END,
		CASE WHEN e.type='trigger.fired' THEN e.run_id ELSE t.source_id END,t.reason_code,t.revision,COALESCE(notice.flags,'{}'),
		COALESCE(candidate.candidate_rev,0)
		FROM bot_todos t JOIN conversations c ON c.id=t.conversation_id JOIN messages m ON m.id=t.message_id
		LEFT JOIN bot_messages notice ON t.kind IN ('blocked_change','blocked_work') AND notice.id=m.id AND notice.sender='system' AND notice.origin='system'
		LEFT JOIN messages src ON t.kind='ask' AND src.id=t.source_id LEFT JOIN events e ON e.seq=src.event_seq
		LEFT JOIN plans p ON t.kind='plan' AND p.id=t.source_id
		LEFT JOIN approvals a ON t.kind='access' AND a.id=t.source_id
		LEFT JOIN auto_work j ON t.kind IN ('access','blocked_change','blocked_work') AND j.id=t.source_id
		LEFT JOIN bot_merge_entries candidate ON t.kind='blocked_change' AND candidate.task_id=j.id AND candidate.project_id=j.project_id
			AND candidate.candidate_rev=(SELECT MAX(latest.candidate_rev) FROM bot_merge_entries latest WHERE latest.task_id=j.id)
		LEFT JOIN bot_messages b ON t.kind='ask' AND b.id=t.source_id
  LEFT JOIN bot_collaboration_questions cq ON t.kind='ask' AND cq.user_message_id=t.source_id AND cq.holder='user' AND cq.state='open'
		LEFT JOIN messages q ON q.id=m.original_message_id
		WHERE t.closed_at=0 AND c.archived_at=0 AND (?='' OR t.kind=?) AND (?='' OR c.bot_id=?)
		AND (cq.source_id IS NOT NULL OR COALESCE(b.deadline,CASE WHEN e.type='trigger.fired' THEN e.ts+1200000 END,?)>?)
		AND (t.kind<>'plan' OR p.status='pending')
		AND (t.kind<>'access' OR a.status='pending' AND a.review='user' OR j.state='awaiting_confirm')
		AND (t.kind<>'blocked_change' OR j.state='done' AND COALESCE(json_extract(CAST(j.result AS TEXT),'$.changes'),0)>0)
		AND (candidate.candidate_rev IS NULL OR candidate.state IN ('blocked','conflict','uncertain'))
		AND (t.kind<>'blocked_work' OR t.source_id GLOB 'helper-install:*' OR ? AND j.state='blocked' AND j.execution_protocol=? AND j.bot_id=c.bot_id)
		AND (e.type IS NULL OR e.type<>'trigger.fired' OR EXISTS(SELECT 1 FROM runs r WHERE r.id=e.run_id AND r.status='running' AND r.paused=0 AND r.archived=0
			AND NOT EXISTS(SELECT 1 FROM run_messages a WHERE a.run_id=r.id AND a.delivered=1 AND a.created_at>=e.ts)))
		ORDER BY t.created_at DESC,t.id LIMIT ?`, kind, kind, botID, botID, now+1, now, agents, store.BotAgentWorkProtocol, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Todo{}
	for rows.Next() {
		var t Todo
		var noticeFlags string
		var candidateRev int64
		if err := rows.Scan(&t.ID, &t.Kind, &t.SourceID, &t.BotID, &t.ConversationID, &t.MessageID, &t.CreatedAt, &t.Title, &t.Deadline, &t.Action.ObjectID, &t.ReasonCode, &t.Revision, &noticeFlags, &candidateRev); err != nil {
			return nil, err
		}
		if candidateRev != 0 {
			candidate := store.MergeTodoFromNotice(noticeFlags)
			if candidate == nil || candidate.TaskID != t.SourceID || candidate.Revision != candidateRev {
				continue // Do not expose an obsolete action or fall back to a legacy todo.
			}
			t.MergeTodo, t.ReasonCode = candidate, candidate.Reason
			if title := store.MergeReviewTitle(noticeFlags); title != "" {
				t.Title = title
			}
		}
		t.Action.Type = map[string]string{"plan": "review_plan", "ask": "reply", "blocked_change": "review_change", "blocked_work": "open_task", "access": "open_access"}[t.Kind]
		if a, ok := store.HelperInstallTodoAgent(t.SourceID); ok && t.Kind == string(TodoBlockedWork) {
			var flags struct {
				Install store.HelperInstallNotice `json:"helper_install"`
			}
			if err := json.Unmarshal([]byte(noticeFlags), &flags); err != nil {
				return nil, err
			}
			t.Title, t.Detail = guestwork.ProxyFakeIPTitle, t.Title
			t.Action = TodoAction{Type: "open_helper_settings", ObjectID: a.ID, Kind: "retry_install", Label: "重试"}
			if flags.Install.Task != "" {
				t.Action.Type, t.Action.ObjectID = "open_task", flags.Install.Task
			}
		}
		out = append(out, t)
	}
	return out, rows.Err()
}
