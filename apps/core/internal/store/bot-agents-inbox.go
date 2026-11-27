package store

import (
	"context"
	"errors"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
)

func (w *Writer) ClaimAgentDeliveries(claim DeliveryClaim) error {
	if !w.botAgents {
		return ErrBotAgentsDisabled
	}
	a, t, err := w.checkedDeliveryTurn(PromptIntent{AgentID: claim.AgentID, TurnNo: claim.TurnNo,
		RuntimeEpoch: claim.RuntimeEpoch, SessionIncarnation: claim.SessionIncarnation})
	if err != nil {
		return err
	}
	if claim.RequestID == "" {
		// BeginAgentPrompt already claimed this exact input list atomically.
		if !slices.Equal(t.InputIDs, claim.MessageIDs) {
			return ErrBotConflict
		}
		return w.checkCurrentAgentClaims(a, t, claim.RequestID, claim.MessageIDs)
	}
	if call, err := w.AgentCall(claim.AgentID, claim.RequestID); err != nil {
		return err
	} else if call.State == "committed" {
		if call.TurnNo != t.TurnNo || call.RuntimeEpoch != t.RuntimeEpoch || !slices.Equal(call.ResultMessageIDs, claim.MessageIDs) {
			return ErrBotConflict
		}
		return w.checkCurrentAgentClaims(a, t, claim.RequestID, claim.MessageIDs)
	}
	_, err = w.appendAgentFact(event.BotAgentDeliveryClaimed, "", 0, claim)
	return err
}

func projectAgentDeliveryClaim(w *Writer, ev event.Event, p DeliveryClaim) error {
	a, err := w.Agent(p.AgentID)
	if err != nil {
		return err
	}
	t, err := w.agentPrompt(p.AgentID, p.TurnNo)
	if err != nil {
		return err
	}
	if t.RuntimeEpoch != p.RuntimeEpoch || a.RuntimeEpoch != p.RuntimeEpoch || t.SessionIncarnation != p.SessionIncarnation ||
		a.SessionIncarnation != p.SessionIncarnation || !agentOneOf(t.State, "intended", "accepted", "running") ||
		p.RequestID == "" && !slices.Equal(t.InputIDs, p.MessageIDs) || p.RequestID != "" && !agentKey(p.RequestID) {
		return ErrBotConflict
	}
	if err := w.checkAgentDelegation(a.DelegationID, a.BotID, a.ProjectID, ev.TS); err != nil {
		return err
	}
	return w.claimAgentDeliveries(ev, a, t, p.RequestID, p.MessageIDs)
}

type agentDeliverySlot struct {
	TurnNo, RuntimeEpoch, Incarnation, DeliveredSeq, ProcessedSeq int64
	RequestID, State                                              string
}

func (d agentDeliverySlot) matches(t PromptIntent, requestID string) bool {
	return d.TurnNo == t.TurnNo && d.RuntimeEpoch == t.RuntimeEpoch && d.Incarnation == t.SessionIncarnation && d.RequestID == requestID
}

func (d agentDeliverySlot) current() bool { return agentOneOf(d.State, "claimed", "uncertain") }

func (w *Writer) agentDeliverySlot(messageID, recipient string) (agentDeliverySlot, error) {
	var v agentDeliverySlot
	err := w.tx.QueryRowContext(w.ctx, `SELECT turn_no,request_id,runtime_epoch,incarnation,delivered_seq,processed_seq,claim_state
 FROM bot_agent_deliveries WHERE message_id=? AND recipient=?`, messageID, recipient).
		Scan(&v.TurnNo, &v.RequestID, &v.RuntimeEpoch, &v.Incarnation, &v.DeliveredSeq, &v.ProcessedSeq, &v.State)
	return v, botNotFound(err)
}

func (w *Writer) checkCurrentAgentClaims(a AgentRef, t PromptIntent, requestID string, ids []string) error {
	for _, id := range ids {
		d, err := w.agentDeliverySlot(id, "agent:"+a.ID)
		if err != nil {
			return errOrConflictUnlessDB(err)
		}
		if !d.matches(t, requestID) || !d.current() {
			return ErrBotConflict
		}
	}
	return nil
}

func (w *Writer) claimAgentDeliveries(ev event.Event, a AgentRef, t PromptIntent, requestID string, messages []string) error {
	if len(messages) > 200 {
		return ErrBotConflict
	}
	var call AgentCall
	if requestID != "" {
		var err error
		call, err = w.AgentCall(a.ID, requestID)
		if err != nil {
			return err
		}
		if call.TurnNo != t.TurnNo || call.RuntimeEpoch != t.RuntimeEpoch ||
			(call.State != "intended" && !(call.State == "committed" && slices.Equal(call.ResultMessageIDs, messages))) {
			return ErrBotConflict
		}
	}
	recipient := "agent:" + a.ID
	seen := make(map[string]bool, len(messages))
	for _, id := range messages {
		if seen[id] {
			return ErrBotConflict
		}
		seen[id] = true
		row, err := w.agentInboxEntry(id, recipient)
		if err != nil {
			return err
		}
		if row.Copy || row.ConversationID != a.ConversationID || row.ReadyAt > ev.TS || row.Receipt.State == "undelivered" {
			return ErrBotConflict
		}
		reserved, err := w.agentAskReservation(a, id)
		if err != nil {
			return err
		}
		if reserved != "" && reserved != requestID {
			return ErrBotConflict
		}
		if requestID != "" {
			var mode string
			if err := w.tx.QueryRowContext(w.ctx, `SELECT COALESCE(delivery,'piggyback') FROM bot_messages WHERE id=?`, id).Scan(&mode); err != nil {
				return botNotFound(err)
			}
			if mode != string(DeliveryPiggyback) {
				// A queued answer may also satisfy the precise MCP call
				// that is already blocking on its question.
				if call.Tool != "ask" {
					return ErrBotConflict
				}
				ask, err := w.AgentAsk(call.ResultRef)
				if err != nil {
					return err
				}
				if !ask.Wait || ask.AgentID != a.ID || ask.State != "answered" || ask.AnswerMessageID != id {
					return ErrBotConflict
				}
			}
		}
		old, err := w.agentDeliverySlot(id, recipient)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		if old.matches(t, requestID) {
			if old.current() {
				continue
			}
			return ErrBotConflict
		}
		lost := requestID == "" && t.InterruptionSeq > 0 && row.Receipt.SessionLost && old.Incarnation < t.SessionIncarnation
		if !lost && old.State == "released" && old.RequestID != "" {
			returned, err := w.hasAgentMCPReturn(a.ID, id, 0)
			if err != nil || returned {
				return errOrConflict(err)
			}
		}
		if !lost && (receiptRank(row.Receipt.State) >= receiptRank("read") || row.ProcessedAt != 0 ||
			old.TurnNo != 0 && (old.ProcessedSeq != 0 || !agentOneOf(old.State, "released", "replay"))) {
			return ErrBotConflict
		}
		if old.TurnNo == t.TurnNo && old.RequestID == "" {
			// An end observation alone does not conclude the old prompt.
			return ErrBotConflict
		}
		if err := w.agentExec(`INSERT INTO bot_agent_deliveries(message_id,recipient,agent_id,turn_no,request_id,runtime_epoch,incarnation,replayed)
 VALUES(?,?,?,?,?,?,?,?) ON CONFLICT(message_id,recipient) DO UPDATE SET turn_no=excluded.turn_no,request_id=excluded.request_id,
 runtime_epoch=excluded.runtime_epoch,incarnation=excluded.incarnation,delivered_seq=0,processed_seq=0,claim_state='claimed',replayed=excluded.replayed`,
			id, recipient, a.ID, t.TurnNo, requestID, t.RuntimeEpoch, t.SessionIncarnation, lost || old.State == "replay"); err != nil {
			return err
		}
	}
	return nil
}

func (w *Writer) agentInboxEntry(messageID, recipient string) (BotInboxEntry, error) {
	return scanBotInbox(w.tx.QueryRowContext(w.ctx, `SELECT `+botInboxCols+` FROM bot_inbox i JOIN bot_messages b ON b.id=i.message_id
 WHERE i.message_id=? AND i.recipient=?`, messageID, recipient))
}

// RecordAgentDelivery accepts inbox_returned only from the trusted ACP result
// adapter, after it correlates the transport proof with the original call.
func (w *Writer) RecordAgentDelivery(evidence DeliveryEvidence) error {
	if !w.botAgents {
		return ErrBotAgentsDisabled
	}
	old, err := agentRecord[DeliveryEvidence](w.ctx, w.tx, `SELECT record FROM bot_agent_delivery_evidence
 WHERE agent_id=? AND message_id=? AND evidence_id=? AND kind=?`, evidence.AgentID, evidence.MessageID, evidence.EvidenceID, evidence.Kind)
	if err == nil {
		// A retry may re-observe the same response later. Keep the first
		// timestamp, but reject any drift in the identified delivery.
		if evidence.ObservedAt <= 0 {
			return ErrBotConflict
		}
		old.ObservedAt = evidence.ObservedAt
		if old != evidence {
			return ErrBotConflict
		}
		return nil
	}
	if !errors.Is(err, ErrNotFound) {
		return err
	}
	if evidence.Kind == "inbox_returned" {
		if _, record, err := w.agentMCPReturn(evidence); err != nil || !record {
			return err
		}
	}
	_, err = w.appendAgentFact(event.BotAgentDeliverySeen, "", evidence.ObservedAt, evidence)
	return err
}

func projectAgentDeliveryEvidence(w *Writer, ev event.Event, p DeliveryEvidence) error {
	if !agentKey(p.EvidenceID) || p.ObservedAt <= 0 {
		return ErrBotConflict
	}
	if p.Kind == "inbox_returned" {
		return projectAgentMCPReturn(w, ev, p)
	}
	a, err := w.Agent(p.AgentID)
	if err != nil {
		return err
	}
	recipient := "agent:" + a.ID
	slot, err := w.agentDeliverySlot(p.MessageID, recipient)
	if err != nil {
		return err
	}
	if !slot.current() || slot.TurnNo != p.TurnNo || slot.RequestID != p.RequestID || slot.RuntimeEpoch != p.RuntimeEpoch || slot.Incarnation != p.SessionIncarnation ||
		a.RuntimeEpoch != p.RuntimeEpoch || a.SessionIncarnation != p.SessionIncarnation {
		return ErrBotConflict
	}
	t, err := w.agentPrompt(a.ID, p.TurnNo)
	if err != nil {
		return err
	}
	state := "delivered"
	switch p.Kind {
	case "prompt_accepted":
		if p.RequestID != "" || !agentOneOf(t.State, "intended", "accepted", "running", "done", "cancelling") {
			return ErrBotConflict
		}
	case "turn_processed", "inbox_ack":
		if slot.DeliveredSeq == 0 || p.Kind == "turn_processed" && t.State != "done" || p.Kind == "inbox_ack" && p.RequestID == "" {
			return ErrBotConflict
		}
		state = "read"
	default:
		return ErrBotConflict
	}
	if err := w.agentExec(`INSERT INTO bot_agent_delivery_evidence(agent_id,message_id,evidence_id,kind,record) VALUES(?,?,?,?,?)`,
		a.ID, p.MessageID, p.EvidenceID, p.Kind, agentRecordJSON(p)); err != nil {
		return err
	}
	if slot.DeliveredSeq == 0 {
		slot.DeliveredSeq = ev.Seq
	}
	if state == "read" && slot.ProcessedSeq == 0 {
		slot.ProcessedSeq = ev.Seq
		if err := w.agentExec(`UPDATE bot_inbox SET processed_at=COALESCE(processed_at,?) WHERE message_id=? AND recipient=? AND copy=0`,
			p.ObservedAt, p.MessageID, recipient); err != nil {
			return err
		}
	}
	if err := w.agentExec(`UPDATE bot_agent_deliveries SET delivered_seq=?,processed_seq=?,claim_state='claimed' WHERE message_id=? AND recipient=?`,
		slot.DeliveredSeq, slot.ProcessedSeq, p.MessageID, recipient); err != nil {
		return err
	}
	return w.recordBotReceipt(p.MessageID, recipient, state, "", false, p.ObservedAt, true)
}

func readAgentCall(ctx context.Context, q botQuerier, agentID, requestID string) (AgentCall, error) {
	return agentRecord[AgentCall](ctx, q, `SELECT record FROM bot_agent_calls WHERE agent_id=? AND request_id=?`, agentID, requestID)
}

func (s *Store) AgentCall(ctx context.Context, agentID, requestID string) (AgentCall, error) {
	return readAgentCall(ctx, s.db, agentID, requestID)
}

func (w *Writer) AgentCall(agentID, requestID string) (AgentCall, error) {
	return readAgentCall(w.ctx, w.tx, agentID, requestID)
}

func (w *Writer) AgentCallHasMore(agentID, requestID string) (bool, error) {
	c, err := w.AgentCall(agentID, requestID)
	return c.ResultHasMore, err
}

func (w *Writer) PutAgentCall(call AgentCall, expectedVersion int64) error {
	_, err := w.appendAgentFact(event.BotAgentCallPut, "", 0, agentChange[AgentCall]{call, expectedVersion})
	return err
}

func projectAgentCall(w *Writer, ev event.Event, p agentChange[AgentCall]) error {
	c := p.Value
	if !agentKey(c.RequestID) || !agentKey(c.ArgsHash) || !agentOneOf(c.Tool, "report", "ask", "inbox") ||
		!agentOneOf(c.State, "intended", "committed", "rejected", "uncertain") || len(c.ResultMessageIDs) > 200 || len(c.ResultRef) > 256 {
		return ErrBotConflict
	}
	if c.ReportSummary != "" && (c.Tool != "report" || c.ResultRef == "" || utf8.RuneCountInString(c.ReportSummary) > 120 ||
		strings.Join(strings.Fields(c.ReportSummary), " ") != c.ReportSummary) || c.ReportReceipt != "" && !agentKey(c.ReportReceipt) {
		return ErrBotConflict
	}
	old, err := w.AgentCall(c.AgentID, c.RequestID)
	if err := agentVersion(p.ExpectedVersion, old.Version, err); err != nil {
		return err
	}
	a, err := w.Agent(c.AgentID)
	if err != nil {
		return err
	}
	t, err := w.agentPrompt(c.AgentID, c.TurnNo)
	if err != nil {
		return err
	}
	if a.RuntimeEpoch != c.RuntimeEpoch || t.RuntimeEpoch != c.RuntimeEpoch || a.SessionIncarnation != t.SessionIncarnation ||
		!agentOneOf(t.State, "intended", "accepted", "running", "cancelling") ||
		old.Version > 0 && (old.Tool != c.Tool || old.ArgsHash != c.ArgsHash || old.TurnNo != c.TurnNo || old.RuntimeEpoch != c.RuntimeEpoch || old.ResultRef != c.ResultRef || old.ReportSummary != c.ReportSummary) {
		return ErrBotConflict
	}
	if c.ReportReceipt != "" {
		if old.State != "committed" || c.State != "committed" || old.ReportReceipt != "" || c.ReportSummary == "" || t.State == "cancelling" ||
			!slices.Equal(old.ResultMessageIDs, c.ResultMessageIDs) || old.ResultHasMore != c.ResultHasMore {
			return ErrBotConflict
		}
		// The trusted return proof does not resend or reclaim inbox entries.
		c.Version = ev.Seq
		return w.agentExec(`UPDATE bot_agent_calls SET record=? WHERE agent_id=? AND request_id=?`, agentRecordJSON(c), c.AgentID, c.RequestID)
	}
	if old.Version > 0 && old.State != "intended" {
		return ErrBotConflict
	}
	if err := w.checkAgentDelegation(a.DelegationID, a.BotID, a.ProjectID, ev.TS); err != nil {
		return err
	}
	if c.ResultRef != "" {
		var exists bool
		if err := w.tx.QueryRowContext(w.ctx, `SELECT EXISTS(SELECT 1 FROM bot_messages b JOIN messages m ON m.id=b.id
 WHERE b.id=? AND b.conversation_id=? AND b.origin='agent' AND b.sender=?
 AND (?='' OR (b.kind='report' AND COALESCE(m.bot_reply_id,'')='')))`,
			c.ResultRef, a.ConversationID, "agent:"+a.ID, c.ReportSummary).Scan(&exists); err != nil || !exists {
			return errOrConflict(err)
		}
	}
	if c.State != "committed" && (len(c.ResultMessageIDs) != 0 || c.ResultHasMore) {
		return ErrBotConflict
	}
	seen := make(map[string]bool, len(c.ResultMessageIDs))
	for _, id := range c.ResultMessageIDs {
		slot, err := w.agentDeliverySlot(id, "agent:"+a.ID)
		if err != nil {
			return err
		}
		if seen[id] || !slot.matches(t, c.RequestID) || !slot.current() {
			return ErrBotConflict
		}
		seen[id] = true
	}
	c.Version = ev.Seq
	return w.agentExec(`INSERT INTO bot_agent_calls(agent_id,request_id,turn_no,record) VALUES(?,?,?,?) ON CONFLICT(agent_id,request_id)
 DO UPDATE SET record=excluded.record`, c.AgentID, c.RequestID, c.TurnNo, agentRecordJSON(c))
}

func readAgentAsk(ctx context.Context, q botQuerier, messageID string) (AskState, error) {
	return agentRecord[AskState](ctx, q, `SELECT record FROM bot_agent_asks WHERE message_id=?`, messageID)
}

func (s *Store) AgentAsk(ctx context.Context, messageID string) (AskState, error) {
	return readAgentAsk(ctx, s.db, messageID)
}

func (w *Writer) AgentAsk(messageID string) (AskState, error) {
	return readAgentAsk(w.ctx, w.tx, messageID)
}

func (s *Store) OpenAgentAsks(ctx context.Context, agentID string, limit int) ([]AskState, error) {
	return agentRecords[AskState](ctx, s.db, `SELECT record FROM bot_agent_asks WHERE state='open' AND (?='' OR agent_id=?)
 ORDER BY deadline,message_id LIMIT ?`, agentID, agentID, agentLimit(limit))
}

// PutAgentAsk must share a writer with the question/answer and todo update.
func (w *Writer) PutAgentAsk(ask AskState, expectedVersion int64) error {
	ask.AnswerSender = "" // The fact refers to the answer; it cannot assert an identity.
	_, err := w.appendAgentFact(event.BotAgentAskPut, "", 0, agentChange[AskState]{ask, expectedVersion})
	return err
}

func projectAgentAsk(w *Writer, ev event.Event, p agentChange[AskState]) error {
	q := p.Value
	if q.AnswerSender != "" || !agentOneOf(q.OnExpire, "close", "remind_once") || !agentOneOf(q.State, "open", "answered", "expired", "closed") {
		return ErrBotConflict
	}
	a, err := w.Agent(q.AgentID)
	if err != nil {
		return err
	}
	old, err := w.AgentAsk(q.MessageID)
	if err := agentVersion(p.ExpectedVersion, old.Version, err); err != nil {
		return err
	}
	if old.Version == 0 {
		var exists bool
		err := w.tx.QueryRowContext(w.ctx, `SELECT EXISTS(SELECT 1 FROM bot_messages b JOIN messages m ON m.id=b.id JOIN bot_inbox i ON i.message_id=b.id
 WHERE b.id=? AND b.conversation_id=? AND b.kind='ask' AND b.origin='agent' AND b.sender=? AND b.wait=? AND b.deadline=? AND b.expires_action=?
 AND i.authority='data' AND (
 (i.recipient='user' AND i.copy=0 AND b.deadline<=m.created_at+1200000) OR
 (i.recipient='bot:'||? AND i.copy=1 AND EXISTS(SELECT 1 FROM bot_collaboration_questions cq
  WHERE cq.source_id=b.id AND cq.conversation_id=b.conversation_id AND cq.owner_bot=? AND cq.sender=b.sender AND cq.state='open'))))`,
			q.MessageID, a.ConversationID, "agent:"+a.ID, q.Wait, q.Deadline, q.OnExpire, a.BotID, a.BotID).Scan(&exists)
		if err != nil || !exists || q.State != "open" || q.AnswerMessageID != "" || q.Deadline <= ev.TS {
			return errOrConflict(err)
		}
		if err := w.checkAgentDelegation(a.DelegationID, a.BotID, a.ProjectID, q.Deadline-1); err != nil {
			return err
		}
		q.TerminalSeq = 0
	} else {
		if old.AgentID != q.AgentID || old.Wait != q.Wait || old.Deadline != q.Deadline || old.OnExpire != q.OnExpire || old.State != "open" || q.State == "open" {
			return ErrBotConflict
		}
		if q.State == "answered" {
			if ev.TS >= q.Deadline {
				return ErrBotConflict
			}
			q.AnswerSender, err = w.agentAskAnswerSender(a, q)
			if err != nil {
				return err
			}
		} else if q.AnswerMessageID != "" || q.State == "expired" && ev.TS < q.Deadline {
			return ErrBotConflict
		}
		q.TerminalSeq = ev.Seq
		if err := w.consumeAgentAskWake(a, q.MessageID, ev.TS); err != nil {
			return err
		}
	}
	q.Version = ev.Seq
	return w.agentExec(`INSERT INTO bot_agent_asks(message_id,agent_id,record) VALUES(?,?,?) ON CONFLICT(message_id) DO UPDATE SET record=excluded.record`,
		q.MessageID, q.AgentID, agentRecordJSON(q))
}

func (w *Writer) agentAskAnswerSender(a AgentRef, q AskState) (string, error) {
	var sender string
	// The owner's bot sees a copy of the question. Only this association, not
	// a generic reply_to or a receipt on the copy, can answer on its behalf.
	err := w.tx.QueryRowContext(w.ctx, `SELECT b.sender FROM bot_messages b JOIN messages m ON m.id=b.id JOIN bot_inbox i ON i.message_id=b.id
 WHERE b.id=? AND b.conversation_id=? AND m.created_at<? AND i.recipient=? AND i.copy=0 AND (
 (m.bot_reply_id=? AND b.sender='user' AND b.origin='user') OR
 (m.bot_reply_id IS NULL AND b.sender=COALESCE((SELECT CASE WHEN q4.state='open' AND q4.holder<>'user' THEN 'bot:'||q4.holder ELSE '' END
  FROM bot_collaboration_questions q4 WHERE q4.source_id=? AND q4.conversation_id=b.conversation_id),?)
 AND b.origin='bot' AND b.kind='chat' AND i.authority='data'
 AND json_extract(b.flags,'$.agent_ask_id')=?
 AND EXISTS(SELECT 1 FROM json_each(m.ref_ids) WHERE type='text' AND value=?)
 AND NOT EXISTS(SELECT 1 FROM bot_inbox x WHERE x.message_id=b.id AND x.copy=0 AND x.recipient<>i.recipient)))`,
		q.AnswerMessageID, a.ConversationID, q.Deadline, "agent:"+a.ID, q.MessageID, q.MessageID, "bot:"+a.BotID, q.MessageID, q.MessageID).Scan(&sender)
	return sender, errOrConflictUnlessDB(botNotFound(err))
}

// The same predicate identifies initial wakes at terminal projection and at
// claim time. An expiry reminder is a separate delivery, not the initial wake.
const agentAskWake = `c.kind='main' AND c.bot_id=a.bot_id AND i.recipient='bot:'||a.bot_id AND i.copy=0 AND i.authority='data'
 AND b.sender='system' AND b.origin='system' AND b.kind='info' AND json_extract(b.flags,'$.agent_ask_id')=q.message_id
 AND json_type(b.flags,'$.agent_ask_notice')='true' AND json_type(b.flags,'$.agent_ask_remind') IS NOT 'true'
 AND EXISTS(SELECT 1 FROM json_each(m.ref_ids) WHERE type='text' AND value=q.message_id)`

func (w *Writer) consumeAgentAskWake(a AgentRef, questionID string, at int64) error {
	_, err := w.tx.ExecContext(w.ctx, `UPDATE bot_inbox SET processed_at=? WHERE recipient=? AND processed_at IS NULL AND message_id IN (
 SELECT b.id FROM bot_inbox i JOIN bot_messages b ON b.id=i.message_id JOIN messages m ON m.id=b.id
 JOIN conversations c ON c.id=b.conversation_id JOIN bot_agent_sessions a ON a.id=? JOIN bot_agent_asks q ON q.agent_id=a.id
 WHERE q.message_id=? AND `+agentAskWake+`)`, at, "bot:"+a.BotID, a.ID, questionID)
	return err
}

func (w *Writer) checkAgentAskWakeClaim(p event.BotTurnStartedPayload) error {
	var stale bool
	err := w.tx.QueryRowContext(w.ctx, `SELECT EXISTS(SELECT 1 FROM json_each(?) input
 JOIN bot_messages b ON b.id=CASE input.type WHEN 'text' THEN input.value WHEN 'object' THEN
  CASE WHEN COALESCE(json_extract(input.value,'$.signal'),0)=0 THEN json_extract(input.value,'$.id') END END
 JOIN messages m ON m.id=b.id JOIN conversations c ON c.id=b.conversation_id JOIN bot_inbox i ON i.message_id=b.id AND i.recipient=?
 JOIN bot_agent_asks q ON q.message_id=json_extract(b.flags,'$.agent_ask_id') JOIN bot_agent_sessions a ON a.id=q.agent_id
 WHERE c.id=? AND (i.processed_at IS NOT NULL OR q.state<>'open') AND `+agentAskWake+`)`,
		botJSON(p.Inputs, "[]"), "bot:"+p.BotID, p.ConversationID).Scan(&stale)
	if err != nil || stale {
		return errOrConflict(err)
	}
	return nil
}
