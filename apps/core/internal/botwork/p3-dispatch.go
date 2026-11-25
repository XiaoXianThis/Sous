package botwork

import (
	"context"
	"encoding/json"
	"slices"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/autowork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
	"github.com/XiaoXianThis/Sous/apps/core/internal/supervisor"
)

type P3DispatchPhase uint8

const (
	P3Check P3DispatchPhase = iota + 1
	P3Execute
	P3Replay
)

// P3Dispatcher runs in the supervisor's tool writer. Check only validates;
// Execute needs an intended step, and Replay only revalidates a committed step.
// The supervisor, not the dispatcher, returns the saved step result on replay.
type P3Dispatcher func(context.Context, *store.Writer, supervisor.BotTurnContext, supervisor.BotStepKey, provider.ToolCall, P3DispatchPhase) (supervisor.BotToolOutcome, error)

type P3DispatcherOptions struct {
	Router      *botchat.Router
	Enabled     func() bool
	Permissions func(context.Context, store.Bot) (botchat.BotPerms, error)
}

// NewP3Dispatcher is independent of the P2 tool registry. Its callbacks must
// not open another transaction or consult the model for permissions.
func NewP3Dispatcher(o P3DispatcherOptions) P3Dispatcher {
	order := OrderDeliveryHandler(func(ctx context.Context, w *store.Writer, t supervisor.BotTurnContext, taskID string) error {
		a, err := w.AgentForTask(taskID)
		if err != nil || a.BotID != t.Authorization.BotID || a.ProjectID != t.Authorization.ProjectID {
			return botchat.ErrDenied
		}
		return checkOrderControl(ctx, w, a, controlNow(o.Router))
	})
	return func(ctx context.Context, w *store.Writer, t supervisor.BotTurnContext, key supervisor.BotStepKey, call provider.ToolCall, phase P3DispatchPhase) (supervisor.BotToolOutcome, error) {
		var out supervisor.BotToolOutcome
		p := t.Authorization
		if w == nil || o.Router == nil || o.Router.Log == nil || o.Router.Log.Store == nil || !o.Router.Log.Store.BotAgentsEnabled() || o.Enabled == nil || !o.Enabled() ||
			o.Permissions == nil || p.Mode != botchat.ModeChat || !slices.Contains(botchat.P3ToolNames(), call.Name) {
			return out, botchat.ErrDenied
		}
		row, err := w.Bot(p.BotID)
		if err != nil || row.Kind != string(botchat.RoleLead) {
			return out, botchat.ErrDenied
		}
		var step store.BotTurnStep
		switch phase {
		case P3Check:
		case P3Execute, P3Replay:
			if key.ConversationID != t.Conversation.ID || key.TurnNo != t.TurnNo || key.Ordinal < 0 {
				return out, botchat.ErrDenied
			}
			step, err = w.BotTurnStep(key.ConversationID, key.TurnNo, key.Ordinal)
			if err != nil || step.Tool != call.Name || phase == P3Execute && step.State != "intended" || phase == P3Replay && step.State != "committed" {
				return out, botchat.ErrDenied
			}
		default:
			return out, botchat.ErrDenied
		}
		if call.Name == "order_delivery" {
			if !botchat.P3ToolAllowed(botchat.Role(row.Kind), p.Mode, call.Name, true, botchat.AgentToolProfile{}) {
				return out, botchat.ErrDenied
			}
			args, err := autowork.DecodeOrderDeliveryArgs(call.Args)
			if err != nil {
				return out, err
			}
			if err := o.checkControlTurn(ctx, w, t, row); err != nil {
				return out, err
			}
			switch phase {
			case P3Check:
				return out, order.Check(ctx, w, t, args)
			case P3Replay:
				return out, order.CheckReplay(ctx, w, t, key, args)
			default:
				return order.Execute(ctx, w, t, key, args)
			}
		}
		var stoppedByStep string
		if phase == P3Replay && call.Name == "stop" {
			stoppedByStep = step.EffectRef
			if stoppedByStep == "" {
				return out, botchat.ErrStaleVersion
			}
		}
		posted, err := o.Router.RouteAgentControlTool(ctx, w, p, t.Conversation, call.Name, call.Args, phase == P3Execute, stoppedByStep, func() error {
			return o.checkControlTurn(ctx, w, t, row)
		})
		if err != nil || phase != P3Execute {
			return out, err
		}
		raw, err := json.Marshal(posted)
		return supervisor.BotToolOutcome{Content: string(raw), EffectRef: posted.MessageID}, err
	}
}

// The control stage allows only this lead's current chat step on an active
// project with existing work authority. It does not grant merge authority.
func (o P3DispatcherOptions) checkControlTurn(ctx context.Context, w *store.Writer, t supervisor.BotTurnContext, row store.Bot) error {
	p := t.Authorization
	if row.ArchivedAt != 0 || row.ID != p.BotID || row.ProjectID != p.ProjectID || p.ProjectID == "" || p.ProjectID == "misc" {
		return botchat.ErrDenied
	}
	perms, err := o.Permissions(ctx, row)
	if err != nil || !perms.Active || perms.BotID != row.ID || perms.ProjectID != row.ProjectID ||
		!slices.Contains(perms.Projects, p.ProjectID) || !slices.Contains(perms.Operations, botchat.OpExecute) {
		return botchat.ErrDenied
	}
	active, err := w.ActiveBotTurn(row.ID)
	if err != nil || active.ConversationID != t.Conversation.ID || active.TurnNo != t.TurnNo || active.Mode != string(p.Mode) ||
		active.InputSeq != p.Generation || t.InputSeq != p.Generation || active.PermVersion != p.PermVersion || perms.Version != p.PermVersion || row.PermVersion != p.PermVersion {
		return botchat.ErrStaleVersion
	}
	c, err := w.Conversation(t.Conversation.ID)
	if err != nil || c.BotID != row.ID || c.ArchivedAt != 0 {
		return botchat.ErrDenied
	}
	var epoch string
	if err := w.Tx().QueryRowContext(ctx, `SELECT g.epoch FROM auto_work_grants g JOIN projects p ON p.id=g.project_id AND p.archived_at=0 WHERE g.project_id=?`, p.ProjectID).Scan(&epoch); err != nil {
		return botchat.ErrDenied
	}
	if p.DirectoryEpoch <= 0 || p.DirectoryEpoch != autowork.BotDirectoryEpoch(epoch) {
		return botchat.ErrStaleVersion
	}
	return nil
}

func controlNow(r *botchat.Router) time.Time {
	if r != nil && r.Now != nil {
		return r.Now().UTC()
	}
	return time.Now().UTC()
}

// Queue ordering needs a live existing delegation, but neither a running ACP
// session nor auto-merge authority. Recheck the directory generation and the
// parent/root while leaving queue membership and dependencies to B's planner.
func checkOrderControl(ctx context.Context, w *store.Writer, a store.AgentRef, now time.Time) error {
	var since int64
	err := w.Tx().QueryRowContext(ctx, `SELECT g.since_seq FROM auto_work aw JOIN auto_work_grants g ON g.project_id=aw.project_id AND g.epoch=aw.epoch
	 JOIN projects p ON p.id=aw.project_id AND p.archived_at=0 WHERE aw.id=? AND aw.project_id=? AND aw.bot_id=? AND aw.delegation_id=? AND aw.execution_protocol=?`,
		a.TaskID, a.ProjectID, a.BotID, a.DelegationID, store.BotAgentWorkProtocol).Scan(&since)
	if err != nil {
		return botchat.ErrDenied
	}
	d, err := w.BotDelegation(a.DelegationID)
	if err != nil || d.BotID != a.BotID || d.ProjectID != a.ProjectID || d.Issuer != "bot:"+a.BotID ||
		d.Assignee != "agent:"+a.ID && d.Assignee != "helper:"+a.HelperID {
		return botchat.ErrDenied
	}
	valid := func(d store.BotDelegation) bool {
		var scope botchat.Scope
		return d.SourceSeq > since && d.ExpiresAt > now.UnixMilli() && d.State == string(botchat.DelegationActive) &&
			json.Unmarshal(d.Scope, &scope) == nil && slices.Contains(scope.Operations, botchat.OpExecute)
	}
	if !valid(d) {
		return botchat.ErrDenied
	}
	if d.ParentID != "" {
		parent, err := w.BotDelegation(d.ParentID)
		if err != nil || d.SourceKind != "delegate" || parent.ParentID != "" || parent.BotID != a.BotID || parent.ProjectID != a.ProjectID ||
			parent.Assignee != d.Issuer || parent.Issuer != "bot:"+botchat.SupervisorID || d.SourceSeq != parent.SourceSeq || !valid(parent) {
			return botchat.ErrDenied
		}
		d = parent
	}
	switch botchat.GrantKind(d.SourceKind) {
	case botchat.GrantUserMessage:
		// The immutable root delivery was authenticated by the delegation projection.
		return nil
	case botchat.GrantPlanApproved:
		var live bool
		if err := w.Tx().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM plans WHERE approved_seq=? AND project_id=? AND status IN ('approved','executing','done'))`, d.SourceSeq, a.ProjectID).Scan(&live); err == nil && live {
			return nil
		}
	}
	return botchat.ErrDenied
}
