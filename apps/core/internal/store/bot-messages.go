package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
)

// LiveConversationPart is the timeline position after all read-only parts.
const LiveConversationPart = 1<<31 - 1

type ConversationPosition struct {
	Part int   `json:"part"`
	Seq  int64 `json:"seq"`
}

type ConversationMessage struct {
	Message
	ConversationID    string               `json:"conversation_id"`
	Position          ConversationPosition `json:"position"`
	Legacy            bool                 `json:"legacy"`
	From              string               `json:"from"`
	Origin            string               `json:"-"`
	BotKind           string               `json:"bot_kind"`
	Refs              []string             `json:"refs"`
	ReplyToID         string               `json:"reply_to_id,omitempty"`
	OriginalMessageID string               `json:"original_message_id,omitempty"`
	QuoteID           string               `json:"quote_id,omitempty"`
	About             []event.BotObject    `json:"about"`
	Flags             json.RawMessage      `json:"flags,omitempty"`
	Urgent            bool                 `json:"urgent"`
	Wait              bool                 `json:"wait"`
	Deadline          int64                `json:"deadline,omitempty"`
	ExpiresAction     string               `json:"on_expire,omitempty"`
	Delivery          string               `json:"delivery,omitempty"`
	HandoffBy         string               `json:"handoff_by,omitempty"`
	DelegationID      string               `json:"delegation_id,omitempty"`
	ClientKey         string               `json:"client_message_id,omitempty"`
}

// Within the live backing thread, un-enveloped messages are legacy history.
// They can be read, but are never treated as instructions by a bot loop.
const conversationMessagesQuery = `WITH parts AS (
 SELECT thread_id,` + "2147483647" + ` AS part,NULL AS cutoff FROM conversations WHERE id=?
 UNION ALL SELECT thread_id,position,cutoff_seq FROM conversation_legacy_parts WHERE conversation_id=?
 ) SELECT m.id,m.thread_id,COALESCE(root.role,m.role),COALESCE(root.content,m.content),m.error,m.reply_to,m.kind,m.event_seq,m.created_at,
 m.context,COALESCE(root.attachments,m.attachments),m.source,m.tools,m.topic_id,m.task_id,
 p.part,b.id IS NULL,COALESCE(b.sender,CASE m.role WHEN 'user' THEN 'user' ELSE 'system' END),COALESCE(b.origin,'legacy'),
 COALESCE(b.kind,'chat'),m.ref_ids,COALESCE(m.bot_reply_id,''),COALESCE(m.original_message_id,''),COALESCE(m.quote_id,''),
 COALESCE(b.about,'[]'),COALESCE(b.flags,'{}'),COALESCE(b.urgent,0),COALESCE(b.wait,0),COALESCE(b.deadline,0),
 COALESCE(b.expires_action,''),COALESCE(b.delivery,''),COALESCE(b.handoff_by,''),COALESCE(b.delegation_id,''),COALESCE(b.client_key,'')
 FROM parts p JOIN messages m ON m.thread_id=p.thread_id LEFT JOIN messages root ON root.id=m.original_message_id
 LEFT JOIN bot_messages b ON b.id=m.id WHERE (p.cutoff IS NULL OR m.event_seq<=p.cutoff)`

func scanConversationMessage(row botRow, conversationID string) (ConversationMessage, error) {
	m := ConversationMessage{ConversationID: conversationID}
	var refs, about, flags string
	err := scanMessage(row, &m.Message, &m.Position.Part, &m.Legacy, &m.From, &m.Origin,
		&m.BotKind, &refs, &m.ReplyToID, &m.OriginalMessageID, &m.QuoteID, &about, &flags, &m.Urgent, &m.Wait,
		&m.Deadline, &m.ExpiresAction, &m.Delivery, &m.HandoffBy, &m.DelegationID, &m.ClientKey)
	if err != nil {
		return m, botNotFound(err)
	}
	if err := json.Unmarshal([]byte(refs), &m.Refs); err != nil {
		return m, err
	}
	if err := json.Unmarshal([]byte(about), &m.About); err != nil {
		return m, err
	}
	m.Flags, m.Position.Seq = json.RawMessage(flags), m.Seq
	return m, nil
}

// ResolveMessage loads a message only in the specified conversation, including
// its frozen legacy parts. For an approved alias it resolves body/attachments
// from the root, keeping the alias's own ID and position. This is a storage
// lookup; HTTP and tool callers must authorize access to the conversation.
func (s *Store) ResolveMessage(ctx context.Context, conversationID, messageID string) (ConversationMessage, error) {
	return resolveMessage(ctx, s.db, conversationID, messageID)
}

func (w *Writer) ResolveMessage(conversationID, messageID string) (ConversationMessage, error) {
	return resolveMessage(w.ctx, w.tx, conversationID, messageID)
}

func resolveMessage(ctx context.Context, q botQuerier, conversationID, messageID string) (ConversationMessage, error) {
	return scanConversationMessage(q.QueryRowContext(ctx, conversationMessagesQuery+` AND m.id=?`, conversationID, conversationID, messageID), conversationID)
}

// ResolveBotQuote reuses the checked quote association, never a caller's raw
// root ID. It returns body/attachments without widening general read access.
func (s *Store) ResolveBotQuote(ctx context.Context, conversationID, messageID string) (Message, error) {
	var quote Message
	err := scanMessage(s.db.QueryRowContext(ctx, `SELECT q.id,q.thread_id,q.role,q.content,q.error,q.reply_to,q.kind,q.event_seq,q.created_at,q.context,q.attachments,q.source,q.tools,q.topic_id,q.task_id
	 FROM bot_messages b JOIN messages m ON m.id=b.id JOIN messages q ON q.id=m.quote_id WHERE b.conversation_id=? AND m.id=?`, conversationID, messageID), &quote)
	if err != nil {
		return Message{}, botNotFound(err)
	}
	return Message{ID: quote.ID, Content: quote.Content, Attachments: quote.Attachments}, nil
}

// ConversationMessages applies a timeline cursor, then returns the selected page
// oldest first. It searches both unresolved roots and live history by body.
func (s *Store) ConversationMessages(ctx context.Context, conversationID string, before *ConversationPosition, query string, limit int) ([]ConversationMessage, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	where := conversationMessagesQuery
	args := []any{conversationID, conversationID}
	if before != nil {
		where += ` AND (p.part,m.event_seq)<(?,?)`
		args = append(args, before.Part, before.Seq)
	}
	if terms := searchTerms(query); len(terms) > 0 {
		var conditions []string
		for _, term := range terms {
			conditions = append(conditions, `instr(lower(COALESCE(root.content,m.content)),?)>0`)
			args = append(args, term)
		}
		where += ` AND (` + strings.Join(conditions, ` OR `) + `)`
	} else if strings.TrimSpace(query) != "" {
		return []ConversationMessage{}, nil
	}
	rows, err := s.db.QueryContext(ctx, where+` ORDER BY p.part DESC,m.event_seq DESC LIMIT ?`, append(args, limit)...)
	if err != nil {
		return nil, err
	}
	out := []ConversationMessage{}
	err = collectRows(rows, func(r *sql.Rows) error {
		m, err := scanConversationMessage(r, conversationID)
		if err == nil {
			out = append(out, m)
		}
		return err
	})
	slices.Reverse(out)
	return out, err
}

// ConversationMessagesAfter reads the live part for context assembly. The
// caller selects its snapshot cutoff and decides which legacy data it can use.
func (s *Store) ConversationMessagesAfter(ctx context.Context, conversationID string, after, through int64) ([]ConversationMessage, error) {
	rows, err := s.db.QueryContext(ctx, conversationMessagesQuery+` AND p.cutoff IS NULL AND m.event_seq>? AND (?=0 OR m.event_seq<=?) ORDER BY m.event_seq`, conversationID, conversationID, after, through, through)
	if err != nil {
		return nil, err
	}
	out := []ConversationMessage{}
	err = collectRows(rows, func(r *sql.Rows) error {
		m, err := scanConversationMessage(r, conversationID)
		if err == nil {
			out = append(out, m)
		}
		return err
	})
	return out, err
}

// BotMessageByClientKey looks up a committed send; the request hash is only
// for comparison inside the server. A retry must not be routed again.
func (w *Writer) BotMessageByClientKey(sender, key string) (msg ConversationMessage, requestHash string, err error) {
	var conv, messageID string
	err = w.tx.QueryRowContext(w.ctx, `SELECT conversation_id,id,COALESCE(request_hash,'') FROM bot_messages WHERE sender=? AND client_key=?`, sender, key).Scan(&conv, &messageID, &requestHash)
	if err != nil {
		return msg, "", botNotFound(err)
	}
	msg, err = resolveMessage(w.ctx, w.tx, conv, messageID)
	return
}

// AppendBotMessage commits the base message, validated routes and the public
// invalidation in one writer callback. It returns base then public event seq.
// The base event must have the same message ID and backing thread as routed.
func (w *Writer) AppendBotMessage(base event.Event, routed event.BotMessageRoutedPayload) (int64, int64, error) {
	if !w.botChat {
		return 0, 0, ErrBotChatDisabled
	}
	if base.Type != event.MessageUser && base.Type != event.MessageAssistant {
		return 0, 0, ErrBotConflict
	}
	var payload event.MessagePayload
	if err := base.Decode(&payload); err != nil {
		return 0, 0, err
	}
	if payload.MessageID == "" || payload.MessageID != routed.MessageID {
		return 0, 0, ErrBotConflict
	}
	saved, err := w.Append(base)
	if err != nil {
		return 0, 0, err
	}
	if _, err := w.appendBotEvent(event.BotMessageRouted, base.ThreadID, base.TS, routed); err != nil {
		return 0, 0, err
	}
	for i := len(w.events) - 1; i >= 0 && w.events[i].Seq > saved.Seq; i-- {
		if w.events[i].Type == event.BotMessageCreated {
			return saved.Seq, w.events[i].Seq, nil
		}
	}
	return 0, 0, ErrBotConflict
}

func projectBotMessage(w *Writer, ev event.Event) error {
	var p event.BotMessageRoutedPayload
	if err := ev.Decode(&p); err != nil {
		return err
	}
	c, err := scanConversation(w.tx.QueryRowContext(w.ctx, `SELECT `+conversationCols+` FROM conversations WHERE id=?`, p.ConversationID))
	if err != nil {
		return err
	}
	if c.ArchivedAt != 0 || ev.ThreadID != c.ThreadID || len(p.Refs) > 16 || (p.ClientKey == "") != (p.RequestHash == "") {
		return ErrBotConflict
	}
	if err := w.checkAgentMessage(c, p); err != nil {
		return err
	}
	var seq int64
	var actor, body, attachments string
	var typ event.Type
	if err := w.tx.QueryRowContext(w.ctx, `SELECT m.event_seq,e.actor,e.type,m.content,m.attachments FROM messages m JOIN events e ON e.seq=m.event_seq WHERE m.id=? AND m.thread_id=?`, p.MessageID, c.ThreadID).
		Scan(&seq, &actor, &typ, &body, &attachments); err != nil {
		return botNotFound(err)
	}
	if p.Origin == "user" {
		if p.From != "user" || (p.OriginalMessageID == "" && (actor != event.ActorUser || typ != event.MessageUser)) {
			return ErrBotConflict
		}
	} else if p.From == "user" || p.HandoffBy != "" || p.OriginalMessageID != "" ||
		p.Origin == "bot" && !(strings.HasPrefix(p.From, "bot:") && botParticipant(p.From)) ||
		p.Origin == "agent" && !(strings.HasPrefix(p.From, "agent:") && botParticipant(p.From)) {
		return ErrBotConflict
	}
	if p.Kind == "ask" && (p.Deadline <= ev.TS || p.ExpiresAction != "close" && p.ExpiresAction != "remind_once") {
		return ErrBotConflict
	}
	if p.OriginalMessageID != "" {
		if p.HandoffBy != event.BotSupervisorID || c.BotID == event.BotSupervisorID || c.Kind != "main" || body != "" || attachments != "" {
			return ErrBotConflict
		}
		if err := requireUserRoot(w, p.OriginalMessageID, "bot:"+event.BotSupervisorID); err != nil {
			return err
		}
		// The alias is stored as an assistant event with no body, but is
		// a verified user input in the destination conversation.
		var original, topic string
		var at int64
		if err := w.tx.QueryRowContext(w.ctx, `SELECT root.content,alias.topic_id,alias.created_at
		 FROM messages root JOIN messages alias ON alias.id=? WHERE root.id=?`, p.MessageID, p.OriginalMessageID).Scan(&original, &topic, &at); err != nil {
			return err
		}
		if topic == "" {
			base := event.Event{Seq: seq, TS: at, ThreadID: c.ThreadID}
			topic, err = topicOfMessage(w, base, p.MessageID, "user", p.Kind, "", "", original)
			if err != nil {
				return err
			}
			if _, err := w.tx.ExecContext(w.ctx, `UPDATE messages SET topic_id=? WHERE id=?`, topic, p.MessageID); err != nil {
				return err
			}
		}
	} else if p.HandoffBy != "" {
		return ErrBotConflict
	}
	if p.QuoteID != "" {
		if p.Kind != "delegate" || p.QuoteID == p.MessageID {
			return ErrBotConflict
		}
		var aliases bool
		if err := w.tx.QueryRowContext(w.ctx, `SELECT EXISTS(SELECT 1 FROM messages m JOIN bot_messages b ON b.id=m.id
		 JOIN bot_inbox i ON i.message_id=b.id WHERE m.original_message_id=? AND b.origin='user' AND i.copy=0 AND i.authority='instruction' AND i.recipient=?)`, p.QuoteID, p.From).Scan(&aliases); err != nil {
			return err
		}
		if !aliases {
			if err := requireUserRoot(w, p.QuoteID, p.From); err != nil {
				return err
			}
		}
	}
	for _, ref := range p.Refs {
		if ref == p.MessageID || ref == "" {
			return ErrBotConflict
		}
		if ref == p.ReplyToID {
			continue // verified as an actual inbound route below
		}
		if err := checkBotReference(w, c, ref); err != nil {
			return err
		}
	}
	if p.ReplyToID != "" {
		var target string
		if err := w.tx.QueryRowContext(w.ctx, `SELECT b.sender FROM bot_messages b JOIN bot_inbox i ON i.message_id=b.id
		 WHERE b.id=? AND i.recipient=? AND i.copy=0`, p.ReplyToID, p.From).Scan(&target); err != nil {
			return botNotFound(err)
		}
		if !slices.ContainsFunc(p.Routes, func(r event.BotRoute) bool { return !r.Copy && r.Recipient == target }) {
			return ErrBotConflict
		}
	}
	refs, _ := json.Marshal(nonNilSlice(p.Refs))
	if p.About == nil {
		p.About = []event.BotObject{}
	}
	about, _ := json.Marshal(p.About)
	if _, err := w.tx.ExecContext(w.ctx, `UPDATE messages SET ref_ids=?,original_message_id=?,quote_id=?,bot_reply_id=? WHERE id=?`,
		string(refs), null(p.OriginalMessageID), null(p.QuoteID), null(p.ReplyToID), p.MessageID); err != nil {
		return err
	}
	if _, err := w.tx.ExecContext(w.ctx, `INSERT INTO bot_messages(id,conversation_id,message_seq,sender,kind,origin,about,flags,urgent,wait,deadline,expires_action,delivery,handoff_by,client_key,request_hash)
	 VALUES(?,?,?,?,?,?,?,?,?,?,NULLIF(?,0),?,?,?,?,?)`, p.MessageID, c.ID, seq, p.From, p.Kind, p.Origin,
		string(about), botJSON(p.Flags, "{}"), p.Urgent, p.Wait, p.Deadline, null(p.ExpiresAction), null(p.Delivery), null(p.HandoffBy), null(p.ClientKey), null(p.RequestHash)); err != nil {
		return err
	}
	to := []string{}
	for _, r := range p.Routes {
		if !botParticipant(r.Recipient) || r.Recipient == p.From || !validBotRouteAuthority(p, c, r) ||
			p.OriginalMessageID != "" && (!r.Copy && r.Recipient != "bot:"+c.BotID) {
			return ErrBotConflict
		}
		var member bool
		if err := w.tx.QueryRowContext(w.ctx, `SELECT EXISTS(SELECT 1 FROM conversation_members WHERE conversation_id=? AND participant=?)`, c.ID, r.Recipient).Scan(&member); err != nil || !member {
			return errOrConflict(err)
		}
		var state any
		if !r.Copy {
			state = "sending"
			to = append(to, r.Recipient)
		}
		if _, err := w.tx.ExecContext(w.ctx, `INSERT INTO bot_inbox(message_id,recipient,copy,authority,message_seq,ready_at,state) VALUES(?,?,?,?,?,?,?)`,
			p.MessageID, r.Recipient, r.Copy, r.Authority, seq, max(ev.TS, r.ReadyAt), state); err != nil {
			return err
		}
	}
	if p.OriginalMessageID != "" && len(to) != 1 {
		return ErrBotConflict
	}
	if _, err := w.tx.ExecContext(w.ctx, `UPDATE conversations SET last_seq=max(last_seq,?),updated_at=max(updated_at,?) WHERE id=? OR id=?`, seq, ev.TS, c.ID, c.ParentID); err != nil {
		return err
	}
	var flags struct {
		Presentation string `json:"presentation"`
	}
	if len(p.Flags) != 0 {
		if err := json.Unmarshal(p.Flags, &flags); err != nil {
			return err
		}
	}
	if flags.Presentation == "" {
		flags.Presentation = "bubble"
	}
	return w.queueBotPublic(event.BotMessageCreated, ev.ThreadID, ev.TS, event.BotMessageCreatedPayload{
		ConversationID: c.ID, BotID: c.BotID, MessageID: p.MessageID, MessageSeq: seq, Kind: p.Kind, From: p.From, To: to,
		ClientMessageID: p.ClientKey, Presentation: flags.Presentation, About: p.About,
	})
}

// This is a storage invariant, not a replacement for delivery policy. In
// particular an authority label is never enough to authorize a delegation.
func validBotRouteAuthority(p event.BotMessageRoutedPayload, c Conversation, r event.BotRoute) bool {
	if r.Copy {
		return r.Authority == "data"
	}
	if p.Origin == "user" {
		return r.Authority == "instruction"
	}
	if r.Authority == "data" {
		return true
	}
	if r.Authority != "instruction" || p.Origin != "bot" || p.Kind != "delegate" && p.Kind != "steer" && p.Kind != "stop" {
		return false
	}
	return p.From == "bot:"+event.BotSupervisorID && c.BotID != event.BotSupervisorID && r.Recipient == "bot:"+c.BotID ||
		p.From == "bot:"+c.BotID && c.Kind == "agent" && strings.HasPrefix(r.Recipient, "agent:")
}

func requireUserRoot(w *Writer, id, recipient string) error {
	var ok bool
	err := w.tx.QueryRowContext(w.ctx, `SELECT EXISTS(SELECT 1 FROM messages m JOIN events e ON e.seq=m.event_seq
	 JOIN bot_messages b ON b.id=m.id JOIN bot_inbox i ON i.message_id=m.id
	 WHERE m.id=? AND m.original_message_id IS NULL AND e.type='message.user' AND e.actor='user' AND b.origin='user' AND b.sender='user'
	 AND i.recipient=? AND i.copy=0 AND i.authority='instruction')`, id, recipient).Scan(&ok)
	if err != nil || !ok {
		return errOrConflict(err)
	}
	return nil
}

func checkBotReference(w *Writer, c Conversation, id string) error {
	var ok bool
	err := w.tx.QueryRowContext(w.ctx, `SELECT EXISTS(SELECT 1 FROM messages m WHERE m.id=? AND (
	 EXISTS(SELECT 1 FROM conversations x WHERE x.bot_id=? AND x.thread_id=m.thread_id) OR
	 EXISTS(SELECT 1 FROM conversation_legacy_parts l JOIN conversations x ON x.id=l.conversation_id
	  WHERE x.bot_id=? AND l.thread_id=m.thread_id AND m.event_seq<=l.cutoff_seq) OR
	 EXISTS(SELECT 1 FROM bot_messages b JOIN bot_inbox i ON i.message_id=b.id
	  WHERE b.id=m.id AND (b.sender=? OR i.recipient=?))))`, id, c.BotID, c.BotID, "bot:"+c.BotID, "bot:"+c.BotID).Scan(&ok)
	if err != nil {
		return err
	}
	if !ok {
		return ErrNotFound
	}
	return nil
}

func (s *Store) BotMessageConversation(ctx context.Context, messageID string) (string, error) {
	var id string
	err := s.db.QueryRowContext(ctx, `SELECT conversation_id FROM bot_messages WHERE id=?`, messageID).Scan(&id)
	return id, botNotFound(err)
}

func (s *Store) BotHandoff(ctx context.Context, conversationID, originalID string) (ConversationMessage, error) {
	return botHandoff(ctx, s.db, conversationID, originalID)
}

func (w *Writer) BotHandoff(conversationID, originalID string) (ConversationMessage, error) {
	return botHandoff(w.ctx, w.tx, conversationID, originalID)
}

func botHandoff(ctx context.Context, q botQuerier, conversationID, originalID string) (ConversationMessage, error) {
	return scanConversationMessage(q.QueryRowContext(ctx, conversationMessagesQuery+` AND m.original_message_id=?`, conversationID, conversationID, originalID), conversationID)
}

func (s *Store) BotMessageCreatedSeq(ctx context.Context, messageID string) (int64, error) {
	return botMessageCreatedSeq(ctx, s.db, messageID)
}

func (w *Writer) BotMessageCreatedSeq(messageID string) (int64, error) {
	return botMessageCreatedSeq(w.ctx, w.tx, messageID)
}

func botMessageCreatedSeq(ctx context.Context, q botQuerier, messageID string) (int64, error) {
	var seq int64
	err := q.QueryRowContext(ctx, `SELECT e.seq FROM bot_messages b JOIN conversations c ON c.id=b.conversation_id
	 JOIN events e ON e.thread_id=c.thread_id AND e.seq>b.message_seq WHERE b.id=? AND e.type=? AND json_extract(e.payload,'$.message_id')=? ORDER BY e.seq LIMIT 1`, messageID, event.BotMessageCreated, messageID).Scan(&seq)
	return seq, botNotFound(err)
}

// BotInboxEntry keeps per-route authority separate from the sender or message.
type BotInboxEntry struct {
	MessageID, ConversationID string
	MessageSeq, ReadyAt       int64
	Copy                      bool
	ProcessedAt               int64
	Receipt                   event.BotReceipt
}

const botInboxCols = `i.message_id,b.conversation_id,i.message_seq,i.ready_at,i.copy,COALESCE(i.processed_at,0),i.recipient,i.authority,
 COALESCE(i.state,''),COALESCE(i.delivered_at,0),COALESCE(i.read_at,0),COALESCE(i.replied_at,0),COALESCE(i.reply_message_id,''),i.session_lost,i.reason`

func scanBotInbox(row botRow) (BotInboxEntry, error) {
	var v BotInboxEntry
	r := &v.Receipt
	err := row.Scan(&v.MessageID, &v.ConversationID, &v.MessageSeq, &v.ReadyAt, &v.Copy, &v.ProcessedAt, &r.Recipient, &r.Authority, &r.State,
		&r.DeliveredAt, &r.ReadAt, &r.RepliedAt, &r.ReplyMessageID, &r.SessionLost, &r.Reason)
	return v, botNotFound(err)
}

func botInboxRows(ctx context.Context, q botQuerier, where string, args ...any) ([]BotInboxEntry, error) {
	rows, err := q.QueryContext(ctx, `SELECT `+botInboxCols+` FROM bot_inbox i JOIN bot_messages b ON b.id=i.message_id `+where, args...)
	if err != nil {
		return nil, err
	}
	out := []BotInboxEntry{}
	err = collectRows(rows, func(row *sql.Rows) error {
		i, err := scanBotInbox(row)
		if err == nil {
			out = append(out, i)
		}
		return err
	})
	return out, err
}

func (s *Store) BotMessageRoutes(ctx context.Context, messageID string) ([]BotInboxEntry, error) {
	return botInboxRows(ctx, s.db, `WHERE i.message_id=? ORDER BY i.recipient`, messageID)
}

// BotInbox only returns unprocessed messages. Sending rows are included so
// the delivery pump can recover them; only a delivered row may be consumed.
func (s *Store) BotInbox(ctx context.Context, recipient string, through int64, limit int) ([]BotInboxEntry, error) {
	return botInboxRows(ctx, s.db, `JOIN conversations c ON c.id=b.conversation_id WHERE i.recipient=? AND i.processed_at IS NULL AND c.archived_at=0
	 AND (i.state IS NULL OR i.state<>'undelivered') AND (?=0 OR ready_at<=?) ORDER BY b.urgent DESC,i.ready_at,i.message_seq LIMIT ?`, recipient, through, through, limit)
}

func (s *Store) BotReadCursor(ctx context.Context, conversationID, recipient string) (seq int64, unread int, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT cm.read_seq,(SELECT count(*) FROM bot_inbox i JOIN bot_messages b ON b.id=i.message_id
	 WHERE b.conversation_id=cm.conversation_id AND i.recipient=cm.participant AND i.copy=0 AND i.state IN ('sending','delivered'))
	 FROM conversation_members cm WHERE cm.conversation_id=? AND cm.participant=?`, conversationID, recipient).Scan(&seq, &unread)
	return seq, unread, botNotFound(err)
}

func receiptRank(state string) int {
	switch state {
	case "sending":
		return 1
	case "delivered":
		return 2
	case "read":
		return 3
	case "replied":
		return 4
	}
	return 0
}

// RecordBotReceipt emits only a real per-recipient transition. D supplies
// the verified delivery result, or a reply message already in this transaction.
func (w *Writer) RecordBotReceipt(messageID, recipient, state, replyID string, sessionLost bool, at int64) error {
	return w.recordBotReceipt(messageID, recipient, state, replyID, sessionLost, at, false)
}

func (w *Writer) recordBotReceipt(messageID, recipient, state, replyID string, sessionLost bool, at int64, queue bool) error {
	v, err := scanBotInbox(w.tx.QueryRowContext(w.ctx, `SELECT `+botInboxCols+` FROM bot_inbox i JOIN bot_messages b ON b.id=i.message_id WHERE i.message_id=? AND i.recipient=?`, messageID, recipient))
	if err != nil {
		return err
	}
	r := v.Receipt
	if v.Copy || receiptRank(state) == 0 || at <= 0 {
		return ErrBotConflict
	}
	if r.State == "undelivered" || receiptRank(state) <= receiptRank(r.State) && (!sessionLost || r.SessionLost) {
		return nil
	}
	if receiptRank(state) > receiptRank(r.State) {
		r.State = state
		if r.DeliveredAt == 0 && receiptRank(state) >= 2 {
			r.DeliveredAt = at
		}
		if r.ReadAt == 0 && receiptRank(state) >= 3 {
			r.ReadAt = max(at, r.DeliveredAt)
		}
		if state == "replied" {
			r.RepliedAt, r.ReplyMessageID = max(at, r.ReadAt), replyID
		}
	}
	r.SessionLost = r.SessionLost || sessionLost
	p := event.BotMessageReceiptPayload{ConversationID: v.ConversationID, MessageID: messageID, MessageSeq: v.MessageSeq, Receipt: r}
	if queue {
		return w.queueBotPublic(event.BotMessageReceipt, "", at, p)
	}
	_, err = w.appendBotEvent(event.BotMessageReceipt, "", at, p)
	return err
}

func projectBotReceipt(w *Writer, ev event.Event) error {
	var p event.BotMessageReceiptPayload
	if err := ev.Decode(&p); err != nil {
		return err
	}
	r := p.Receipt
	v, err := scanBotInbox(w.tx.QueryRowContext(w.ctx, `SELECT `+botInboxCols+` FROM bot_inbox i JOIN bot_messages b ON b.id=i.message_id WHERE i.message_id=? AND i.recipient=?`, p.MessageID, r.Recipient))
	if err != nil {
		return err
	}
	rank := receiptRank(r.State)
	old := v.Receipt
	if v.Copy || v.ConversationID != p.ConversationID || v.MessageSeq != p.MessageSeq || r.Authority != old.Authority || !validReceiptState(old, r) ||
		old.DeliveredAt != 0 && r.DeliveredAt != old.DeliveredAt || old.ReadAt != 0 && r.ReadAt != old.ReadAt ||
		old.RepliedAt != 0 && r.RepliedAt != old.RepliedAt || old.ReplyMessageID != "" && r.ReplyMessageID != old.ReplyMessageID || old.SessionLost && !r.SessionLost ||
		(rank >= 2) != (r.DeliveredAt > 0) || (rank >= 3) != (r.ReadAt > 0) || (rank == 4) != (r.RepliedAt > 0 && r.ReplyMessageID != "") ||
		r.ReadAt != 0 && r.ReadAt < r.DeliveredAt || r.RepliedAt != 0 && r.RepliedAt < r.ReadAt {
		return ErrBotConflict
	}
	if r.State != "undelivered" {
		if err := w.checkAgentReceipt(ev, v, r); err != nil {
			return err
		}
	}
	if r.State == "replied" {
		var ok bool
		if err := w.tx.QueryRowContext(w.ctx, `SELECT EXISTS(SELECT 1 FROM messages m JOIN bot_messages b ON b.id=m.id
		 WHERE m.id=? AND b.sender=? AND m.bot_reply_id=? AND m.event_seq>?)`, r.ReplyMessageID, r.Recipient, p.MessageID, p.MessageSeq).Scan(&ok); err != nil || !ok {
			return errOrConflict(err)
		}
	}
	return requireBotRow(w.tx.ExecContext(w.ctx, `UPDATE bot_inbox SET state=?,delivered_at=NULLIF(?,0),read_at=NULLIF(?,0),replied_at=NULLIF(?,0),reply_message_id=?,session_lost=?,reason=? WHERE message_id=? AND recipient=?`,
		r.State, r.DeliveredAt, r.ReadAt, r.RepliedAt, null(r.ReplyMessageID), r.SessionLost, r.Reason, p.MessageID, r.Recipient))
}

// MarkBotConversationRead advances the workspace owner's cursor and receipt
// rows in one transaction. It never marks messages sent by the owner to bots.
func (w *Writer) MarkBotConversationRead(conversationID string, through, at int64) error {
	m, err := scanConversationMessage(w.tx.QueryRowContext(w.ctx, conversationMessagesQuery+` AND m.event_seq=?`, conversationID, conversationID, through), conversationID)
	if err != nil {
		return err
	}
	var previous int64
	if err := w.tx.QueryRowContext(w.ctx, `SELECT read_seq FROM conversation_members WHERE conversation_id=? AND participant='user'`, conversationID).Scan(&previous); err != nil {
		return botNotFound(err)
	}
	if m.Seq <= previous {
		return nil
	}
	rows, err := botInboxRows(w.ctx, w.tx, `WHERE b.conversation_id=? AND i.recipient='user' AND i.copy=0 AND i.message_seq<=? AND i.state IN ('sending','delivered')`, conversationID, through)
	if err != nil {
		return err
	}
	for _, row := range rows {
		if err := w.RecordBotReceipt(row.MessageID, "user", "read", "", false, at); err != nil {
			return err
		}
	}
	var unread int
	if err := w.tx.QueryRowContext(w.ctx, `SELECT count(*) FROM bot_inbox i JOIN bot_messages b ON b.id=i.message_id WHERE i.recipient='user' AND i.copy=0 AND b.conversation_id=? AND i.state IN ('sending','delivered')`, conversationID).Scan(&unread); err != nil {
		return err
	}
	_, err = w.appendBotEvent(event.BotConversationRead, m.ThreadID, at, event.BotConversationReadPayload{ConversationID: conversationID, Recipient: "user", ReadSeq: through, UnreadCount: unread})
	return err
}

func projectBotRead(w *Writer, ev event.Event) error {
	var p event.BotConversationReadPayload
	if err := ev.Decode(&p); err != nil {
		return err
	}
	if p.Recipient != "user" || p.ReadSeq <= 0 {
		return fmt.Errorf("invalid bot read cursor")
	}
	return requireBotRow(w.tx.ExecContext(w.ctx, `UPDATE conversation_members SET read_seq=max(read_seq,?) WHERE conversation_id=? AND participant=?`, p.ReadSeq, p.ConversationID, p.Recipient))
}

// IsBotMessage reports whether a base message belongs to a new routing
// envelope, including in a previously adopted topic thread.
func (s *Store) IsBotMessage(ctx context.Context, id string) (bool, error) {
	_, err := s.BotMessageConversation(ctx, id)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}
