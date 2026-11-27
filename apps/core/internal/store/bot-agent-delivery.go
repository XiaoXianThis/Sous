package store

import (
	"errors"
	"slices"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
)

// AgentDelivery is an actual recipient route, not a copied timeline entry.
// Accepted refers to the current claim. Returned IDs are read separately
// using ReturnedAgentDelivery; a pending row is not a valid ACK target.
type AgentDelivery struct {
	MessageID, RequestID string
	Mode                 DeliveryMode
	ClaimState           string // pending, claimed, uncertain, released, or replay
	Accepted, Replayed   bool
	Passive              bool // may accompany, but never initiate, a prompt
}

const agentMCPReturnEvidence = `SELECT 1 FROM bot_agent_delivery_evidence e WHERE e.kind='inbox_returned'`

func (w *Writer) hasAgentMCPReturn(agentID, messageID string, at int64) (bool, error) {
	var returned bool
	err := w.tx.QueryRowContext(w.ctx, `SELECT EXISTS(`+agentMCPReturnEvidence+` AND e.agent_id=? AND e.message_id=? AND (?=0 OR json_extract(e.record,'$.ObservedAt')=?))`,
		agentID, messageID, at, at).Scan(&returned)
	return returned, err
}

const agentAskReservation = `SELECT c.request_id FROM bot_agent_asks q
 JOIN bot_agent_calls c ON c.agent_id=q.agent_id AND json_extract(c.record,'$.ResultRef')=q.message_id
 JOIN bot_agent_turns t ON t.agent_id=c.agent_id AND t.turn_no=c.turn_no
 WHERE q.agent_id=? AND q.wait=1 AND q.state='answered' AND json_extract(q.record,'$.AnswerMessageID')=b.id
 AND json_extract(c.record,'$.Tool')='ask' AND json_extract(c.record,'$.State')='intended'
 AND json_extract(t.record,'$.RuntimeEpoch')=? AND json_extract(t.record,'$.SessionIncarnation')=? AND t.` + activeAgentPrompt

func (w *Writer) agentAskReservation(a AgentRef, messageID string) (string, error) {
	var requestID string
	err := w.tx.QueryRowContext(w.ctx, `SELECT COALESCE((`+agentAskReservation+`),'') FROM bot_messages b WHERE b.id=?`,
		a.ID, a.RuntimeEpoch, a.SessionIncarnation, messageID).Scan(&requestID)
	return requestID, botNotFound(err)
}

// PendingAgentDeliveries filters by mode and availability before applying the
// limit, in the same transaction that can claim the returned routes.
func (w *Writer) PendingAgentDeliveries(agentID string, mode DeliveryMode, limit int) ([]AgentDelivery, error) {
	a, err := w.Agent(agentID)
	if err != nil {
		return nil, err
	}
	return w.pendingAgentDeliveries(a, mode, time.Now().UnixMilli(), limit, false)
}

// PendingAgentPromptDeliveries prioritizes initiating inputs before passive
// status hints. The Router must not start a prompt for passive hints alone.
func (w *Writer) PendingAgentPromptDeliveries(agentID string, limit int) ([]AgentDelivery, error) {
	a, err := w.Agent(agentID)
	if err != nil {
		return nil, err
	}
	return w.pendingAgentDeliveries(a, "", time.Now().UnixMilli(), limit, true)
}

func (w *Writer) pendingAgentDeliveries(a AgentRef, mode DeliveryMode, at int64, limit int, standalone bool) ([]AgentDelivery, error) {
	if !w.botAgents {
		return nil, ErrBotAgentsDisabled
	}
	if !agentOneOf(string(mode), "", string(DeliveryQueue), string(DeliveryPiggyback), string(DeliveryInterrupt)) {
		return nil, ErrBotConflict
	}
	rows, err := w.tx.QueryContext(w.ctx, `SELECT b.id,COALESCE(b.delivery,'piggyback'),COALESCE(d.claim_state,'pending'),COALESCE(d.claim_state='replay',0), n.message_id IS NOT NULL AS passive
 FROM bot_inbox i JOIN bot_messages b ON b.id=i.message_id
 LEFT JOIN bot_agent_deliveries d ON d.message_id=i.message_id AND d.recipient=i.recipient
 LEFT JOIN bot_merge_agent_notices n ON n.message_id=b.id AND i.recipient='agent:'||n.agent_id
 WHERE i.recipient=? AND b.conversation_id=? AND i.copy=0 AND i.ready_at<=? AND i.processed_at IS NULL
 AND i.state IN ('sending','delivered') AND (d.message_id IS NULL OR (d.claim_state IN ('released','replay')
 AND (d.request_id<>'' OR NOT EXISTS (SELECT 1 FROM bot_agent_turns t WHERE t.agent_id=d.agent_id AND t.turn_no=d.turn_no AND t.`+activeAgentPrompt+`))))
 AND (d.request_id IS NULL OR d.request_id='' OR d.claim_state<>'released' OR NOT EXISTS (`+agentMCPReturnEvidence+` AND e.agent_id=d.agent_id AND e.message_id=d.message_id))
 AND (?='' OR COALESCE(b.delivery,'piggyback')=?) AND NOT EXISTS (`+agentAskReservation+`)
 ORDER BY CASE WHEN ? THEN passive ELSE 0 END,i.message_seq,b.id LIMIT ?`, "agent:"+a.ID, a.ConversationID, at, mode, mode,
		a.ID, a.RuntimeEpoch, a.SessionIncarnation, standalone, agentLimit(limit))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AgentDelivery{}
	for rows.Next() {
		var d AgentDelivery
		if err := rows.Scan(&d.MessageID, &d.Mode, &d.ClaimState, &d.Replayed, &d.Passive); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func (w *Writer) checkedDeliveryTurn(in PromptIntent) (AgentRef, PromptIntent, error) {
	if !w.botAgents {
		return AgentRef{}, PromptIntent{}, ErrBotAgentsDisabled
	}
	a, err := w.Agent(in.AgentID)
	if err != nil {
		return a, PromptIntent{}, err
	}
	t, err := w.agentPrompt(in.AgentID, in.TurnNo)
	if err != nil {
		return a, t, err
	}
	if in.RuntimeEpoch != a.RuntimeEpoch || in.RuntimeEpoch != t.RuntimeEpoch || in.SessionIncarnation != a.SessionIncarnation ||
		in.SessionIncarnation != t.SessionIncarnation || in.Version != 0 && in.Version != t.Version {
		return a, t, ErrBotConflict
	}
	return a, t, nil
}

func (w *Writer) AgentTurnDeliveries(turn PromptIntent) ([]AgentDelivery, error) {
	a, t, err := w.checkedDeliveryTurn(turn)
	if err != nil {
		return nil, err
	}
	rows, err := w.tx.QueryContext(w.ctx, `SELECT d.message_id,d.request_id,COALESCE(b.delivery,'piggyback'),d.claim_state,d.delivered_seq>0,d.replayed
 FROM bot_agent_deliveries d JOIN bot_messages b ON b.id=d.message_id
 WHERE d.agent_id=? AND d.turn_no=? AND d.runtime_epoch=? AND d.incarnation=? AND d.recipient=? AND b.conversation_id=?
 AND d.claim_state IN ('claimed','uncertain') ORDER BY b.message_seq,b.id`, a.ID, t.TurnNo, t.RuntimeEpoch, t.SessionIncarnation, "agent:"+a.ID, a.ConversationID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AgentDelivery{}
	for rows.Next() {
		var d AgentDelivery
		if err := rows.Scan(&d.MessageID, &d.RequestID, &d.Mode, &d.ClaimState, &d.Accepted, &d.Replayed); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// ReturnedAgentDelivery resolves an ACK ID to proof for the actual MCP batch.
func (w *Writer) ReturnedAgentDelivery(agentID, messageID string) (DeliveryEvidence, error) {
	if !w.botAgents {
		return DeliveryEvidence{}, ErrBotAgentsDisabled
	}
	a, err := w.Agent(agentID)
	if err != nil {
		return DeliveryEvidence{}, err
	}
	return agentRecord[DeliveryEvidence](w.ctx, w.tx, `SELECT e.payload FROM bot_agent_deliveries d
 JOIN events e ON e.seq=d.delivered_seq JOIN bot_messages b ON b.id=d.message_id
 WHERE d.agent_id=? AND d.message_id=? AND d.recipient=? AND b.conversation_id=? AND d.request_id<>''
 AND d.runtime_epoch=? AND d.incarnation=? AND d.claim_state IN ('claimed','uncertain') AND e.type=?
 AND json_extract(e.payload,'$.Kind')='inbox_returned'`, agentID, messageID, "agent:"+agentID, a.ConversationID,
		a.RuntimeEpoch, a.SessionIncarnation, event.BotAgentDeliverySeen)
}

// agentMCPReturn validates a trusted transport observation against the original
// batch, not the live owner. Committing a call required every result ID to be
// claimed by that prompt; releasing it kept that exact batch and its binding.
func (w *Writer) agentMCPReturn(p DeliveryEvidence) (current, record bool, err error) {
	if !agentKey(p.EvidenceID) || p.ObservedAt <= 0 || p.RequestID == "" {
		return false, false, ErrBotConflict
	}
	call, err := w.agentCallRecord(p.AgentID, p.RequestID)
	if err != nil {
		return false, false, errOrConflictUnlessDB(err)
	}
	if call.TurnNo != p.TurnNo || call.RuntimeEpoch != p.RuntimeEpoch || !slices.Contains(call.ResultMessageIDs, p.MessageID) {
		return false, false, ErrBotConflict
	}
	t, err := w.agentPrompt(p.AgentID, p.TurnNo)
	if err != nil {
		return false, false, errOrConflictUnlessDB(err)
	}
	if t.RuntimeEpoch != p.RuntimeEpoch || t.SessionIncarnation != p.SessionIncarnation {
		return false, false, ErrBotConflict
	}
	switch {
	case call.State == "committed" && call.Release == nil:
		if !agentOneOf(t.State, "intended", "accepted", "running", "done", "cancelling", "cancelled") {
			return false, false, ErrBotConflict
		}
	case call.State == "rejected" && call.Release != nil:
		r := call.Release
		if r.AgentID != p.AgentID || r.RequestID != p.RequestID || r.TurnNo != p.TurnNo ||
			r.RuntimeEpoch != p.RuntimeEpoch || r.SessionIncarnation != p.SessionIncarnation {
			return false, false, ErrBotConflict
		}
	default:
		return false, false, ErrBotConflict
	}
	a, err := w.Agent(p.AgentID)
	if err != nil {
		return false, false, err
	}
	recipient := "agent:" + p.AgentID
	row, err := w.agentInboxEntry(p.MessageID, recipient)
	if err != nil {
		return false, false, errOrConflictUnlessDB(err)
	}
	if row.Copy || row.ConversationID != a.ConversationID {
		return false, false, ErrBotConflict
	}
	slot, err := w.agentDeliverySlot(p.MessageID, recipient)
	if err != nil {
		return false, false, errOrConflictUnlessDB(err)
	}
	if call.Release == nil && slot.matches(t, p.RequestID) && slot.current() {
		// Even if a retired claim won the public receipt, only evidence of
		// this specific result makes the current claim eligible for ACK.
		return true, slot.DeliveredSeq == 0, nil
	}
	if row.Receipt.DeliveredAt != 0 {
		return false, false, nil
	}
	if call.Release == nil {
		return false, false, ErrBotConflict
	}
	return false, true, nil
}

func projectAgentMCPReturn(w *Writer, ev event.Event, p DeliveryEvidence) error {
	current, record, err := w.agentMCPReturn(p)
	if err != nil || !record || ev.TS != p.ObservedAt {
		return errOrConflict(err)
	}
	if err := w.agentExec(`INSERT INTO bot_agent_delivery_evidence(agent_id,message_id,evidence_id,kind,record) VALUES(?,?,?,?,?)`,
		p.AgentID, p.MessageID, p.EvidenceID, p.Kind, agentRecordJSON(p)); err != nil {
		return err
	}
	recipient := "agent:" + p.AgentID
	if current {
		if err := w.agentExec(`UPDATE bot_agent_deliveries SET delivered_seq=?,claim_state='claimed' WHERE message_id=? AND recipient=?`,
			ev.Seq, p.MessageID, recipient); err != nil {
			return err
		}
	}
	return w.recordBotReceipt(p.MessageID, recipient, "delivered", "", false, p.ObservedAt, true)
}

type agentDeliveryEnd struct {
	AgentID, Reason                                   string
	TurnNo, RuntimeEpoch, SessionIncarnation, Version int64
}

// EndAgentDeliveries does not infer non-return from an ended turn. A proven
// unsent prompt can release its batch; an unresolved MCP result stays fenced.
func (w *Writer) EndAgentDeliveries(turn PromptIntent, reason string) error {
	p := agentDeliveryEnd{turn.AgentID, reason, turn.TurnNo, turn.RuntimeEpoch, turn.SessionIncarnation, turn.Version}
	_, err := w.appendAgentFact(event.BotAgentDeliveryEnded, "", 0, p)
	return err
}

func projectAgentDeliveryEnd(w *Writer, _ event.Event, p agentDeliveryEnd) error {
	a, t, err := w.checkedDeliveryTurn(PromptIntent{AgentID: p.AgentID, TurnNo: p.TurnNo, RuntimeEpoch: p.RuntimeEpoch,
		SessionIncarnation: p.SessionIncarnation, Version: p.Version})
	if err != nil {
		return err
	}
	if p.Version != t.Version || !agentOneOf(t.State, "intended", "accepted", "running", "cancelling") ||
		!agentOneOf(p.Reason, "done", "cancelled", "paused", "unsent", "uncertain") {
		return ErrBotConflict
	}
	if p.Reason == "unsent" {
		var accepted bool
		if t.State != "intended" {
			return ErrBotConflict
		}
		if err := w.tx.QueryRowContext(w.ctx, `SELECT EXISTS(SELECT 1 FROM bot_agent_deliveries WHERE agent_id=? AND turn_no=? AND delivered_seq>0)
 OR EXISTS(SELECT 1 FROM bot_agent_calls WHERE agent_id=? AND turn_no=?)`, a.ID, t.TurnNo, a.ID, t.TurnNo).Scan(&accepted); err != nil || accepted {
			return errOrConflict(err)
		}
	}
	_, err = w.tx.ExecContext(w.ctx, `UPDATE bot_agent_deliveries SET claim_state=CASE
 WHEN ?='unsent' AND request_id='' THEN 'released'
 WHEN ?='cancelled' AND request_id='' AND delivered_seq>0
 AND NOT EXISTS(SELECT 1 FROM bot_merge_agent_notices n WHERE n.message_id=bot_agent_deliveries.message_id AND n.agent_id=bot_agent_deliveries.agent_id) THEN 'replay'
 WHEN delivered_seq=0 THEN 'uncertain' ELSE claim_state END
 WHERE agent_id=? AND turn_no=? AND runtime_epoch=? AND incarnation=? AND claim_state IN ('claimed','uncertain') AND processed_seq=0`,
		p.Reason, p.Reason, a.ID, t.TurnNo, t.RuntimeEpoch, t.SessionIncarnation)
	return err
}

// AgentMCPRelease is an observation supplied by the trusted transport, never
// inferred from a timeout, closed turn, or missing ACK.
type AgentMCPRelease struct {
	AgentID, RequestID, Reason, EvidenceID   string
	TurnNo, RuntimeEpoch, SessionIncarnation int64
}

type agentCallRecord struct {
	AgentCall
	Release *AgentMCPRelease `json:",omitempty"`
}

func (w *Writer) agentCallRecord(agentID, requestID string) (agentCallRecord, error) {
	return agentRecord[agentCallRecord](w.ctx, w.tx, `SELECT record FROM bot_agent_calls WHERE agent_id=? AND request_id=?`, agentID, requestID)
}

// ReleaseAgentMCPDelivery retires a definitively unreturned result without
// rolling back the original tool side effects or public receipts.
func (w *Writer) ReleaseAgentMCPDelivery(release AgentMCPRelease) error {
	if !w.botAgents {
		return ErrBotAgentsDisabled
	}
	if _, _, err := w.checkedDeliveryTurn(PromptIntent{AgentID: release.AgentID, TurnNo: release.TurnNo, RuntimeEpoch: release.RuntimeEpoch,
		SessionIncarnation: release.SessionIncarnation}); err != nil {
		return err
	}
	old, err := w.agentCallRecord(release.AgentID, release.RequestID)
	if err != nil {
		return err
	}
	if old.Release != nil {
		if *old.Release == release {
			return nil
		}
		return ErrBotConflict
	}
	_, err = w.appendAgentFact(event.BotAgentMCPReleased, "", 0, release)
	return err
}

func projectAgentMCPRelease(w *Writer, ev event.Event, p AgentMCPRelease) error {
	a, t, err := w.checkedDeliveryTurn(PromptIntent{AgentID: p.AgentID, TurnNo: p.TurnNo, RuntimeEpoch: p.RuntimeEpoch,
		SessionIncarnation: p.SessionIncarnation})
	if err != nil {
		return err
	}
	c, err := w.agentCallRecord(p.AgentID, p.RequestID)
	if err != nil {
		return err
	}
	if !agentKey(p.EvidenceID) || !agentOneOf(p.Reason, "not_dispatched", "not_returned") || c.State != "committed" || c.Release != nil ||
		c.TurnNo != t.TurnNo || c.RuntimeEpoch != t.RuntimeEpoch {
		return ErrBotConflict
	}
	for _, id := range c.ResultMessageIDs {
		slot, err := w.agentDeliverySlot(id, "agent:"+a.ID)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		if !slot.matches(t, p.RequestID) || !slot.current() || slot.DeliveredSeq != 0 || slot.ProcessedSeq != 0 {
			return ErrBotConflict
		}
		if err := w.agentExec(`UPDATE bot_agent_deliveries SET claim_state='released' WHERE message_id=? AND recipient=?`, id, "agent:"+a.ID); err != nil {
			return err
		}
	}
	// A retry of this business key cannot send the retired batch again.
	c.State, c.Version, c.Release = "rejected", ev.Seq, &p
	return w.agentExec(`UPDATE bot_agent_calls SET record=? WHERE agent_id=? AND request_id=?`, agentRecordJSON(c), p.AgentID, p.RequestID)
}
