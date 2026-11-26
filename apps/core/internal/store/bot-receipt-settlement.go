package store

import (
	"strings"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
)

func validReceiptState(old, next event.BotReceipt) bool {
	if old.State == "undelivered" {
		return false // A terminal route cannot be upgraded or reopened.
	}
	if next.State == "undelivered" {
		return old.State == "sending" && !next.SessionLost && next.DeliveredAt == 0 &&
			next.ReadAt == 0 && next.RepliedAt == 0 && next.ReplyMessageID == "" &&
			agentOneOf(next.Reason, "stopped", "expired", "session_lost")
	}
	return next.Reason == "" && receiptRank(next.State) > 0 && receiptRank(next.State) >= receiptRank(old.State)
}

// agentReceiptProof uses only verified native delivery facts, never the
// existence of a queued route, a prompt intent, or a prepared MCP result.
func (w *Writer) agentReceiptProof(agentID, messageID string) (delivered, read int64, err error) {
	err = w.tx.QueryRowContext(w.ctx, `SELECT
	 COALESCE(min(CASE WHEN kind IN ('prompt_accepted','inbox_returned') THEN json_extract(record,'$.ObservedAt') END),0),
	 COALESCE(min(CASE WHEN kind IN ('turn_processed','inbox_ack') THEN json_extract(record,'$.ObservedAt') END),0)
	 FROM bot_agent_delivery_evidence WHERE agent_id=? AND message_id=?`, agentID, messageID).Scan(&delivered, &read)
	return delivered, read, err
}

// settleBotReceipts runs under the same writer as the stop. Bot deliveries
// already in the inbox have receipts from the inbox pump; child deliveries
// also have ACP/MCP evidence. Keep any stronger receipt, including replies.
func (w *Writer) settleBotReceipts(rows []BotInboxEntry, reason string, at int64, queue bool) error {
	for _, row := range rows {
		r := row.Receipt
		if agentID, ok := strings.CutPrefix(r.Recipient, "agent:"); ok {
			delivered, read, err := w.agentReceiptProof(agentID, row.MessageID)
			if err != nil {
				return err
			}
			if r.DeliveredAt == 0 && delivered != 0 {
				r.State, r.DeliveredAt = "delivered", delivered
			}
			if r.DeliveredAt != 0 && read != 0 {
				r.State, r.ReadAt = "read", max(read, r.DeliveredAt)
			}
		}
		if r.State == "sending" {
			r.State, r.Reason = "undelivered", reason
		}
		if r == row.Receipt {
			continue
		}
		p := event.BotMessageReceiptPayload{ConversationID: row.ConversationID, MessageID: row.MessageID, MessageSeq: row.MessageSeq, Receipt: r}
		if queue {
			if err := w.queueBotPublic(event.BotMessageReceipt, "", at, p); err != nil {
				return err
			}
		} else if _, err := w.appendBotEvent(event.BotMessageReceipt, "", at, p); err != nil {
			return err
		}
	}
	return nil
}

func (w *Writer) settleDelegationReceipts(p event.BotDelegationPayload, ev event.Event) error {
	reason := p.State
	if reason != "stopped" && reason != "expired" {
		return nil
	}
	rows, err := botInboxRows(w.ctx, w.tx, `WHERE i.copy=0 AND i.state IN ('sending','delivered') AND i.message_seq<? AND (
	 (b.kind<>'stop' AND ?='bot:'||? AND i.recipient=?) OR EXISTS(
	 SELECT 1 FROM bot_agent_sessions a JOIN auto_work x ON x.id=a.task_id
	 WHERE a.conversation_id=b.conversation_id AND i.recipient='agent:'||a.id AND EXISTS(
	 WITH RECURSIVE chain(id,parent_id) AS (
	  SELECT id,parent_id FROM bot_delegations WHERE id=x.delegation_id
	  UNION ALL SELECT d.id,d.parent_id FROM bot_delegations d JOIN chain ON d.id=chain.parent_id
	 ) SELECT 1 FROM chain WHERE id=?)))
	 ORDER BY i.message_seq,i.recipient`, ev.Seq, p.Assignee, p.BotID, p.Assignee, p.DelegationID)
	if err != nil {
		return err
	}
	return w.settleBotReceipts(rows, reason, ev.TS, true)
}

// ReconcileBotReceipts repairs pre-settlement data before delivery begins.
// A bot can take new messages after a stop, so only settle inputs committed
// before its recorded stop. Do not infer a reason from a normal turn end.
func (w *Writer) ReconcileBotReceipts(at int64) error {
	for _, reason := range []string{"stopped", "expired", "session_lost"} {
		rows, err := botInboxRows(w.ctx, w.tx, `WHERE i.copy=0 AND i.state='sending' AND (
		 EXISTS(SELECT 1 FROM bot_delegations d JOIN events e ON e.type=? AND e.ts=d.closed_at
		  AND json_extract(e.payload,'$.delegation_id')=d.id AND json_extract(e.payload,'$.state')=d.state
		  WHERE d.state=? AND e.seq>i.message_seq AND b.kind<>'stop' AND d.assignee='bot:'||d.bot_id AND i.recipient=d.assignee)
		 OR EXISTS(SELECT 1 FROM bot_agent_sessions a JOIN auto_work x ON x.id=a.task_id
		  WHERE a.conversation_id=b.conversation_id AND i.recipient='agent:'||a.id AND (
		   EXISTS(WITH RECURSIVE chain(id,parent_id,state) AS (
		    SELECT id,parent_id,state FROM bot_delegations WHERE id=x.delegation_id
		    UNION ALL SELECT d.id,d.parent_id,d.state FROM bot_delegations d JOIN chain ON d.id=chain.parent_id
		   ) SELECT 1 FROM chain WHERE state=?) OR (?='stopped' AND json_extract(a.record,'$.State')='stopped') OR
		   (?='session_lost' AND json_extract(a.record,'$.State') IN ('ended','closed') AND EXISTS(
		    SELECT 1 FROM events e WHERE e.type=? AND e.task_id=a.task_id
		    AND json_extract(e.payload,'$.Incarnation')=json_extract(a.record,'$.SessionIncarnation'))))))
		 ORDER BY i.message_seq,i.recipient`, event.BotDelegationPut, reason, reason, reason, reason, event.BotAgentSessionLost)
		if err != nil {
			return err
		}
		if err := w.settleBotReceipts(rows, reason, at, false); err != nil {
			return err
		}
	}
	return nil
}
