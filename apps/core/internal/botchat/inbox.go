package botchat

import (
	"context"
	"database/sql"
	"strings"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

const InfoGather = 3 * time.Second

// Terminal asks no longer wake a bot, without manufacturing a read receipt.
// Their independent expiry reminders can still be delivered once.
const openAgentAskNotice = `(COALESCE(json_extract(b.flags,'$.agent_ask_notice'),0)=0 OR (? AND (
	COALESCE(json_extract(b.flags,'$.agent_ask_remind'),0)=1 OR EXISTS(
	SELECT 1 FROM bot_todos t JOIN bot_messages q ON q.id=t.source_id WHERE t.kind='ask'
	AND q.id=json_extract(b.flags,'$.agent_ask_id') AND t.closed_at=0 AND q.deadline>? AND NOT EXISTS(SELECT 1 FROM bot_collaboration_questions p4 WHERE p4.source_id=q.id)) OR EXISTS(
 SELECT 1 FROM bot_collaboration_questions p4 WHERE p4.source_id=json_extract(b.flags,'$.agent_ask_id') AND p4.state='open'
 AND i.recipient='bot:'||p4.holder))))`

func inboxRoute(actor, to Actor, route Route, kind MessageKind, urgent bool, at time.Time, parent Actor) event.BotRoute {
	ready := at
	if kind == KindInfo && to.Kind == ActorBot && !urgent {
		ready = ready.Add(InfoGather)
	}
	return event.BotRoute{Recipient: participant(to), Authority: string(ClassifyAuthority(Delivery{
		Actor: actor, Recipient: to, Parent: parent, Route: route, Kind: kind,
	})), Copy: route == RouteCC, ReadyAt: ready.UnixMilli()}
}

// DeliverInbox advances durable sending rows to delivered in a separate
// transaction. It is safe to run on startup, on a wake signal or repeatedly
// after a missed signal. A delivery says nothing about reading or processing.
func (r *Router) DeliverInbox(ctx context.Context, recipient string) error {
	if recipient != "user" && (!strings.HasPrefix(recipient, "bot:") || !validDestination(recipient)) {
		return ErrInvalid
	}
	return r.deliver(ctx, recipient)
}

// DeliverPending is the workspace delivery pump. It runs even without a model;
// only the bot loop can claim inputs and mark them processed. P2 cannot deliver
// to a real or synthetic agent session through this pump.
func (r *Router) DeliverPending(ctx context.Context) error {
	return r.deliver(ctx, "")
}

func (r *Router) deliver(ctx context.Context, recipient string) error {
	if !r.Log.Store.BotChatEnabled() {
		return store.ErrBotChatDisabled
	}
	_, err := r.Log.Write(ctx, func(w *store.Writer) error {
		rows, err := w.Tx().QueryContext(ctx, `SELECT i.message_id,i.recipient FROM bot_inbox i JOIN bot_messages b ON b.id=i.message_id
			JOIN conversations c ON c.id=b.conversation_id JOIN bots a ON a.id=c.bot_id
			WHERE (?='' OR i.recipient=?) AND i.copy=0 AND i.state='sending' AND i.processed_at IS NULL
			AND (i.recipient='user' OR (i.recipient LIKE 'bot:%' AND c.archived_at=0 AND a.archived_at=0))
			AND `+openAgentAskNotice+` ORDER BY i.message_seq,i.recipient`, recipient, recipient, r.agentMessagingEnabled(), r.now().UnixMilli())
		if err != nil {
			return err
		}
		type route struct{ id, recipient string }
		var pending []route
		for rows.Next() {
			var item route
			if err := rows.Scan(&item.id, &item.recipient); err != nil {
				rows.Close()
				return err
			}
			pending = append(pending, item)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		at := r.now().UnixMilli()
		for _, item := range pending {
			if err := w.RecordBotReceipt(item.id, item.recipient, "delivered", "", false, at); err != nil {
				return err
			}
		}
		return nil
	})
	return err
}

// ReadyInbox first makes delivery durable, then returns claimable inputs. The
// bot worker owns turn serialization and appends bot.turn.started to claim a
// batch. Copies (data only, no receipt) don't wake a P2 worker. next is the next
// time an info group becomes ready if nothing else arrives, or the zero time.
func (r *Router) ReadyInbox(ctx context.Context, botID string, limit int) (entries []store.BotInboxEntry, next time.Time, err error) {
	if !validID(botID) {
		return nil, next, ErrInvalid
	}
	recipient := "bot:" + botID
	if err := r.DeliverInbox(ctx, recipient); err != nil {
		return nil, next, err
	}
	pending, err := r.Log.Store.BotInbox(ctx, recipient, 0, -1)
	if err != nil {
		return nil, next, err
	}
	now := r.now().UnixMilli()
	agentsEnabled := r.agentMessagingEnabled()
	// A closed info window or an urgent item releases waiting info from the
	// same conversation. Ordinary chat is ready immediately on its own.
	rows, err := r.Log.Store.DB().QueryContext(ctx, `SELECT DISTINCT b.conversation_id FROM bot_inbox i
		JOIN bot_messages b ON b.id=i.message_id WHERE i.recipient=? AND i.copy=0 AND i.processed_at IS NULL
		AND i.state IN ('delivered','read','replied') AND i.ready_at<=? AND (b.urgent=1 OR b.kind='info')
		AND `+openAgentAskNotice, recipient, now, agentsEnabled, now)
	if err != nil {
		return nil, next, err
	}
	convs, err := readIDs(rows)
	if err != nil {
		return nil, next, err
	}
	ready := map[string]bool{}
	for _, id := range convs {
		ready[id] = true
	}
	rows, err = r.Log.Store.DB().QueryContext(ctx, `SELECT b.id FROM bot_messages b JOIN bot_inbox i ON i.message_id=b.id
		WHERE i.recipient=? AND i.copy=0 AND i.processed_at IS NULL AND json_extract(b.flags,'$.agent_ask_notice')=1
		AND NOT `+openAgentAskNotice, recipient, agentsEnabled, now)
	if err != nil {
		return nil, next, err
	}
	closedIDs, err := readIDs(rows)
	if err != nil {
		return nil, next, err
	}
	entries = []store.BotInboxEntry{}
	seen := map[string]bool{}
	for _, id := range closedIDs {
		seen[id] = true
	}
	for _, row := range pending {
		if !claimable(row) || seen[row.MessageID] {
			continue
		}
		seen[row.MessageID] = true
		if row.ReadyAt <= now || ready[row.ConversationID] {
			if limit <= 0 || len(entries) < limit {
				entries = append(entries, row)
			}
		} else if t := time.UnixMilli(row.ReadyAt); next.IsZero() || t.Before(next) {
			next = t
		}
	}
	return entries, next, nil
}

func claimable(row store.BotInboxEntry) bool {
	return !row.Copy && row.ProcessedAt == 0 && (row.Receipt.State == "delivered" || row.Receipt.State == "read" || row.Receipt.State == "replied")
}

// MarkRead is the authenticated owner's read operation. No bot receipt can be
// affected by a browser read cursor. The response is read in the same writer.
func (r *Router) MarkRead(ctx context.Context, conversationID string, through int64) (event.BotConversationReadPayload, error) {
	if !r.Log.Store.BotChatEnabled() {
		return event.BotConversationReadPayload{}, store.ErrBotChatDisabled
	}
	if through <= 0 || !validID(conversationID) {
		return event.BotConversationReadPayload{}, ErrInvalid
	}
	p := event.BotConversationReadPayload{ConversationID: conversationID, Recipient: "user"}
	_, err := r.Log.Write(ctx, func(w *store.Writer) error {
		if err := w.MarkBotConversationRead(conversationID, through, r.now().UnixMilli()); err != nil {
			return err
		}
		return w.Tx().QueryRowContext(ctx, `SELECT cm.read_seq,(SELECT count(*) FROM bot_inbox i JOIN bot_messages b ON b.id=i.message_id
			WHERE b.conversation_id=cm.conversation_id AND i.recipient=cm.participant AND i.copy=0 AND i.state IN ('sending','delivered'))
			FROM conversation_members cm WHERE cm.conversation_id=? AND cm.participant=?`, conversationID, p.Recipient).Scan(&p.ReadSeq, &p.UnreadCount)
	})
	return p, err
}

// CompleteInbox marks only the successful turn's actual bot deliveries read
// and processed. Pass the persisted claim IDs, and append bot.turn.finished
// (done) before this call, in the same writer as the reply and completion.
func (r *Router) CompleteInbox(ctx context.Context, w *store.Writer, botID, conversationID string, turnNo int64, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	if !validID(botID) || !validID(conversationID) || turnNo <= 0 {
		return ErrInvalid
	}
	var claim string
	if err := w.Tx().QueryRowContext(ctx, `SELECT inputs FROM bot_turns WHERE conversation_id=? AND turn_no=? AND bot_id=? AND state='done'`, conversationID, turnNo, botID).Scan(&claim); err != nil {
		return notFound(err)
	}
	recipient := "bot:" + botID
	at := r.now()
	ids = distinct(ids)
	for _, id := range ids {
		if err := requireRow(ctx, w, `SELECT EXISTS(SELECT 1 FROM json_each(?) WHERE (type='text' AND value=?)
			OR (type='object' AND json_extract(value,'$.id')=? AND COALESCE(json_extract(value,'$.signal'),0)=0 AND COALESCE(json_extract(value,'$.copy'),0)=0))`, claim, id, id); err != nil {
			return err
		}
		var conv, state string
		var copy bool
		if err := w.Tx().QueryRowContext(ctx, `SELECT b.conversation_id,COALESCE(i.state,''),i.copy FROM bot_inbox i
			JOIN bot_messages b ON b.id=i.message_id WHERE i.message_id=? AND i.recipient=?`, id, recipient).Scan(&conv, &state, &copy); err != nil {
			return notFound(err)
		}
		if conv != conversationID || copy || state == "sending" || state == "" {
			return ErrDenied
		}
		if err := w.RecordBotReceipt(id, recipient, "read", "", false, at.UnixMilli()); err != nil {
			return err
		}
	}
	return appendAt(w, at, event.BotInboxProcessed, event.ActorSystem, "", event.BotInboxProcessedPayload{Recipient: recipient, MessageIDs: ids})
}

func recordReply(ctx context.Context, w *store.Writer, messageID, recipient, replyID string, at int64) error {
	var conv, kind string
	var deadline int64
	if err := w.Tx().QueryRowContext(ctx, `SELECT b.conversation_id,b.kind,COALESCE(b.deadline,0) FROM bot_messages b
		JOIN bot_inbox i ON i.message_id=b.id WHERE b.id=? AND i.recipient=? AND i.copy=0`, messageID, recipient).Scan(&conv, &kind, &deadline); err != nil {
		return notFound(err)
	}
	if kind == string(KindAsk) && deadline <= at {
		return ErrStaleVersion
	}
	if err := w.RecordBotReceipt(messageID, recipient, "replied", replyID, false, at); err != nil {
		return err
	}
	if recipient == "user" && kind == string(KindAsk) {
		return closeTodo(ctx, w, time.UnixMilli(at), TodoAsk, messageID)
	}
	return nil
}

// MessageRoutes separates actual receipt state from data-only copies.
func (r *Router) MessageRoutes(ctx context.Context, messageID string) ([]event.BotReceipt, []string, error) {
	rows, err := r.Log.Store.BotMessageRoutes(ctx, messageID)
	if err != nil {
		return nil, nil, err
	}
	receipts, copies := []event.BotReceipt{}, []string{}
	for _, row := range rows {
		if row.Copy {
			copies = append(copies, row.Receipt.Recipient)
		} else {
			receipts = append(receipts, row.Receipt)
		}
	}
	return receipts, copies, nil
}

func readIDs(rows *sql.Rows) ([]string, error) {
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// PendingForBot is a count for the busy turn's code-generated notice. It does
// not expand its frozen input scope or expose the bodies of those messages.
func (r *Router) PendingForBot(ctx context.Context, botID string, afterSeq int64) (int, error) {
	if !validID(botID) || afterSeq < 0 {
		return 0, ErrInvalid
	}
	var n int
	err := r.Log.Store.DB().QueryRowContext(ctx, `SELECT count(*) FROM bot_inbox i JOIN bot_messages b ON b.id=i.message_id
		JOIN conversations c ON c.id=b.conversation_id WHERE i.recipient=? AND i.message_seq>? AND i.copy=0 AND i.processed_at IS NULL AND c.archived_at=0
		AND `+openAgentAskNotice, "bot:"+botID, afterSeq, r.agentMessagingEnabled(), r.now().UnixMilli()).Scan(&n)
	return n, err
}
