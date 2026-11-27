package store

import (
	"context"
	"errors"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
)

// AgentInterruptIntent is bound to a turn and its original transport. An
// uncertain cancel is still a fence, even if the old turn is already closed.
type AgentInterruptIntent struct {
	AgentID, MessageID, State                         string
	TurnNo, RuntimeEpoch, SessionIncarnation, Version int64
}

func readAgentInterrupt(ctx context.Context, q botQuerier, agentID string, turnNo int64) (AgentInterruptIntent, error) {
	if turnNo == 0 {
		return agentRecord[AgentInterruptIntent](ctx, q, `SELECT record FROM bot_agent_interrupts WHERE agent_id=? AND state IN ('intended','uncertain')`, agentID)
	}
	return agentRecord[AgentInterruptIntent](ctx, q, `SELECT record FROM bot_agent_interrupts WHERE agent_id=? AND turn_no=?`, agentID, turnNo)
}

func (s *Store) AgentInterrupt(ctx context.Context, agentID string, turnNo int64) (AgentInterruptIntent, error) {
	return readAgentInterrupt(ctx, s.db, agentID, turnNo)
}

// AgentInterrupt with turnNo=0 reads only the unresolved fence.
func (w *Writer) AgentInterrupt(agentID string, turnNo int64) (AgentInterruptIntent, error) {
	return readAgentInterrupt(w.ctx, w.tx, agentID, turnNo)
}

func sameAgentInterrupt(a, b AgentInterruptIntent) bool {
	return a.AgentID == b.AgentID && a.TurnNo == b.TurnNo && a.MessageID == b.MessageID &&
		a.RuntimeEpoch == b.RuntimeEpoch && a.SessionIncarnation == b.SessionIncarnation
}

type agentInterruptChange struct {
	Intent       AgentInterruptIntent
	OwnerEpoch   int64
	EvidenceID   string
	StopEvidence *AgentDrainEvidence `json:",omitempty"`
}

// PutInterrupt reserves one cancel before transport sees it. False is a
// replay only, never permission to dispatch the control a second time.
func (w *Writer) PutInterrupt(in AgentInterruptIntent) (bool, error) {
	if _, _, err := w.checkedDeliveryTurn(in.prompt()); err != nil {
		return false, err
	}
	old, err := w.AgentInterrupt(in.AgentID, in.TurnNo)
	if err == nil {
		if !sameAgentInterrupt(old, in) {
			return false, ErrBotConflict
		}
		return false, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return false, err
	}
	in.State, in.Version = "intended", 0
	_, err = w.appendAgentFact(event.BotAgentInterruptPut, "", 0, agentInterruptChange{Intent: in, OwnerEpoch: in.RuntimeEpoch})
	return err == nil, err
}

func (in AgentInterruptIntent) prompt() PromptIntent {
	return PromptIntent{AgentID: in.AgentID, TurnNo: in.TurnNo, RuntimeEpoch: in.RuntimeEpoch, SessionIncarnation: in.SessionIncarnation}
}

// SetAgentInterrupt accepts a trusted matching drain, or retains the fence
// on failed/uncertain control. The caller closes the drained turn first.
func (w *Writer) SetAgentInterrupt(in AgentInterruptIntent, state string) error {
	if _, _, err := w.checkedDeliveryTurn(in.prompt()); err != nil {
		return err
	}
	if state == "failed" {
		state = "uncertain"
	}
	return w.updateAgentInterrupt(in, state, in.RuntimeEpoch, "")
}

// ReconcileAgentInterrupt retires a stale fence after the current owner has
// proved that the old process cannot act. It does not claim an ACP drain.
func (w *Writer) ReconcileAgentInterrupt(in AgentInterruptIntent, ownerEpoch int64, evidenceID string) error {
	if !w.botAgents {
		return ErrBotAgentsDisabled
	}
	a, err := w.Agent(in.AgentID)
	if err != nil {
		return err
	}
	if !agentKey(evidenceID) || ownerEpoch != a.RuntimeEpoch || ownerEpoch <= in.RuntimeEpoch {
		return ErrBotConflict
	}
	return w.updateAgentInterrupt(in, "retired", ownerEpoch, evidenceID)
}

func (w *Writer) updateAgentInterrupt(in AgentInterruptIntent, state string, ownerEpoch int64, evidenceID string) error {
	if !agentOneOf(state, "uncertain", "drained", "retired") || (state == "retired") != (evidenceID != "") {
		return ErrBotConflict
	}
	old, err := w.AgentInterrupt(in.AgentID, in.TurnNo)
	if err != nil {
		return err
	}
	if !sameAgentInterrupt(in, old) {
		return ErrBotConflict
	}
	if old.State == state {
		return nil
	}
	if in.Version != 0 && in.Version != old.Version || !agentOneOf(old.State, "intended", "uncertain") {
		return ErrBotConflict
	}
	old.State = state
	_, err = w.appendAgentFact(event.BotAgentInterruptPut, "", 0, agentInterruptChange{Intent: old, OwnerEpoch: ownerEpoch, EvidenceID: evidenceID})
	return err
}

func projectAgentInterrupt(w *Writer, ev event.Event, p agentInterruptChange) error {
	in := p.Intent
	a, err := w.Agent(in.AgentID)
	if err != nil {
		return err
	}
	t, err := w.agentPrompt(in.AgentID, in.TurnNo)
	if err != nil {
		return err
	}
	if a.RuntimeEpoch != p.OwnerEpoch || t.RuntimeEpoch != in.RuntimeEpoch || t.SessionIncarnation != in.SessionIncarnation {
		return ErrBotConflict
	}
	active := agentOneOf(t.State, "intended", "accepted", "running", "cancelling")
	if p.StopEvidence != nil {
		if in.State != "retired" || p.OwnerEpoch != in.RuntimeEpoch || p.EvidenceID != p.StopEvidence.ID || active {
			return ErrBotConflict
		}
		if err := w.checkStoppedAgentInterrupt(a, in, *p.StopEvidence); err != nil {
			return err
		}
	} else if in.State == "retired" {
		if p.OwnerEpoch <= in.RuntimeEpoch || !agentKey(p.EvidenceID) || active {
			return ErrBotConflict
		}
	} else if in.RuntimeEpoch != p.OwnerEpoch || a.SessionIncarnation != in.SessionIncarnation || p.EvidenceID != "" {
		return ErrBotConflict
	}
	old, err := w.AgentInterrupt(in.AgentID, in.TurnNo)
	if err := agentVersion(in.Version, old.Version, err); err != nil {
		return err
	}
	if old.Version == 0 {
		if in.State != "intended" || !active {
			return ErrBotConflict
		}
		if err := w.checkAgentDelegation(a.DelegationID, a.BotID, a.ProjectID, ev.TS); err != nil {
			return err
		}
		pending, err := w.pendingAgentDeliveries(a, DeliveryInterrupt, ev.TS, 1, false)
		if err != nil {
			return err
		}
		if len(pending) == 0 || pending[0].MessageID != in.MessageID {
			return ErrBotConflict
		}
	} else if !sameAgentInterrupt(in, old) || !agentOneOf(old.State, "intended", "uncertain") ||
		!agentOneOf(in.State, "uncertain", "drained", "retired") || in.State == "drained" && active {
		return ErrBotConflict
	}
	in.Version = ev.Seq
	return w.agentExec(`INSERT INTO bot_agent_interrupts(agent_id,turn_no,record) VALUES(?,?,?) ON CONFLICT(agent_id,turn_no)
 DO UPDATE SET record=excluded.record`, in.AgentID, in.TurnNo, agentRecordJSON(in))
}
