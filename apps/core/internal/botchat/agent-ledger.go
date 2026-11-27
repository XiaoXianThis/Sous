package botchat

import "github.com/XiaoXianThis/Sous/apps/core/internal/store"

// NewAgentLedger binds the P3 router to the caller's eventlog writer. It never
// opens a transaction or treats a wire send as delivery evidence.
func NewAgentLedger(w *store.Writer) AgentLedger {
	if w == nil {
		return nil
	}
	return writerAgentLedger{w}
}

type writerAgentLedger struct{ *store.Writer }

func (w writerAgentLedger) PendingAgentDeliveries(id string, mode store.DeliveryMode, limit int) ([]AgentDelivery, error) {
	rows, err := w.Writer.PendingAgentDeliveries(id, mode, limit)
	return agentDeliveryView(rows), err
}

func (w writerAgentLedger) PendingAgentPromptDeliveries(id string, limit int) ([]AgentDelivery, error) {
	rows, err := w.Writer.PendingAgentPromptDeliveries(id, limit)
	return agentDeliveryView(rows), err
}

func (w writerAgentLedger) AgentTurnDeliveries(turn store.PromptIntent) ([]AgentDelivery, error) {
	rows, err := w.Writer.AgentTurnDeliveries(turn)
	return agentDeliveryView(rows), err
}

func agentDeliveryView(rows []store.AgentDelivery) []AgentDelivery {
	out := make([]AgentDelivery, len(rows))
	for i, d := range rows {
		out[i] = AgentDelivery{MessageID: d.MessageID, RequestID: d.RequestID, Accepted: d.Accepted, Replayed: d.Replayed, Passive: d.Passive}
	}
	return out
}

func (w writerAgentLedger) PutInterrupt(in AgentInterruptIntent) (bool, error) {
	return w.Writer.PutInterrupt(storeInterrupt(in))
}

func (w writerAgentLedger) AgentInterrupt(id string, turnNo int64) (AgentInterruptIntent, error) {
	in, err := w.Writer.AgentInterrupt(id, turnNo)
	if err != nil {
		return AgentInterruptIntent{}, err
	}
	return AgentInterruptIntent{
		Binding: AgentBinding{in.AgentID, in.RuntimeEpoch, in.SessionIncarnation},
		TurnNo:  in.TurnNo, MessageID: in.MessageID, State: in.State, version: in.Version,
	}, nil
}

func (w writerAgentLedger) SetAgentInterrupt(in AgentInterruptIntent, state string) error {
	return w.Writer.SetAgentInterrupt(storeInterrupt(in), state)
}

func storeInterrupt(in AgentInterruptIntent) store.AgentInterruptIntent {
	return store.AgentInterruptIntent{AgentID: in.Binding.AgentID, RuntimeEpoch: in.Binding.RuntimeEpoch,
		SessionIncarnation: in.Binding.SessionIncarnation, TurnNo: in.TurnNo, MessageID: in.MessageID, State: in.State, Version: in.version}
}

func (w writerAgentLedger) PutAgentCall(call store.AgentCall, expectedVersion int64, hasMore bool) error {
	call.ResultHasMore = hasMore
	return w.Writer.PutAgentCall(call, expectedVersion)
}
