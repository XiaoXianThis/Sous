package store

import "github.com/XiaoXianThis/Sous/apps/core/internal/event"

// AgentReplyReference binds a stored explicit reply to the current, trusted
// parent connection. It is not a delivery observation or a generic ref.
type AgentReplyReference struct {
	AgentID            string
	RuntimeEpoch       int64
	SessionIncarnation int64
	MessageID          string
	ReplyID            string
	ObservedAt         int64
}

// RecordAgentReplyReference shares the writer that appends the report with
// an explicit reply_to_id. A retry of that association is a no-op.
func (w *Writer) RecordAgentReplyReference(ref AgentReplyReference) error {
	if !w.botAgents {
		return ErrBotAgentsDisabled
	}
	a, original, err := w.checkAgentReplyReference(ref)
	if err != nil {
		return err
	}
	if original.Receipt.State == "replied" {
		if original.Receipt.ReplyMessageID != ref.ReplyID {
			return ErrBotConflict
		}
		return nil
	}
	_, err = w.appendAgentFact(event.BotAgentReplyReferenced, a.TaskID, ref.ObservedAt, ref)
	return err
}

func (w *Writer) checkAgentReplyReference(ref AgentReplyReference) (AgentRef, BotInboxEntry, error) {
	if ref.ObservedAt <= 0 || ref.RuntimeEpoch <= 0 || ref.SessionIncarnation <= 0 ||
		!agentKey(ref.AgentID) || !agentKey(ref.MessageID) || !agentKey(ref.ReplyID) || ref.MessageID == ref.ReplyID {
		return AgentRef{}, BotInboxEntry{}, ErrBotConflict
	}
	a, err := w.Agent(ref.AgentID)
	if err != nil {
		return a, BotInboxEntry{}, errOrConflictUnlessDB(err)
	}
	if a.RuntimeEpoch != ref.RuntimeEpoch || a.SessionIncarnation != ref.SessionIncarnation {
		return a, BotInboxEntry{}, ErrBotConflict
	}
	recipient := "agent:" + a.ID
	original, err := w.agentInboxEntry(ref.MessageID, recipient)
	if err != nil {
		return a, original, errOrConflictUnlessDB(err)
	}
	if original.Copy || original.ConversationID != a.ConversationID || original.Receipt.DeliveredAt <= 0 ||
		!agentOneOf(original.Receipt.State, "delivered", "read", "replied") {
		return a, original, ErrBotConflict
	}
	var linked bool
	err = w.tx.QueryRowContext(w.ctx, `SELECT EXISTS(SELECT 1 FROM bot_messages b JOIN messages m ON m.id=b.id
 JOIN conversations c ON c.id=b.conversation_id JOIN auto_work x ON x.id=c.subject_id
 WHERE b.id=? AND c.id=? AND c.kind='agent' AND c.archived_at=0 AND c.bot_id=x.bot_id AND c.bot_id=?
 AND x.id=? AND x.project_id=? AND x.execution_protocol=? AND m.thread_id=c.thread_id
 AND b.origin='agent' AND b.sender=? AND b.kind='report' AND b.message_seq>? AND m.bot_reply_id=?
 AND m.created_at BETWEEN ? AND ? AND EXISTS(SELECT 1 FROM bot_agent_delivery_evidence d
  WHERE d.agent_id=? AND d.message_id=? AND d.kind IN ('prompt_accepted','inbox_returned')))`,
		ref.ReplyID, a.ConversationID, a.BotID, a.TaskID, a.ProjectID, BotAgentWorkProtocol, recipient, original.MessageSeq, ref.MessageID,
		original.Receipt.DeliveredAt, ref.ObservedAt, a.ID, ref.MessageID).Scan(&linked)
	if err != nil || !linked {
		return a, original, errOrConflict(err)
	}
	return a, original, nil
}

func projectAgentReplyReference(w *Writer, ev event.Event, ref AgentReplyReference) error {
	a, original, err := w.checkAgentReplyReference(ref)
	if err != nil {
		return err
	}
	if ev.TaskID != a.TaskID || ev.TS != ref.ObservedAt || original.Receipt.State == "replied" {
		return ErrBotConflict
	}
	return w.recordBotReceipt(ref.MessageID, original.Receipt.Recipient, "replied", ref.ReplyID, false, ref.ObservedAt, true)
}

// A generic receipt may not bypass the private proof for a first P3 reply.
// The proof and the usual public receipt are appended by the same writer.
func (w *Writer) checkAgentReplyReceipt(a AgentRef, original BotInboxEntry, receipt event.BotReceipt) error {
	var at int64
	err := w.tx.QueryRowContext(w.ctx, `SELECT ts FROM events WHERE task_id=? AND type=?
 AND json_extract(payload,'$.AgentID')=? AND json_extract(payload,'$.MessageID')=? AND json_extract(payload,'$.ReplyID')=?
 AND json_extract(payload,'$.RuntimeEpoch')=? AND json_extract(payload,'$.SessionIncarnation')=? ORDER BY seq DESC LIMIT 1`,
		a.TaskID, event.BotAgentReplyReferenced, a.ID, original.MessageID, receipt.ReplyMessageID, a.RuntimeEpoch, a.SessionIncarnation).Scan(&at)
	if err != nil {
		return errOrConflictUnlessDB(botNotFound(err))
	}
	read := original.Receipt.ReadAt
	if read == 0 {
		read = max(at, original.Receipt.DeliveredAt)
	}
	if receipt.ReadAt != read || receipt.RepliedAt != max(at, read) || receipt.SessionLost != original.Receipt.SessionLost {
		return ErrBotConflict
	}
	return nil
}
