package store

import "github.com/XiaoXianThis/Sous/apps/core/internal/event"

// AgentDrainEvidence identifies the exact execution owner fenced by the
// trusted host. An ACP acknowledgement is not OS/VM drain evidence.
type AgentDrainEvidence struct {
	ID, TaskID, AgentID, LeaseID, Source string // Source is os or vm.
	RuntimeEpoch, SessionIncarnation     int64
}

// RetireStoppedAgentInterrupt settles an interrupt of the current owner after
// explicit revocation and host drain. It neither claims an ACP drain nor
// releases the lease. The caller closes the original prompt first.
func (w *Writer) RetireStoppedAgentInterrupt(in AgentInterruptIntent, ownerEpoch int64, evidence AgentDrainEvidence) error {
	if !w.botAgents {
		return ErrBotAgentsDisabled
	}
	if in.TurnNo <= 0 || ownerEpoch <= 0 || ownerEpoch != in.RuntimeEpoch {
		return ErrBotConflict
	}
	old, err := w.AgentInterrupt(in.AgentID, in.TurnNo)
	if err != nil {
		return errOrConflictUnlessDB(err)
	}
	if !sameAgentInterrupt(in, old) {
		return ErrBotConflict
	}
	if old.State == "retired" {
		return w.replayStoppedAgentInterrupt(in, old, ownerEpoch, evidence)
	}
	if !agentOneOf(old.State, "intended", "uncertain") || in.Version != 0 && in.Version != old.Version {
		return ErrBotConflict
	}
	old.State = "retired"
	_, err = w.appendAgentFact(event.BotAgentInterruptPut, "", 0, agentInterruptChange{
		Intent: old, OwnerEpoch: ownerEpoch, EvidenceID: evidence.ID, StopEvidence: &evidence,
	})
	return err
}

func (w *Writer) replayStoppedAgentInterrupt(in, old AgentInterruptIntent, ownerEpoch int64, evidence AgentDrainEvidence) error {
	prior, err := agentRecord[agentInterruptChange](w.ctx, w.tx, `SELECT payload FROM events WHERE seq=? AND type=?`, old.Version, event.BotAgentInterruptPut)
	if err != nil {
		return errOrConflictUnlessDB(err)
	}
	if prior.OwnerEpoch != ownerEpoch || prior.StopEvidence == nil || *prior.StopEvidence != evidence ||
		in.Version != 0 && in.Version != prior.Intent.Version && in.Version != old.Version {
		return ErrBotConflict
	}
	a, err := w.Agent(in.AgentID)
	if err != nil {
		return errOrConflictUnlessDB(err)
	}
	return w.checkStoppedAgentInterrupt(a, old, evidence)
}

func (w *Writer) checkStoppedAgentInterrupt(a AgentRef, in AgentInterruptIntent, p AgentDrainEvidence) error {
	if !agentKey(p.ID) || !agentKey(p.LeaseID) || !agentOneOf(p.Source, "os", "vm") || p.TaskID != a.TaskID || p.AgentID != a.ID ||
		p.RuntimeEpoch != a.RuntimeEpoch || in.RuntimeEpoch != a.RuntimeEpoch || p.SessionIncarnation <= 0 ||
		p.SessionIncarnation != a.SessionIncarnation || in.SessionIncarnation != a.SessionIncarnation {
		return ErrBotConflict
	}
	owner, err := w.agentWorkOwner(a.TaskID)
	if err != nil {
		return errOrConflictUnlessDB(err)
	}
	if !owner.p3() || owner.BotID != a.BotID || owner.ProjectID != a.ProjectID || owner.DelegationID != a.DelegationID {
		return ErrBotConflict
	}
	if err := w.requireStoppedAgentDelegation(owner); err != nil {
		return err
	}
	// Check the latest execution lease, not an arbitrary historical lease
	// named by the caller. A pre-session claim may not yet name an agent.
	r, err := agentRecord[resourceLeaseRecord](w.ctx, w.tx, `SELECT record FROM bot_work_leases WHERE task_id=? AND kind='execution' ORDER BY acquired_seq DESC LIMIT 1`, a.TaskID)
	if err != nil {
		return errOrConflictUnlessDB(err)
	}
	l := resourceWithSource(r)
	release := LeaseRelease{LeaseID: p.LeaseID, RuntimeEpoch: p.RuntimeEpoch, Kind: "exited", EvidenceID: p.ID}
	if l.ID != p.LeaseID || l.BotID != a.BotID || l.ProjectID != a.ProjectID || l.RuntimeEpoch != p.RuntimeEpoch || l.AgentID != "" && l.AgentID != a.ID ||
		!samePoolBinding(l.Pool, a.Pool) || !agentOneOf(l.State, "active", "draining") && (l.State != "released" || r.Release == nil || *r.Release != release) {
		return ErrBotConflict
	}
	// The lease must predate the original interrupt; a paused/reacquired
	// lease may have the same runtime epoch and incarnation.
	var original bool
	if err := w.tx.QueryRowContext(w.ctx, `SELECT EXISTS(SELECT 1 FROM events WHERE seq>? AND seq<=? AND type=?
 AND json_extract(payload,'$.Intent.AgentID')=? AND json_extract(payload,'$.Intent.TurnNo')=?
 AND json_extract(payload,'$.Intent.State')='intended')`, l.AcquiredSeq, in.Version, event.BotAgentInterruptPut, a.ID, in.TurnNo).Scan(&original); err != nil || !original {
		return errOrConflict(err)
	}
	return nil
}

func (w *Writer) requireStoppedAgentDelegation(owner agentWorkOwner) error {
	id := owner.DelegationID
	for depth := 0; depth < 64 && id != ""; depth++ {
		d, err := w.BotDelegation(id)
		if err != nil {
			return errOrConflictUnlessDB(err)
		}
		if d.BotID != owner.BotID || d.ProjectID != owner.ProjectID {
			return ErrBotConflict
		}
		if d.State == "stopped" {
			return nil
		}
		id = d.ParentID
	}
	return ErrBotConflict // Expiry or absence is not an explicit stop.
}
