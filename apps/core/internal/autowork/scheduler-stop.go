package autowork

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/eventlog"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

// AgentStopTarget identifies a specific host runtime. A parked session may
// have no execution lease; a worker that has not completed its handshake may
// instead have a lease but no agent ref yet. Neither case proves it is dead.
type AgentStopTarget struct {
	Agent store.AgentRef
	Lease store.ResourceLease
}

func (t AgentStopTarget) taskID() string {
	if t.Lease.ID != "" {
		return t.Lease.TaskID
	}
	return t.Agent.TaskID
}

func (t AgentStopTarget) epoch() int64 {
	if t.Lease.ID != "" {
		return t.Lease.RuntimeEpoch
	}
	return t.Agent.RuntimeEpoch
}

// AgentDrainEvidence comes from the trusted host runtime. An ACP ACK, Guest
// process-exit frame, closed pipe, or cancelled context is not this evidence.
// SessionIncarnation is zero only for a target without an established session.
type AgentDrainEvidence struct {
	ID, TaskID, AgentID, LeaseID     string
	RuntimeEpoch, SessionIncarnation int64
	Source                           string // os or vm
}

func (e AgentDrainEvidence) matches(t AgentStopTarget) bool {
	return e.ID != "" && (e.Source == "os" || e.Source == "vm") && e.TaskID == t.taskID() && e.AgentID == t.Agent.ID &&
		e.LeaseID == t.Lease.ID && e.RuntimeEpoch == t.epoch() && e.SessionIncarnation == t.Agent.SessionIncarnation
}

// AgentStopRuntime sends private host controls, not inbox deliveries. Cancel
// requests the current prompt to stop (no-op when idle). Drain proves that
// the exact runtime can no longer write; Stop only escalates that runtime.
// Drain must also fence late launch/rebind for this owner before reporting
// evidence, even if there is no ACP session yet or no child currently found.
// Never stop a different owner or a whole shared VM blindly. Methods must
// respect their deadlines and be safe to retry for the same fenced owner.
type AgentStopRuntime interface {
	CancelPrompt(context.Context, AgentStopTarget) error
	DrainAgent(context.Context, AgentStopTarget) (AgentDrainEvidence, error)
	StopAgent(context.Context, AgentStopTarget) error
}

type agentStopHooks struct {
	// sessions reads potentially live owners, including parked sessions, in
	// the same writer as activeLeases. No process I/O in either read.
	sessions func(context.Context, *store.Writer) ([]store.AgentRef, error)
	runtime  AgentStopRuntime
	// settle closes pending turns and F intents. CancelAgentWork then
	// publishes the terminal status and releases the proven lease in the
	// same writer. No new recovery intent, prompt or copy deletion.
	settle func(context.Context, *store.Writer, AgentStopTarget, AgentDrainEvidence) error
}

type agentStopAttempt struct {
	target  AgentStopTarget
	retryAt time.Time // zero while in flight
}

func (h agentStopHooks) complete() bool {
	return h.sessions != nil && h.runtime != nil && h.settle != nil
}

// A parked session can survive without an active lease, independent of
// auto_work.state. Do not call legacy VM recovery in that case. Only consult
// this after checking for outstanding leases, before either runner starts.
func (s *Service) hasUnsettledAgentSession(ctx context.Context) (bool, error) {
	st := s.log.Store
	bots, err := st.Bots(ctx, true)
	if err != nil {
		return false, err
	}
	for _, bot := range bots {
		refs, err := st.BotAgents(ctx, bot.ID)
		if err != nil {
			return false, err
		}
		for _, a := range refs {
			switch a.State {
			case "stopped", "ended", "closed":
			default:
				return true, nil
			}
		}
	}
	return false, nil
}

// agentDelegation is also the final-send gate's durable check. Only an
// explicit stopped delegation (including an ancestor) is a stop request.
// Expiry, an unknown state or a missing row all deny effects but do not
// manufacture a stop event or substitute for an OS/VM observation.
func agentDelegation(w *store.Writer, j job, now time.Time) (allowed, stopped bool, err error) {
	if j.Protocol != store.BotAgentWorkProtocol || j.Bot == "" || j.Project == "" || j.Delegation == "" {
		return false, false, store.ErrBotConflict
	}
	allowed, stopped, err = conflictDelegation(w, j, now)
	if err != nil || !allowed {
		return allowed, stopped, err
	}
	id := j.Delegation
	for depth := 0; depth < 64 && id != ""; depth++ {
		d, err := w.BotDelegation(id)
		if err != nil {
			return false, false, err
		}
		if d.BotID != j.Bot || d.ProjectID != j.Project {
			return false, false, store.ErrBotConflict
		}
		if d.State == string(botchat.DelegationStopped) {
			return false, true, nil
		}
		allowed = allowed && d.State == string(botchat.DelegationActive) && d.ExpiresAt > now.UnixMilli()
		id = d.ParentID
	}
	if id != "" {
		return false, false, store.ErrBotConflict
	}
	return allowed, false, nil
}

func p3WorkInWriter(ctx context.Context, w *store.Writer, taskID string) (job, error) {
	return readJob(w.Tx().QueryRowContext(ctx, `SELECT `+jobCols+` FROM auto_work WHERE id=?`, taskID))
}

// collectAgentStops runs in the shared scheduler before claims. Durable
// delegation state, not a transient message/WS frame, drives the scan at
// startup and after wakeups. The only new durable fact here is draining an
// existing lease. No independent stop intent is created.
func (s *Service) collectAgentStops(ctx context.Context) ([]AgentStopTarget, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []AgentStopTarget
	observed := map[string]bool{}
	_, err := s.log.Write(ctx, func(w *store.Writer) error {
		now := time.Now()
		live, err := s.agents.activeLeases(w)
		if err != nil {
			return err
		}
		refs, err := s.agents.stop.sessions(ctx, w)
		if err != nil {
			return err
		}
		byTask := make(map[string]AgentStopTarget, len(refs)+len(live))
		for _, ref := range refs {
			if ref.State != "stopped" {
				byTask[ref.TaskID] = AgentStopTarget{Agent: ref}
			}
		}
		for _, l := range live {
			if l.Kind != store.WorkExecution || l.State == "released" {
				continue
			}
			target := byTask[l.TaskID]
			if l.AgentID != "" && target.Agent.ID == "" {
				ref, err := w.Agent(l.AgentID)
				if err != nil {
					return err
				}
				target.Agent = ref
			}
			target.Lease = l
			byTask[l.TaskID] = target
		}
		for task, target := range byTask {
			observed[task] = true
			if a, ok := s.agentStopping[task]; ok && (a.retryAt.IsZero() || a.target.epoch() == target.epoch() && now.Before(a.retryAt)) {
				continue
			}
			j, err := p3WorkInWriter(ctx, w, task)
			if err != nil {
				return err
			}
			_, stopped, err := agentDelegation(w, j, now)
			if err != nil {
				return err
			}
			if !stopped {
				continue
			}
			if err := checkStopTarget(w, j, target, false); err != nil {
				return err
			}
			if target.Lease.ID != "" {
				if err := w.DrainResourceLease(target.Lease.ID, target.epoch()); err != nil {
					return err
				}
				target.Lease.State = "draining"
			}
			out = append(out, target)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for task, a := range s.agentStopping {
		if !observed[task] && !a.retryAt.IsZero() {
			delete(s.agentStopping, task)
		}
	}
	for _, t := range out {
		s.agentStopping[t.taskID()] = agentStopAttempt{target: t}
	}
	return out, nil
}

func (s *Service) finishAgentStop(target AgentStopTarget, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		// Keep resources pinned, retry on a later scheduler scan without
		// spinning on draining events. Restart scans without this backoff.
		s.agentStopping[target.taskID()] = agentStopAttempt{target: target, retryAt: time.Now().Add(30 * time.Second)}
		return
	}
	delete(s.agentStopping, target.taskID())
	s.poke()
}

func checkStopTarget(w *store.Writer, j job, t AgentStopTarget, allowReleased bool) error {
	if t.epoch() <= 0 || j.ID != t.taskID() || j.Protocol != store.BotAgentWorkProtocol {
		return store.ErrBotConflict
	}
	if t.Agent.ID != "" {
		a, err := w.Agent(t.Agent.ID)
		if err != nil {
			return err
		}
		if a.TaskID != j.ID || a.BotID != j.Bot || a.ProjectID != j.Project || a.DelegationID != j.Delegation || a.RuntimeEpoch != t.epoch() ||
			a.SessionIncarnation != t.Agent.SessionIncarnation || a.CopyID != t.Agent.CopyID || a.ACPSessionID != t.Agent.ACPSessionID {
			return store.ErrBotConflict
		}
	}
	if t.Lease.ID != "" {
		l, err := w.ResourceLease(t.Lease.ID)
		if err != nil {
			return err
		}
		if l.Kind != store.WorkExecution || l.TaskID != j.ID || l.BotID != j.Bot || l.ProjectID != j.Project || l.RuntimeEpoch != t.epoch() ||
			(l.AgentID != "" && l.AgentID != t.Agent.ID) || !quotaBindingMatches(l.Pool, t.Lease.Pool) ||
			(l.State != "active" && l.State != "draining" && !(allowReleased && l.State == "released")) {
			return store.ErrBotConflict
		}
	}
	return nil
}

func drainStoppedAgent(ctx context.Context, r AgentStopRuntime, target AgentStopTarget) (AgentDrainEvidence, error) {
	cancelCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	_ = r.CancelPrompt(cancelCtx, target) // advisory, including a lost ACK
	cancel()
	drain := func() (AgentDrainEvidence, error) {
		check, end := context.WithTimeout(ctx, 30*time.Second)
		defer end()
		evidence, err := r.DrainAgent(check, target)
		if err == nil && !evidence.matches(target) {
			err = errors.New("agent stop has no matching host drain evidence")
		}
		return evidence, err
	}
	if proof, err := drain(); err == nil {
		return proof, nil
	}
	stopCtx, end := context.WithTimeout(ctx, 10*time.Second)
	_ = r.StopAgent(stopCtx, target) // Even a successful stop ACK proves nothing.
	end()
	return drain()
}

func (s *Service) stopAgentRuntime(ctx context.Context, target AgentStopTarget) error {
	ctx = context.WithoutCancel(ctx) // bounded proof collection survives app shutdown
	proof, err := drainStoppedAgent(ctx, s.agents.stop.runtime, target)
	if err != nil {
		return err
	}
	settle, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	_, err = s.log.Write(settle, func(w *store.Writer) error {
		j, err := p3WorkInWriter(settle, w, target.taskID())
		if err != nil {
			return err
		}
		if err := checkStopTarget(w, j, target, true); err != nil {
			return err
		}
		_, stopped, err := agentDelegation(w, j, time.Now())
		if err != nil {
			return err
		}
		if !stopped {
			return store.ErrBotConflict
		}
		if err := s.agents.stop.settle(settle, w, target, proof); err != nil {
			return err
		}
		return s.CancelAgentWork(settle, w, target, proof)
	})
	return err
}

// AgentEffect identifies the final side effect, not a delivery mode or a
// general permission to run. Writeback has its own project/candidate gate
// and may happen after execution slots have been released.
type AgentEffect string

const (
	AgentPromptSend AgentEffect = "prompt"
	AgentMCPReturn  AgentEffect = "mcp_return"
	AgentWriteback  AgentEffect = "writeback"
)

// CheckAgentEffect is the mandatory live stop/ownership check for a final
// prompt, MCP return, or writeback. Call it inside the writer at that action's
// existing final gate, alongside the operation-specific authority checks.
// Do not cache it or use a prior admission as a standing capability. No ACP
// round, verification, or other long I/O may run within the writer.
func CheckAgentEffect(ctx context.Context, w *store.Writer, effect AgentEffect, ref store.AgentRef, leaseID string) error {
	if ref.ID == "" || ref.RuntimeEpoch <= 0 || ref.SessionIncarnation <= 0 {
		return botchat.ErrDenied
	}
	a, err := w.Agent(ref.ID)
	if err != nil {
		return err
	}
	j, err := p3WorkInWriter(ctx, w, a.TaskID)
	if err != nil {
		return err
	}
	if a.RuntimeEpoch != ref.RuntimeEpoch || a.SessionIncarnation != ref.SessionIncarnation || a.ACPSessionID != ref.ACPSessionID ||
		a.TaskID != ref.TaskID || a.CopyID != ref.CopyID || a.DelegationID != j.Delegation || a.BotID != j.Bot || a.ProjectID != j.Project ||
		a.State == "stopped" || a.State == "blocked" || a.State == "closed" || a.State == "draining" || a.State == "waiting_quota" ||
		j.State == StateCancelled || j.State == StateBlocked {
		return botchat.ErrDenied
	}
	allowed, _, err := agentDelegation(w, j, time.Now())
	if err != nil {
		return err
	}
	if !allowed {
		return botchat.ErrDenied
	}
	switch effect {
	case AgentPromptSend, AgentMCPReturn:
		if leaseID == "" || a.State == "ended" || a.State == "interrupted" {
			return botchat.ErrDenied
		}
		l, err := w.ResourceLease(leaseID)
		if err != nil {
			return err
		}
		if l.State != "active" || l.Kind != store.WorkExecution || l.RuntimeEpoch != a.RuntimeEpoch || l.TaskID != a.TaskID ||
			l.BotID != a.BotID || l.ProjectID != a.ProjectID || l.AgentID != "" && l.AgentID != a.ID || !quotaBindingMatches(a.Pool, l.Pool) {
			return botchat.ErrDenied
		}
		p, err := w.QuotaPool(l.Pool.PoolID)
		if err != nil {
			return err
		}
		if !quotaBindingMatches(l.Pool, p.Binding) {
			return botchat.ErrDenied
		}
	case AgentWriteback:
		if j.State == StateInterrupted || a.State == "interrupted" || a.State == "recovering" {
			return botchat.ErrDenied
		}
		// B rechecks exact candidate, project and authorization under its
		// final apply lock, without requiring a machine execution lease.
	default:
		return botchat.ErrDenied
	}
	return nil
}

// WithAgentEffect serializes the short final action with delegation writes.
// authorize checks the remaining operation-specific authority (root, scope,
// directory, exact turn or candidate) in the same writer. apply is the actual
// final send or compare-and-swap, not an admission to send later from an
// unchecked queue. It must be bounded and must not enter another writer.
// Prepare/journal intents first; a transport or commit error after apply is
// uncertain and must not cause the caller to blindly send again.
func WithAgentEffect(ctx context.Context, log *eventlog.Log, effect AgentEffect, ref store.AgentRef, leaseID string,
	authorize func(*store.Writer) error, apply func() error) error {
	if authorize == nil || apply == nil || !log.Store.BotAgentsEnabled() {
		return botchat.ErrDenied
	}
	_, err := log.Write(ctx, func(w *store.Writer) error {
		if !log.Store.BotAgentsEnabled() {
			return botchat.ErrDenied
		}
		if err := authorize(w); err != nil {
			return err
		}
		if err := CheckAgentEffect(ctx, w, effect, ref, leaseID); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		return apply()
	})
	return err
}

func liveAgentCandidate(ctx context.Context, w *store.Writer, lease store.ResourceLease, now time.Time) (bool, error) {
	j, err := p3WorkInWriter(ctx, w, lease.TaskID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if j.Bot != lease.BotID || j.Project != lease.ProjectID || !dispatchableAgentWork(j) {
		return false, nil
	}
	allowed, _, err := agentDelegation(w, j, now)
	return allowed, err
}
