package httpapi

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

func decodeFlags(raw json.RawMessage, flags *botchat.MessageFlags) error {
	if len(raw) == 0 {
		return nil
	}
	return json.Unmarshal(raw, flags)
}

type messageCursor struct {
	ConversationID string `json:"conversation_id"`
	Query          string `json:"query,omitempty"`
	store.ConversationPosition
}

type botPart struct {
	ID        string `json:"id"`
	Kind      string `json:"kind"`
	FirstSeq  int64  `json:"first_seq,omitempty"`
	Covers    int64  `json:"covers_up_to"`
	CreatedAt int64  `json:"created_at"`
	ReadOnly  bool   `json:"read_only"`
	Summary   string `json:"summary,omitempty"`
}

func (s *Server) botParts(ctx context.Context, c store.Conversation) ([]botPart, error) {
	rows, err := s.log.Store.DB().QueryContext(ctx, `SELECT p.thread_id,CASE p.kind WHEN 'meeting' THEN 'meeting' ELSE 'legacy' END,
		COALESCE((SELECT min(event_seq) FROM messages WHERE thread_id=p.thread_id AND event_seq<=p.cutoff_seq),0),p.cutoff_seq,t.created_at,''
		FROM conversation_legacy_parts p JOIN threads t ON t.id=p.thread_id WHERE p.conversation_id=? ORDER BY p.position`, c.ID)
	if err != nil {
		return nil, err
	}
	out := []botPart{}
	for rows.Next() {
		p := botPart{ReadOnly: true}
		if err := rows.Scan(&p.ID, &p.Kind, &p.FirstSeq, &p.Covers, &p.CreatedAt, &p.Summary); err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows, err = s.log.Store.DB().QueryContext(ctx, `SELECT e.id,g.covers_up_to,g.created_at,g.summary FROM thread_segments g
		JOIN events e ON e.seq=g.event_seq WHERE g.thread_id=? AND (g.segment<0)=(?='topic') ORDER BY g.covers_up_to,g.event_seq`, c.ThreadID, c.Kind)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		p := botPart{Kind: "compacted", ReadOnly: true}
		if err := rows.Scan(&p.ID, &p.Covers, &p.CreatedAt, &p.Summary); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *Server) aroundBotMessage(ctx context.Context, c store.Conversation, id string, limit int) ([]store.ConversationMessage, error) {
	st := s.log.Store
	anchor, err := st.ResolveMessage(ctx, c.ID, id)
	if err != nil {
		return nil, err
	}
	newer := []string{}
	if limit > 1 {
		rows, err := st.DB().QueryContext(ctx, `WITH parts AS (SELECT thread_id,2147483647 AS part,NULL AS cutoff FROM conversations WHERE id=?
			UNION ALL SELECT thread_id,position,cutoff_seq FROM conversation_legacy_parts WHERE conversation_id=?)
			SELECT m.id FROM parts p JOIN messages m ON m.thread_id=p.thread_id WHERE (p.cutoff IS NULL OR m.event_seq<=p.cutoff)
			AND (p.part,m.event_seq)>(?,?) ORDER BY p.part,m.event_seq LIMIT ?`, c.ID, c.ID, anchor.Position.Part, anchor.Seq, limit/2)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return nil, err
			}
			newer = append(newer, id)
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	var out []store.ConversationMessage
	if n := limit - len(newer) - 1; n > 0 {
		out, err = st.ConversationMessages(ctx, c.ID, &anchor.Position, "", n)
		if err != nil {
			return nil, err
		}
	}
	out = append(out, anchor)
	for _, id := range newer {
		m, err := st.ResolveMessage(ctx, c.ID, id)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, nil
}

func (s *Server) listBotMessages(w http.ResponseWriter, r *http.Request) {
	ctx, q := r.Context(), r.URL.Query()
	id, text, around, raw := r.PathValue("id"), q.Get("q"), q.Get("around"), q.Get("before")
	limit, err := botLimit(r)
	var cursor messageCursor
	if err != nil || len(text) > 1024 || (around != "" && (text != "" || raw != "")) ||
		(raw != "" && (parseBotCursor(raw, &cursor) != nil || cursor.ConversationID != id || cursor.Query != text || cursor.Part < 0 || cursor.Seq <= 0)) {
		botError(w, botchat.ErrInvalid)
		return
	}
	seq, ok := s.botWatermark(w, r)
	if !ok {
		return
	}
	c, err := s.userConversation(ctx, id)
	if err != nil {
		botError(w, err)
		return
	}
	var messages []store.ConversationMessage
	if around != "" {
		messages, err = s.aroundBotMessage(ctx, c, around, limit)
	} else {
		var before *store.ConversationPosition
		if raw != "" {
			before = &cursor.ConversationPosition
		}
		messages, err = s.log.Store.ConversationMessages(ctx, id, before, text, limit)
	}
	if err != nil {
		botError(w, err)
		return
	}
	out := make([]botMessageView, 0, len(messages))
	for _, m := range messages {
		view, err := s.botMessageView(ctx, c, m)
		if err != nil {
			botError(w, err)
			return
		}
		out = append(out, view)
	}
	parts, err := s.botParts(ctx, c)
	if err != nil {
		botError(w, err)
		return
	}
	questionEvents, err := s.log.Store.CollaborationQuestionEvents(ctx, c.ThreadID)
	if err != nil {
		botError(w, err)
		return
	}
	res := map[string]any{"messages": out, "parts": parts, "last_seq": seq, "question_events": questionEvents}
	if len(messages) > 0 && (len(messages) == limit || around != "") {
		pos := messages[0].Position
		older, err := s.log.Store.ConversationMessages(ctx, id, &pos, text, 1)
		if err != nil {
			botError(w, err)
			return
		}
		if len(older) > 0 {
			res["next_before"] = botCursor(messageCursor{ConversationID: id, Query: text, ConversationPosition: pos})
		}
	}
	writeJSON(w, 200, res)
}
