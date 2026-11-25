package hub

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/XiaoXianThis/Sous/apps/core/internal/autowork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/eventlog"
	"github.com/XiaoXianThis/Sous/apps/core/internal/localrun"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

// find only returns the process registered for the exact owner, including
// incarnation and the current execution lease (if one is held).
type agentStopRuntime struct {
	log    *eventlog.Log
	runner agentRunner
	find   func(autowork.AgentStopTarget) (*agentRunnerProcess, *agentSession)
}

func (r agentStopRuntime) CancelPrompt(ctx context.Context, target autowork.AgentStopTarget) error {
	_, s := r.find(target)
	if s == nil {
		return nil
	}
	_, err := s.sendControl(ctx, "cancel", nil)
	return err
}

func (r agentStopRuntime) StopAgent(ctx context.Context, target autowork.AgentStopTarget) error {
	proc, s := r.find(target)
	if proc == nil {
		return nil
	}
	if target.Agent.State == "waiting_quota" && proc.quota != nil {
		// A parked runner refuses Guest frames. Close the host channel and let
		// the independent fence prove full drain, never thaw it for stop.
		proc.quota.close()
		proc.peer.Close()
		return nil
	}
	if s != nil {
		if _, err := s.sendControl(ctx, "stop", nil); err != nil {
			proc.peer.Close()
			return err
		}
	} else {
		proc.peer.Close()
	}
	return nil
}

// Only the runner's successful B fence is VM evidence. A closed pipe or an
// exited runner may precede a live Guest writer. Use the retained copy pin;
// stopping never requires the original directory grant to still exist.
func (r agentStopRuntime) DrainAgent(ctx context.Context, target autowork.AgentStopTarget) (out autowork.AgentDrainEvidence, err error) {
	ref, lease := target.Agent, target.Lease
	if ref.ID == "" {
		return out, errors.New("no durable agent copy owner to fence")
	}
	var copy store.CopyLease
	_, err = r.log.Write(ctx, func(w *store.Writer) error {
		live, err := w.Agent(ref.ID)
		if err != nil {
			return err
		}
		if !sameAgentSession(live, ref) {
			return store.ErrBotConflict
		}
		if lease.ID != "" {
			l, err := w.ResourceLease(lease.ID)
			if err != nil {
				return err
			}
			if l.TaskID != ref.TaskID || l.BotID != ref.BotID || l.ProjectID != ref.ProjectID || l.RuntimeEpoch != ref.RuntimeEpoch || l.Pool != ref.Pool ||
				l.Kind != store.WorkExecution || l.State == "released" || (l.AgentID != "" && l.AgentID != ref.ID) {
				return store.ErrBotConflict
			}
		}
		copy, err = w.CopyLease(ref.CopyID)
		return err
	})
	if err != nil {
		return out, err
	}
	if copy.AgentID != ref.ID || copy.TaskID != ref.TaskID || copy.ProjectID != ref.ProjectID || copy.RuntimeEpoch != ref.RuntimeEpoch {
		return out, store.ErrBotConflict
	}
	if copy.PhysicalKey == "" || copy.BaseManifestDigest == "" {
		return out, localrun.ErrAgentFenceUnproven // No trusted complete copy pin.
	}
	if proc, _ := r.find(target); proc != nil {
		if err := r.StopAgent(ctx, target); err != nil {
			proc.peer.Close()
		}
		_ = proc.wait(ctx) // Process status alone cannot prove drain.
		if err := ctx.Err(); err != nil {
			return out, err
		}
	}
	if err := r.runner.fence(ctx, agentFenceSpec(copy), copy.BaseManifestDigest); err != nil {
		return out, err
	}
	out = autowork.AgentDrainEvidence{TaskID: ref.TaskID, AgentID: ref.ID, LeaseID: lease.ID, RuntimeEpoch: ref.RuntimeEpoch,
		SessionIncarnation: ref.SessionIncarnation, Source: "vm", ID: fmt.Sprintf("vm-fence:%s:%d:%s", ref.ID, ref.RuntimeEpoch, lease.ID)}
	return out, nil
}

func agentFenceSpec(copy store.CopyLease) localrun.AgentCopySpec {
	return localrun.AgentCopySpec{Project: copy.ProjectID, Agent: copy.AgentID, PhysicalKey: copy.PhysicalKey,
		TargetRef: copy.TargetRef, BaseOID: copy.SourceBaseOID, Mode: localrun.AgentCopyMode(copy.Mode)}
}

func stopAgentSessions(ctx context.Context, w *store.Writer) ([]store.AgentRef, error) {
	rows, err := w.Tx().QueryContext(ctx, `SELECT id FROM bot_agent_sessions WHERE json_extract(record,'$.State') NOT IN ('stopped','closed') ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	refs := make([]store.AgentRef, 0, len(ids))
	for _, id := range ids {
		a, err := w.Agent(id)
		if err != nil {
			return nil, err
		}
		refs = append(refs, a)
	}
	return refs, nil
}

// Called only by C after its independent check of the exact VM proof and the
// committed revocation. Do not turn missing MCP return facts into receipt
// releases, or synthesize a recovery attempt to retire the prompt.
func settleStoppedAgent(ctx context.Context, w *store.Writer, target autowork.AgentStopTarget, evidence autowork.AgentDrainEvidence) error {
	a := target.Agent
	if a.ID == "" {
		return nil
	}
	turn, err := w.ActiveAgentPrompt(a.ID)
	if err == nil {
		if turn.CreatedEpoch == a.RuntimeEpoch {
			if err := w.EndAgentDeliveries(turn, "uncertain"); err != nil {
				return err
			}
			err = w.SetAgentPromptState(a.ID, turn.TurnNo, a.RuntimeEpoch, turn.Version, "stopped")
		} else {
			err = w.ReconcileAgentPrompt(a.ID, turn.TurnNo, a.RuntimeEpoch, turn.Version, "stopped")
		}
	}
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	in, err := w.AgentInterrupt(a.ID, 0)
	if err == nil {
		if in.RuntimeEpoch == a.RuntimeEpoch {
			err = w.RetireStoppedAgentInterrupt(in, a.RuntimeEpoch, store.AgentDrainEvidence{
				ID: evidence.ID, TaskID: evidence.TaskID, AgentID: evidence.AgentID, LeaseID: evidence.LeaseID,
				Source: evidence.Source, RuntimeEpoch: evidence.RuntimeEpoch, SessionIncarnation: evidence.SessionIncarnation,
			})
		} else {
			err = w.ReconcileAgentInterrupt(in, a.RuntimeEpoch, evidence.ID)
		}
	}
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	var seq, version, created int64
	err = w.Tx().QueryRowContext(ctx, `SELECT interruption_seq,json_extract(record,'$.Version'),
	 COALESCE(json_extract(record,'$.CreatedEpoch'),json_extract(record,'$.RuntimeEpoch'))
	 FROM bot_agent_recoveries WHERE agent_id=? AND state IN ('intended','accepted')`, a.ID).Scan(&seq, &version, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if created == a.RuntimeEpoch {
		return w.SetAgentResumeState(a.ID, seq, a.RuntimeEpoch, version, "blocked")
	}
	return w.ReconcileAgentResume(a.ID, seq, a.RuntimeEpoch, version, "blocked")
}
