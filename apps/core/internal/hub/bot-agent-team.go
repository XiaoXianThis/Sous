package hub

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"

	"github.com/XiaoXianThis/Sous/apps/core/internal/autowork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/httpapi"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

type agentTeamViews struct {
	runtime *desktopAgentRuntime
}

func (v agentTeamViews) QuotaPools(ctx context.Context, tx *sql.Tx) ([]httpapi.QuotaPoolView, error) {
	q := v.runtime.queue
	q.mu.RLock()
	available := slices.Clone(v.runtime.poolPins)
	q.mu.RUnlock()
	pools, err := autowork.ReadQuotaPoolViews(ctx, tx, func(_ context.Context, _ *sql.Tx, pin store.PoolBinding) (bool, bool, error) {
		if pin.Source != store.PoolProvider {
			return false, false, nil
		}
		return true, slices.Contains(available, pin), nil
	}, nil)
	if err != nil {
		return nil, err
	}
	out := make([]httpapi.QuotaPoolView, 0, len(pools))
	for _, p := range pools {
		out = append(out, httpapi.QuotaPoolView{ID: p.ID, Label: p.Label, Source: string(p.Source), ConfiguredLimit: p.ConfiguredLimit,
			EffectiveLimit: p.EffectiveLimit, ActiveLeases: p.ActiveLeases, WaitingCount: p.WaitingCount,
			State: p.State, RetryAt: p.RetryAt, ConfigVersion: p.ConfigVersion})
	}
	return out, nil
}

func (agentTeamViews) SetQuotaLimit(_ context.Context, w *store.Writer, poolID string, version int64, limit int) error {
	p, err := w.QuotaPool(poolID)
	if err != nil {
		return err
	}
	if p.Binding.Source != store.PoolProvider {
		return store.ErrNotFound
	}
	return autowork.WriteQuotaPoolLimit(w, poolID, version, limit)
}

func (v agentTeamViews) Team(ctx context.Context, tx *sql.Tx, botID string, includeFinished bool) (out httpapi.AgentTeamView, err error) {
	out.MaxParallel = desktopAgentBotLimit
	out.Pools, err = v.QuotaPools(ctx, tx)
	if err != nil {
		return out, err
	}
	pools := make(map[string]httpapi.QuotaPoolView, len(out.Pools))
	for _, p := range out.Pools {
		pools[p.ID] = p
	}
	slots := v.runtime.queue.service.Slots
	if slots <= 0 {
		slots = autowork.DefaultSlots()
	}
	out.Machine = &httpapi.MachineView{ConfiguredSlots: slots}
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM bot_work_leases WHERE kind='execution' AND state IN ('active','draining')`).Scan(&out.Machine.ActiveLeases); err != nil {
		return out, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT a.id,a.helper,a.title,a.state,a.reason,a.updated_at,a.result,s.record,COALESCE(e.ts,0),
	 COALESCE((SELECT l.state FROM bot_work_leases l WHERE l.task_id=a.id AND l.kind='execution' AND l.state IN ('active','draining')),''),
	 EXISTS(SELECT 1 FROM bot_agent_turns turn WHERE turn.agent_id=s.id AND turn.state IN ('intended','accepted','running','cancelling')),
	 EXISTS(SELECT 1 FROM bot_agent_asks q WHERE q.agent_id=s.id AND q.state='open' AND q.wait=1)
	 FROM auto_work a JOIN bots b ON b.id=a.bot_id AND b.project_id=a.project_id
	 LEFT JOIN bot_agent_sessions s ON s.task_id=a.id AND s.bot_id=a.bot_id
	 LEFT JOIN events e ON e.seq=json_extract(s.record,'$.Version')
	 WHERE a.bot_id=? ORDER BY a.created_at,a.id`, botID)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var x httpapi.AgentTeamItem
		var a store.AgentRef
		var reason, lease string
		var prompt, ask bool
		var result, session []byte
		var changedAt int64
		if err := rows.Scan(&x.TaskID, &x.HelperID, &x.Title, &x.State, &reason, &x.UpdatedAt, &result, &session, &changedAt, &lease, &prompt, &ask); err != nil {
			return out, err
		}
		if len(session) > 0 {
			if err := json.Unmarshal(session, &a); err != nil {
				return out, err
			}
			x.AgentID, x.ConversationID, x.DelegationID, x.PoolID = a.ID, a.ConversationID, a.DelegationID, a.Pool.PoolID
			x.RetryAt = pools[x.PoolID].RetryAt
		}
		x.Phase = agentPublicPhase(x.State, a.State, lease, prompt, ask)
		if x.Phase == "idle" {
			x.IdleSince = changedAt
		}
		if x.State == autowork.StateQueued || x.State == autowork.StateWaitingDeps {
			out.QueuedCount++
		}
		if lease != "" || a.ID == "" && x.State == autowork.StateRunning {
			out.RunningCount++
		}
		if !includeFinished && slices.Contains([]string{autowork.StateDone, autowork.StateCancelled, autowork.StateMerged, autowork.StateDiscarded, autowork.StateFailed}, x.State) {
			continue
		}
		if len(result) > 0 {
			var r guestwork.Result
			if json.Unmarshal(result, &r) == nil && r.Changes >= 0 {
				x.FileCount = &r.Changes
			}
		}
		switch reason {
		case "detached_head", "binding_changed", "recovery_uncertain", "recovery_evidence_incomplete", "evidence_incomplete", "unreported_changes":
			x.ReasonCode = reason
		}
		x.DeliveryModes = []string{}
		if a.SessionIncarnation > 0 && !slices.Contains([]string{"ended", "closed", "stopped", "blocked"}, a.State) {
			x.DeliveryModes = v.runtime.router.Agents.DeliveryModes(a)
		}
		x.ID = x.TaskID
		out.Items = append(out.Items, x)
	}
	return out, rows.Err()
}

func agentPublicPhase(work, session, lease string, prompt, ask bool) string {
	if work != autowork.StateRunning || session == "interrupted" || session == "blocked" {
		return ""
	}
	switch {
	case lease == "draining" || session == "draining":
		return "draining"
	case session == "starting":
		return "preparing"
	case session == "waiting_quota", session == "idle":
		return session
	case ask || session == "waiting_answer":
		return "waiting_answer"
	case session == "recovering":
		return session
	case prompt:
		return "prompting"
	default:
		return ""
	}
}

func (v agentTeamViews) AgentConversation(ctx context.Context, tx *sql.Tx, c store.Conversation) (*httpapi.AgentConversationView, error) {
	var (
		raw                                     []byte
		work, lease                             string
		prompt, ask, activeDirectory, activeBot bool
		at                                      int64
	)
	err := tx.QueryRowContext(ctx, `SELECT s.record,a.state,COALESCE(e.ts,0),g.project_id IS NOT NULL,b.archived_at=0 AND p.archived_at=0,
	 COALESCE((SELECT l.state FROM bot_work_leases l WHERE l.task_id=a.id AND l.kind='execution' AND l.state IN ('active','draining')),''),
	 EXISTS(SELECT 1 FROM bot_agent_turns turn WHERE turn.agent_id=s.id AND turn.state IN ('intended','accepted','running','cancelling')),
	 EXISTS(SELECT 1 FROM bot_agent_asks q WHERE q.agent_id=s.id AND q.state='open' AND q.wait=1)
	 FROM bot_agent_sessions s JOIN auto_work a ON a.id=s.task_id AND a.bot_id=s.bot_id
	 JOIN bots b ON b.id=a.bot_id AND b.project_id=a.project_id JOIN projects p ON p.id=a.project_id
	 LEFT JOIN auto_work_grants g ON g.project_id=a.project_id AND g.epoch=a.epoch
	 LEFT JOIN events e ON e.seq=json_extract(s.record,'$.Version')
	 WHERE s.conversation_id=? AND s.bot_id=? AND s.task_id=? AND a.execution_protocol=?`, c.ID, c.BotID, c.SubjectID,
		store.BotAgentWorkProtocol).Scan(&raw, &work, &at, &activeDirectory, &activeBot, &lease, &prompt, &ask)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var a store.AgentRef
	if err := json.Unmarshal(raw, &a); err != nil {
		return nil, err
	}
	out := &httpapi.AgentConversationView{ID: a.ID, TaskID: a.TaskID, State: work,
		Phase: agentPublicPhase(work, a.State, lease, prompt, ask), DeliveryModes: []string{}}
	if out.Phase == "idle" {
		out.IdleSince = at
	}
	if work == autowork.StateDone || work == autowork.StateMerged {
		out.ResultTaskID = a.TaskID
	}
	if activeBot && activeDirectory && c.ArchivedAt == 0 && a.SessionIncarnation > 0 &&
		slices.Contains([]string{"ready", "running", "idle", "waiting_quota", "waiting_answer", "recovering", "interrupted"}, a.State) {
		out.DeliveryModes = v.runtime.router.Agents.DeliveryModes(a)
		out.DefaultDelivery = botchat.DefaultAgentDelivery(out.DeliveryModes)
		out.DelegationID = a.DelegationID
		out.CanStop = len(out.DeliveryModes) > 0 && lease != "draining"
	} else if activeBot && c.ArchivedAt == 0 && work == autowork.StateBlocked && a.RuntimeEpoch > 0 && a.CopyID != "" &&
		!slices.Contains([]string{"stopped", "ended", "closed"}, a.State) {
		// Mirrors AuthorizeBlockedAgentStop so the owner can close blocked work;
		// the stop itself rechecks that gate. No delivery modes are published.
		var live bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM bot_work_leases WHERE task_id=? AND state<>'released')`, a.TaskID).Scan(&live); err != nil {
			return nil, err
		}
		if !live {
			out.DelegationID, out.CanStop = a.DelegationID, true
		}
	}
	return out, nil
}
