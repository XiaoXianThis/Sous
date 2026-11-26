package autowork

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

type startupInterruption struct {
	TaskID, AgentID string
	Seq             int64 // first durable unresolved interruption, zero if missing
	Idle            bool  // fenced between turns; see StartupInterruption.Idle
}

type agentAnchorHooks struct {
	// sealLaunch reserves the copy and persists a starting AgentRef (no ACP
	// session yet) and the interrupted, never-sent PromptIntent anchor. It
	// must not mount, start a process, claim inbox inputs or begin recovery.
	sealLaunch func(context.Context, *store.Writer, agentClaim) (AgentInterruption, error)
	// startupInterrupted lists only launch/turn owners affected by real
	// process loss, after the startup fence. It reads existing anchors; it
	// must not create one to repair an unjournaled launch after the fact.
	startupInterrupted func(context.Context, *store.Writer) ([]startupInterruption, error)
}

func (h agentAnchorHooks) complete() bool { return h.sealLaunch != nil && h.startupInterrupted != nil }

func (s *Service) sealAgentLaunch(ctx context.Context, w *store.Writer, claim agentClaim) (*AgentInterruption, error) {
	if s.agents.anchors.sealLaunch == nil {
		return nil, errors.New("agent launch: pre-effect anchor writer unavailable")
	}
	lease, err := w.ResourceLease(claim.lease.ID)
	if err != nil {
		return nil, err
	}
	if _, err := w.AgentForTask(lease.TaskID); !errors.Is(err, store.ErrNotFound) {
		if err == nil {
			err = store.ErrBotConflict // Existing owners never enter a fresh launch.
		}
		return nil, err
	}
	i, err := s.agents.anchors.sealLaunch(ctx, w, claim)
	if err != nil {
		return nil, err
	}
	if err := checkLaunchAnchor(ctx, w, lease, i); err != nil {
		return nil, err
	}
	return &i, nil
}

func checkLaunchAnchor(ctx context.Context, w *store.Writer, lease store.ResourceLease, i AgentInterruption) error {
	a := i.Ref
	if lease.State != "active" || lease.Kind != store.WorkExecution || a.ID == "" || a.TaskID != lease.TaskID ||
		a.BotID != lease.BotID || a.ProjectID != lease.ProjectID || a.RuntimeEpoch != lease.RuntimeEpoch ||
		a.State != "starting" || a.ACPSessionID != "" || a.SessionIncarnation != 0 || a.CopyID == "" ||
		a.Version <= lease.AcquiredSeq || i.Seq <= a.Version || !quotaBindingMatches(a.Pool, lease.Pool) {
		return store.ErrBotConflict
	}
	live, err := w.Agent(a.ID)
	if err != nil {
		return err
	}
	if live != a {
		return store.ErrBotConflict
	}
	return checkInterruptionEvent(ctx, w, a.ID, a.RuntimeEpoch, i.Seq)
}

// The queue reader decides which interrupted turn is still eligible. Check
// its anchor against the event stream before admitting it; a task status,
// launch registration, turn number, checkpoint or arbitrary seq is not one.
func checkInterruptionEvent(ctx context.Context, w *store.Writer, agentID string, ownerEpoch, seq int64) error {
	if seq <= 0 || agentID == "" {
		return store.ErrBotConflict
	}
	var typ event.Type
	var raw []byte
	err := w.Tx().QueryRowContext(ctx, `SELECT type,payload FROM events WHERE seq=?`, seq).Scan(&typ, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return store.ErrBotConflict
	}
	if err != nil {
		return err
	}
	var p struct {
		AgentID              string
		TurnNo, RuntimeEpoch int64
		State                string
	}
	if typ != event.BotAgentPromptState || json.Unmarshal(raw, &p) != nil || p.AgentID != agentID || p.State != "interrupted" ||
		p.TurnNo <= 0 || p.RuntimeEpoch <= 0 || p.RuntimeEpoch > ownerEpoch {
		return store.ErrBotConflict
	}
	return nil
}

func checkAgentContinuation(w *store.Writer, lease store.ResourceLease) error {
	a, err := w.Agent(lease.AgentID)
	if err != nil {
		return err
	}
	if a.TaskID != lease.TaskID || a.RuntimeEpoch != lease.RuntimeEpoch || a.ACPSessionID == "" || a.SessionIncarnation <= 0 ||
		!quotaBindingMatches(a.Pool, lease.Pool) {
		return store.ErrBotConflict
	}
	switch a.State {
	case "ready", "running", "idle", "waiting_quota", "waiting_answer":
		return nil
	default:
		return store.ErrBotConflict
	}
}

// reconcileStartupAnchors does not claim a lease or invoke F. Anchored owners
// remain eligible for the same dispatch loop. Park unanchored owners without
// making up a sequence, releasing a lease or discarding the copy.
func (s *Service) reconcileStartupAnchors(ctx context.Context) error {
	_, err := s.log.Write(ctx, func(w *store.Writer) error {
		pending, err := s.agents.anchors.startupInterrupted(ctx, w)
		if err != nil {
			return err
		}
		for _, i := range pending {
			j, err := p3WorkInWriter(ctx, w, i.TaskID)
			if err != nil {
				return err
			}
			if !dispatchableAgentWork(j) {
				continue
			}
			_, stopped, err := agentDelegation(w, j, time.Now())
			if err != nil {
				return err
			}
			if stopped {
				continue // Revoked owners go through stop reconciliation, not F.
			}
			a, err := w.AgentForTask(j.ID)
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				return err
			}
			if a.ID != "" && (i.AgentID != "" && a.ID != i.AgentID || a.BotID != j.Bot || a.ProjectID != j.Project || a.DelegationID != j.Delegation) {
				return store.ErrBotConflict
			}
			err = checkInterruptionEvent(ctx, w, a.ID, a.RuntimeEpoch, i.Seq)
			if err == nil {
				// A dead runtime with an anchor may enter recovery, but must
				// never masquerade as an ordinary same-session continuation.
				if a.State != "interrupted" {
					a.State = "interrupted"
					if err := w.PutAgent(a, a.Version); err != nil {
						return err
					}
				}
				continue
			}
			if !errors.Is(err, store.ErrBotConflict) {
				return err
			}
			if a.ID != "" && a.State != "blocked" {
				a.State = "blocked"
				if err := w.PutAgent(a, a.Version); err != nil {
					return err
				}
			}
			reason := "recovery_evidence_incomplete"
			if i.Idle && i.Seq == 0 {
				reason = store.BlockedWorkSessionEndedIdle
			}
			if err := s.persistBlockedAgentWork(ctx, w, j, reason); err != nil {
				return err
			}
		}
		return nil
	})
	return err
}

func dispatchableAgentWork(j job) bool {
	if j.Protocol != store.BotAgentWorkProtocol {
		return false
	}
	switch j.State {
	case StateQueued, StateRunning, StateDone, StateInterrupted:
		return true
	default:
		return false
	}
}
