package httpapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

// getAgentConversation leaves historical/P2 children to the existing detail
// endpoint. Live P3 children have no migrated segments or child conversations.
func (s *Server) getAgentConversation(w http.ResponseWriter, r *http.Request, c store.Conversation) bool {
	ctx := r.Context()
	type detail struct {
		Conversation conversationView   `json:"conversation"`
		Bot          store.Bot          `json:"bot"`
		Children     []conversationView `json:"children"`
		LastSeq      int64              `json:"last_seq"`
	}
	out, seq, err := botSnapshot(ctx, s.log.Store.DB(), func(tx *sql.Tx) (detail, error) {
		var out detail
		var protocol string
		if err := tx.QueryRowContext(ctx, `SELECT execution_protocol FROM auto_work WHERE id=?`, c.SubjectID).Scan(&protocol); errors.Is(err, sql.ErrNoRows) || err == nil && protocol != store.BotAgentWorkProtocol {
			return out, nil
		} else if err != nil {
			return out, err
		}
		visible, err := visibleChild(ctx, tx, c.ID, c.BotID, c.SubjectID)
		if err != nil {
			return out, err
		}
		if !visible {
			return out, store.ErrNotFound
		}
		v, b := &out.Conversation, &out.Bot
		var avatar string
		err = tx.QueryRowContext(ctx, `SELECT c.thread_id,COALESCE(c.parent_id,''),c.created_at,c.last_seq,c.updated_at,c.archived_at,t.title,
			b.id,b.kind,b.project_id,b.name,b.avatar,b.persona,b.perm_version,b.profile_version,b.created_at,b.updated_at,b.archived_at
			FROM conversations c JOIN threads t ON t.id=c.thread_id JOIN bots b ON b.id=c.bot_id WHERE c.id=?`, c.ID).
			Scan(&c.ThreadID, &c.ParentID, &c.CreatedAt, &c.LastSeq, &c.UpdatedAt, &c.ArchivedAt, &v.Title,
				&b.ID, &b.Kind, &b.ProjectID, &b.Name, &avatar, &b.Persona, &b.PermVersion, &b.ProfileVersion, &b.CreatedAt, &b.UpdatedAt, &b.ArchivedAt)
		if err != nil {
			return out, err
		}
		// Neither the agent view nor the envelope contains ACP transport IDs.
		b.Avatar = json.RawMessage(avatar)
		*b = botProfile(*b)
		v.Conversation, v.ProjectID = c, b.ProjectID
		v.Archived = c.ArchivedAt != 0 || b.ArchivedAt != 0
		agent, err := s.BotAgents.Conversations.AgentConversation(ctx, tx, c)
		if err != nil || agent == nil {
			return out, err
		}
		if agent.TaskID != c.SubjectID || agent.ID == "" {
			return out, store.ErrNotFound
		}
		view := *agent
		v.Agent = &view
		v.Agent.DeliveryModes = botArray(v.Agent.DeliveryModes)
		v.Agent.DefaultDelivery = botchat.DefaultAgentDelivery(v.Agent.DeliveryModes)
		v.ReadOnly = v.Archived || len(v.Agent.DeliveryModes) == 0
		if v.Archived {
			v.Agent.DeliveryModes, v.Agent.DefaultDelivery = []string{}, ""
			v.Agent.CanStop, v.Agent.DelegationID = false, ""
		}
		if err := tx.QueryRowContext(ctx, `SELECT
			(SELECT count(*) FROM bot_inbox i JOIN bot_messages m ON m.id=i.message_id
			 WHERE m.conversation_id=? AND i.recipient='user' AND i.copy=0 AND i.state IN ('sending','delivered')),
			(SELECT count(*) FROM bot_todos WHERE conversation_id=? AND closed_at=0),
			(SELECT count(*) FROM bot_work_leases WHERE task_id=? AND kind='execution' AND state<>'released')`,
			c.ID, c.ID, c.SubjectID).Scan(&v.Unread, &v.NeedsUser, &v.Running); err != nil {
			return out, err
		}
		var latest messageExcerpt
		if err := tx.QueryRowContext(ctx, `SELECT m.id,m.event_seq,b.kind,m.content,m.created_at FROM bot_messages b
			JOIN messages m ON m.id=b.id WHERE b.conversation_id=? ORDER BY m.event_seq DESC LIMIT 1`, c.ID).
			Scan(&latest.ID, &latest.Seq, &latest.Kind, &latest.Body, &latest.At); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return out, err
		}
		if latest.ID != "" {
			latest.Body = excerpt(latest.Body)
			v.Last = &latest
		}
		out.Children = []conversationView{}
		return out, nil
	})
	if err != nil {
		botError(w, err)
		return true
	}
	if out.Conversation.Agent == nil {
		return false
	}
	out.LastSeq = seq
	writeJSON(w, http.StatusOK, out)
	return true
}

func (s *Server) agentAskOutcome(ctx context.Context, c store.Conversation, m store.ConversationMessage) (expiredOutcome, closedReason string, err error) {
	if !s.browserBotAgents(ctx) || c.Kind != "agent" || m.BotKind != "ask" || m.Legacy {
		return "", "", nil
	}
	// A closed ledger entry also covers revocation; only the committed
	// removal of this question's todo can say it was closed by stop.
	err = s.log.Store.DB().QueryRowContext(ctx, `SELECT
		CASE WHEN q.state='expired' THEN `+askExpirySQL+` ELSE '' END,
		CASE WHEN q.state='closed' THEN COALESCE((SELECT json_extract(e.payload,'$.reason_code')
		 FROM bot_todos t JOIN events e ON e.ts=t.closed_at AND e.seq>json_extract(q.record,'$.TerminalSeq')
		 WHERE t.kind='ask' AND t.source_id=q.message_id AND t.message_id=q.message_id AND t.conversation_id=a.conversation_id AND t.closed_at>0
		 AND e.type=? AND e.actor=? AND json_extract(e.payload,'$.kind')=t.kind AND json_extract(e.payload,'$.action')='remove'
		 AND json_extract(e.payload,'$.todo_id')=t.id AND json_extract(e.payload,'$.source_id')=t.source_id
		 AND json_extract(e.payload,'$.message_id')=t.message_id AND json_extract(e.payload,'$.conversation_id')=t.conversation_id
		 ORDER BY e.seq LIMIT 1),'') ELSE '' END
		FROM bot_agent_asks q JOIN bot_agent_sessions a ON a.id=q.agent_id
		WHERE q.message_id=? AND a.conversation_id=? AND q.state IN ('closed','expired')`,
		event.BotTodoChanged, event.ActorSystem, m.ID, c.ID).Scan(&expiredOutcome, &closedReason)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", nil
	}
	if closedReason != event.BotTodoReasonStopped {
		closedReason = ""
	}
	return expiredOutcome, closedReason, err
}

// A remind_once policy is not evidence of a reminder. Expiry and the
// actual notice (if any) commit together; check the owning bot's notice.
const askExpirySQL = `CASE WHEN EXISTS(SELECT 1 FROM bot_messages n
	JOIN conversations owner ON owner.id=n.conversation_id AND owner.kind='main' AND owner.bot_id=a.bot_id
	WHERE n.sender='system' AND json_extract(n.flags,'$.agent_ask_id')=q.message_id
	AND json_extract(n.flags,'$.agent_ask_remind')=1) THEN 'reminded' ELSE 'closed' END`

func expiredAgentTodos(ctx context.Context, db botQuery, botID string, after todoCursor, limit int) ([]botTodoView, error) {
	rows, err := db.QueryContext(ctx, `SELECT t.id,t.kind,t.source_id,c.bot_id,t.conversation_id,t.message_id,t.created_at,
		m.content,q.deadline,`+askExpirySQL+`
		FROM bot_agent_asks q JOIN bot_agent_sessions a ON a.id=q.agent_id
		JOIN bot_todos t ON t.kind='ask' AND t.source_id=q.message_id AND t.message_id=q.message_id AND t.conversation_id=a.conversation_id
		JOIN conversations c ON c.id=a.conversation_id AND c.kind='agent' AND c.bot_id=a.bot_id AND c.subject_id=a.task_id
		JOIN conversation_members u ON u.conversation_id=c.id AND u.participant='user'
		JOIN messages m ON m.id=q.message_id
		WHERE q.state='expired' AND t.closed_at>0 AND (?='' OR c.bot_id=?)
		AND (?='' OR t.created_at<? OR t.created_at=? AND t.id>?) ORDER BY t.created_at DESC,t.id LIMIT ?`,
		botID, botID, after.ID, after.At, after.At, after.ID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []botTodoView
	for rows.Next() {
		var v botTodoView
		if err := rows.Scan(&v.ID, &v.Kind, &v.SourceID, &v.BotID, &v.ConversationID, &v.MessageID, &v.CreatedAt,
			&v.Title, &v.Deadline, &v.ExpiredOutcome); err != nil {
			return nil, err
		}
		v.Title = excerpt(v.Title)
		out = append(out, v)
	}
	return out, rows.Err()
}
