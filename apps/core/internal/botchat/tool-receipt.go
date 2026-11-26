package botchat

import (
	"context"

	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

func (r *Router) SendReceipt(ctx context.Context, w *store.Writer, posted PostedMessage) (string, error) {
	return r.messageToolReceipt(ctx, w, posted, "消息")
}

func (r *Router) HandoffReceipt(ctx context.Context, w *store.Writer, posted PostedMessage) (string, error) {
	return r.messageToolReceipt(ctx, w, posted, "移交的消息")
}

// Read the route in the tool's writer, not PostedMessage.ReceiptState (which
// describes the initial route even for an idempotent handoff of an old message).
// An inbox acknowledgment is not evidence that the recipient read the message.
func (r *Router) messageToolReceipt(ctx context.Context, w *store.Writer, posted PostedMessage, subject string) (string, error) {
	var recipient, botID, state string
	var readyAt int64
	err := w.Tx().QueryRowContext(ctx, `SELECT i.recipient,c.bot_id,i.state,i.ready_at
		FROM bot_inbox i JOIN bot_messages m ON m.id=i.message_id JOIN conversations c ON c.id=m.conversation_id
		WHERE i.message_id=? AND c.id=? AND i.copy=0 AND i.recipient IN ('user','bot:'||c.bot_id)`, posted.MessageID, posted.ConversationID).
		Scan(&recipient, &botID, &state, &readyAt)
	if err != nil {
		return "", err
	}
	if recipient == "user" {
		return subject + "已写入老板的对话。", nil
	}
	switch state {
	case "delivered", "read", "replied":
		return subject + "已送达对方收件箱。", nil
	case "sending":
		// The route still awaits the delivery pump.
	default:
		return subject + "已写入对方的对话。", nil
	}

	now := r.now().UnixMilli()
	var busy, waitingForBoss bool
	err = w.Tx().QueryRowContext(ctx, `SELECT
		EXISTS(SELECT 1 FROM bot_turns WHERE bot_id=? AND state='started'),
		EXISTS(SELECT 1 FROM bot_todos t JOIN bot_messages q ON q.id=t.source_id
			JOIN conversations c ON c.id=q.conversation_id WHERE c.bot_id=? AND c.archived_at=0
			AND q.sender=? AND q.origin='bot' AND q.kind='ask' AND q.wait=1 AND q.deadline>?
			AND t.kind='ask' AND t.closed_at=0)`, botID, botID, recipient, now).Scan(&busy, &waitingForBoss)
	if err != nil {
		return "", err
	}
	// A waiting question is a fact about the recipient, not a delivery gate.
	if waitingForBoss {
		return subject + "已进入对方收件箱，对方还有问题在等老板回答，请提醒老板。", nil
	}
	if busy {
		return subject + "已排队，对方当前回合结束后才可处理。", nil
	}
	if readyAt > now {
		// Match ReadyInbox: an urgent item or an elapsed info window in the
		// same conversation can release the batch before this item's ready_at.
		var released bool
		err = w.Tx().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM bot_inbox i
			JOIN bot_messages b ON b.id=i.message_id WHERE i.recipient=? AND b.conversation_id=?
			AND i.copy=0 AND i.processed_at IS NULL AND i.state IN ('sending','delivered','read','replied')
			AND i.ready_at<=? AND (b.urgent=1 OR b.kind='info') AND `+openAgentAskNotice+`)`,
			recipient, posted.ConversationID, now, r.agentMessagingEnabled(), now).Scan(&released)
		if err != nil {
			return "", err
		}
		if !released {
			return subject + "已排队，正在合批收集普通通知。", nil
		}
	}
	return subject + "已加入投递队列。", nil
}
