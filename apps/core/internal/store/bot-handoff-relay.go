package store

import "context"

// BotTurnHandedOff checks the durable handoff effect, including on replay:
// the lead answers the moved message, not the supervisor's turn text.
func (w *Writer) BotTurnHandedOff(conversationID string, turnNo int64, messageID string) (bool, error) {
	var moved bool
	err := w.tx.QueryRowContext(w.ctx, `SELECT EXISTS(SELECT 1 FROM bot_turn_steps s JOIN messages m ON m.id=s.effect_ref
	 WHERE s.conversation_id=? AND s.turn_no=? AND s.tool='handoff' AND s.state='committed' AND m.original_message_id=?)`,
		conversationID, turnNo, messageID).Scan(&moved)
	return moved, err
}

// BotHandoffRelay is the lead side of one moved user message, read from the
// alias route. Replied is set only by the lead's own linked reply.
type BotHandoffRelay struct {
	ConversationID string           `json:"conversation_id"`
	MessageID      string           `json:"message_id"`
	Recipient      string           `json:"recipient"`
	State          string           `json:"state"`
	ReplyMessageID string           `json:"reply_message_id,omitempty"`
	Reply          string           `json:"reply,omitempty"`
	RepliedAt      int64            `json:"replied_at,omitempty"`
	ModelFailure   *BotModelFailure `json:"model_failure,omitempty"`
}

func (s *Store) BotHandoffRelay(ctx context.Context, originalID string) (*BotHandoffRelay, error) {
	var r BotHandoffRelay
	err := s.db.QueryRowContext(ctx, `SELECT b.conversation_id,m.id,i.recipient,COALESCE(i.state,''),COALESCE(i.reply_message_id,''),
	 COALESCE(reply.content,''),COALESCE(i.replied_at,0)
	 FROM messages m JOIN bot_messages b ON b.id=m.id JOIN conversations c ON c.id=b.conversation_id
	 JOIN bot_inbox i ON i.message_id=m.id AND i.recipient='bot:'||c.bot_id AND i.copy=0
	 LEFT JOIN messages reply ON reply.id=i.reply_message_id
	 WHERE m.original_message_id=? AND b.handoff_by='sup' ORDER BY m.event_seq LIMIT 1`, originalID).
		Scan(&r.ConversationID, &r.MessageID, &r.Recipient, &r.State, &r.ReplyMessageID, &r.Reply, &r.RepliedAt)
	if err = botNotFound(err); err == ErrNotFound {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	if r.State != "replied" {
		r.ReplyMessageID, r.Reply, r.RepliedAt = "", "", 0
		if r.ModelFailure, err = s.BotModelFailure(ctx, r.ConversationID, r.MessageID); err != nil {
			return nil, err
		}
	}
	return &r, nil
}
