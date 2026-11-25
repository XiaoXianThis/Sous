package store

import (
	"slices"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
)

type agentSessionLoss struct {
	AgentID, ConversationID, IntentHash                       string
	RuntimeEpoch, Incarnation, InterruptionSeq, IntentVersion int64
}

// MarkRecoverySessionLost is for the trusted recovery adapter after it has
// established that the interrupted session cannot be resumed. ref names the
// old incarnation; runtimeEpoch is the current owner, not the old turn epoch.
// No execution lease, replacement session or active delegation is required.
func (w *Writer) MarkRecoverySessionLost(ref AgentRef, runtimeEpoch, incarnation int64, intent ResumeIntent) error {
	if !w.botAgents {
		return ErrBotAgentsDisabled
	}
	if ref.SessionIncarnation != incarnation || ref.RuntimeEpoch <= 0 || ref.RuntimeEpoch > runtimeEpoch ||
		intent.AgentID != ref.ID || intent.RuntimeEpoch != runtimeEpoch || intent.SessionIncarnation != incarnation ||
		intent.CreatedEpoch != 0 && intent.CreatedEpoch != runtimeEpoch {
		return ErrBotConflict
	}
	p := agentSessionLoss{AgentID: ref.ID, ConversationID: ref.ConversationID, RuntimeEpoch: runtimeEpoch,
		Incarnation: incarnation, InterruptionSeq: intent.InterruptionSeq, IntentVersion: intent.Version, IntentHash: intent.IntentHash}
	a, err := w.checkAgentSessionLoss(ref.TaskID, p)
	if err != nil {
		return err
	}
	rows, err := w.agentSessionLossRows(a, incarnation)
	if err != nil || len(rows) == 0 {
		return err
	}
	_, err = w.appendAgentFact(event.BotAgentSessionLost, a.TaskID, 0, p)
	return err
}

func (w *Writer) checkAgentSessionLoss(taskID string, p agentSessionLoss) (AgentRef, error) {
	if p.RuntimeEpoch <= 0 || p.Incarnation <= 0 || p.InterruptionSeq <= 0 || p.IntentVersion <= p.InterruptionSeq || !agentKey(p.IntentHash) {
		return AgentRef{}, ErrBotConflict
	}
	a, err := w.Agent(p.AgentID)
	if err != nil {
		return a, errOrConflictUnlessDB(err)
	}
	if a.TaskID != taskID || a.ConversationID != p.ConversationID || p.RuntimeEpoch != a.RuntimeEpoch ||
		a.SessionIncarnation < p.Incarnation || a.SessionIncarnation-p.Incarnation > 1 {
		return a, ErrBotConflict
	}
	intent, err := readAgentResume(w.ctx, w.tx, a.ID, p.InterruptionSeq)
	if err != nil {
		return a, errOrConflictUnlessDB(err)
	}
	if intent.CreatedEpoch != p.RuntimeEpoch || intent.SessionIncarnation != p.Incarnation ||
		intent.IntentHash != p.IntentHash || intent.Version < p.IntentVersion {
		return a, ErrBotConflict
	}
	var exact bool
	err = w.tx.QueryRowContext(w.ctx, `SELECT EXISTS(SELECT 1 FROM events e JOIN bot_agent_turns t
 ON t.agent_id=json_extract(e.payload,'$.AgentID') AND t.turn_no=json_extract(e.payload,'$.TurnNo')
 WHERE e.seq=? AND e.type=? AND e.actor=? AND t.agent_id=? AND t.state='interrupted' AND t.intent_key<>?
 AND json_extract(e.payload,'$.State')='interrupted' AND json_extract(t.record,'$.SessionIncarnation')=?
 AND json_extract(t.record,'$.RuntimeEpoch')<=?)`, p.InterruptionSeq, event.BotAgentPromptState, event.ActorSystem,
		a.ID, agentLaunchAnchorKey, p.Incarnation, p.RuntimeEpoch).Scan(&exact)
	if err != nil || !exact {
		return a, errOrConflict(err)
	}
	return a, nil
}

func projectAgentSessionLoss(w *Writer, ev event.Event, p agentSessionLoss) error {
	a, err := w.checkAgentSessionLoss(ev.TaskID, p)
	if err != nil {
		return err
	}
	return w.markAgentSessionLost(ev.TS, a, p.Incarnation)
}

func (w *Writer) agentSessionLossRows(a AgentRef, incarnation int64) ([]BotInboxEntry, error) {
	return botInboxRows(w.ctx, w.tx, `WHERE i.recipient=? AND b.conversation_id=? AND i.copy=0
 AND i.state IN ('read','replied') AND i.session_lost=0
 AND EXISTS(SELECT 1 FROM bot_agent_deliveries d WHERE d.message_id=i.message_id AND d.recipient=i.recipient AND d.incarnation=?)`,
		"agent:"+a.ID, a.ConversationID, incarnation)
}

func (w *Writer) markAgentSessionLost(at int64, a AgentRef, incarnation int64) error {
	rows, err := w.agentSessionLossRows(a, incarnation)
	if err != nil {
		return err
	}
	for _, m := range rows {
		if err := w.recordBotReceipt(m.MessageID, m.Receipt.Recipient, m.Receipt.State, "", true, at, true); err != nil {
			return err
		}
	}
	return nil
}

// Before replacement, only the private loss fact in this very writer can
// annotate the still-current incarnation. A public receipt alone cannot.
func (w *Writer) hasAgentSessionLoss(at int64, a AgentRef, incarnation int64) bool {
	for _, ev := range slices.Backward(w.events) {
		if ev.Type == event.BotAgentSessionLost && ev.TaskID == a.TaskID && ev.TS == at {
			var p agentSessionLoss
			if ev.Decode(&p) == nil && p.AgentID == a.ID && p.RuntimeEpoch == a.RuntimeEpoch && p.Incarnation == incarnation {
				return true
			}
		}
	}
	return false
}
