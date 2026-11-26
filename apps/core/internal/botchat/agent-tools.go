package botchat

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

const orderDeliveryTool = "order_delivery"

var p3ToolNames = [...]string{"steer", "stop", orderDeliveryTool}

// AgentToolProfile comes from the trusted runtime configuration. For a
// concrete call, use the target agent's bound adapter, not the model's input.
type AgentToolProfile struct {
	HelperID, Version, Source string
}

// P3ToolNames lists candidate tool names, not a permission to publish or call
// them. P2 tools and their allowlist are independent of this list.
func P3ToolNames() []string { return slices.Clone(p3ToolNames[:]) }

// P3ToolAllowed gates the lead's P3 tools in a chat turn. enabled is the host's
// effective SOUS_BOT_AGENTS gate. Agent controls also require a verified profile;
// ordering the merge queue is independent of the runtime adapter.
func P3ToolAllowed(role Role, mode TurnMode, name string, enabled bool, profile AgentToolProfile) bool {
	return p3ToolAllowed(role, mode, name, enabled, profile, verifiedAgentToolProfile)
}

func verifiedAgentToolProfile(p AgentToolProfile) bool {
	_, ok := guestwork.SessionProfile(p.HelperID, p.Version, p.Source)
	return ok
}

func (r *Router) verifiedAgentToolProfile(p AgentToolProfile) bool {
	if r == nil || r.Agents == nil || r.Agents.ToolProfiles == nil {
		return verifiedAgentToolProfile(p)
	}
	caps, ok := r.Agents.ToolProfiles(p.HelperID, p.Version, p.Source)
	return ok && caps.Enabled()
}

func p3ToolAllowed(role Role, mode TurnMode, name string, enabled bool, profile AgentToolProfile, verified func(AgentToolProfile) bool) bool {
	if !enabled || role != RoleLead || mode != ModeChat || !slices.Contains(p3ToolNames[:], name) {
		return false
	}
	return name == orderDeliveryTool || verified(profile)
}

// P3ToolSpecs publishes only the gated additions; callers still intersect
// them with installed handlers and effective permissions. Supply autowork's
// canonical order_delivery spec when its handler is installed. An absent spec
// never publishes a schema-less tool.
func P3ToolSpecs(role Role, mode TurnMode, enabled bool, profile AgentToolProfile, queueSpecs ...ToolSpec) []ToolSpec {
	return p3ToolSpecs(role, mode, enabled, profile, verifiedAgentToolProfile, queueSpecs)
}

// P3ToolSpecs uses the same profile lookup as the Router's control dispatch.
func (r *Router) P3ToolSpecs(role Role, mode TurnMode, enabled bool, profile AgentToolProfile, queueSpecs ...ToolSpec) []ToolSpec {
	return p3ToolSpecs(role, mode, enabled, profile, r.verifiedAgentToolProfile, queueSpecs)
}

func p3ToolSpecs(role Role, mode TurnMode, enabled bool, profile AgentToolProfile, verified func(AgentToolProfile) bool, queueSpecs []ToolSpec) []ToolSpec {
	var specs []ToolSpec
	for _, name := range p3ToolNames {
		if !p3ToolAllowed(role, mode, name, enabled, profile, verified) {
			continue
		}
		if name == orderDeliveryTool {
			for _, spec := range queueSpecs {
				if spec.Name == name && json.Valid(spec.Schema) {
					specs = append(specs, spec)
					break
				}
			}
			continue
		}
		spec := toolDefinitions[name].spec(role, name)
		switch name {
		case "steer":
			spec.Description = "向自己委派的子 agent 插话；仅能缩小范围或提前期限。"
		case "stop":
			spec.Description = "叫停自己委派的子 agent，不撤回已产生的成果。"
		}
		spec.Description += " task_id（团队摘要中的任务 ID）或 delegation_id 二选一。"
		specs = append(specs, spec)
	}
	return specs
}

// ParseP3Tool parses the P3 controls without granting authority to change a
// delegation. For order_delivery use P3ToolAllowed and autowork's decoder.
func ParseP3Tool(role Role, mode TurnMode, name string, raw json.RawMessage, now time.Time, enabled bool, profile AgentToolProfile) (any, error) {
	if !P3ToolAllowed(role, mode, name, enabled, profile) {
		return nil, ErrDenied
	}
	if name == orderDeliveryTool {
		return nil, ErrUnsupportedPhase
	}
	return parseToolArgs(role, name, raw, now)
}

// RouteAgentControlTool resolves only an owned P3 agent. execute=false runs
// the same validation without writing. stoppedByStep is only the effect ref
// from the caller's committed stop step; it never confers write authority.
// authorizeTurn checks the live lead turn before any control is applied.
func (r *Router) RouteAgentControlTool(ctx context.Context, w *store.Writer, turn Turn, from store.Conversation, name string, raw json.RawMessage, execute bool, stoppedByStep string, authorizeTurn func() error) (PostedMessage, error) {
	var out PostedMessage
	if r == nil || r.Log == nil || r.Log.Store == nil || !r.Log.Store.BotAgentsEnabled() || w == nil || turn.Mode != ModeChat || roleOf(turn.BotID) != RoleLead || from.BotID != turn.BotID ||
		name != "steer" && name != "stop" {
		return out, ErrDenied
	}
	// Read only the routing key to select the bound capability profile, then
	// gate before parsing the full tool schema. No argument supplies a profile.
	var target struct {
		DelegationID string `json:"delegation_id"`
		TaskID       string `json:"task_id"`
	}
	if len(raw) > maxToolBytes || json.Unmarshal(raw, &target) != nil ||
		(target.DelegationID == "" && target.TaskID == "") || target.DelegationID != "" && target.TaskID != "" ||
		target.DelegationID != "" && !validID(target.DelegationID) || target.TaskID != "" && !validID(target.TaskID) {
		return out, ErrInvalid
	}
	db, err := r.agentLedger(w)
	if err != nil {
		return out, err
	}
	if target.TaskID != "" {
		a, err := db.AgentForTask(target.TaskID)
		if errors.Is(err, store.ErrNotFound) {
			return out, RefuseTool(RefusalControlTargetNotFound, ErrDenied)
		}
		if err != nil {
			return out, err
		}
		target.DelegationID = a.DelegationID
	}
	a, err := db.AgentForDelegation(target.DelegationID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return out, err
	}
	if err != nil || a.BotID != turn.BotID || a.ProjectID != turn.ProjectID || a.DelegationID != target.DelegationID ||
		target.TaskID != "" && a.TaskID != target.TaskID {
		return out, RefuseTool(RefusalControlTargetNotFound, ErrDenied)
	}
	profile := AgentToolProfile{HelperID: a.HelperID, Version: a.AdapterVersion}
	switch a.Pool.Source {
	case store.PoolProvider:
		profile.Source = guestwork.SourceSous
	case store.PoolAccount:
		profile.Source = guestwork.SourceAccount
	default:
		return out, ErrDenied
	}
	if !p3ToolAllowed(RoleLead, turn.Mode, name, true, profile, r.verifiedAgentToolProfile) {
		return out, ErrDenied
	}
	args, err := parseToolArgs(RoleLead, name, raw, r.now())
	if err != nil {
		return out, err
	}
	req := agentControl{Actor: Actor{Kind: ActorBot, ID: turn.BotID}, DelegationID: target.DelegationID, ExpectedGeneration: a.RuntimeEpoch}
	switch v := args.(type) {
	case *SteerArgs:
		req.Kind, req.Body, req.Scope, req.Refs = KindSteer, v.Body, v.Scope, v.Refs
		if v.Deadline != nil {
			req.Deadline = time.UnixMilli(*v.Deadline)
		}
	case *StopArgs:
		req.Kind, req.Body = KindStop, v.Reason
	default:
		return out, ErrDenied
	}
	if authorizeTurn == nil {
		return out, ErrDenied
	}
	if err := authorizeTurn(); err != nil {
		return out, err
	}
	for _, id := range req.Refs {
		if _, err := w.ResolveMessage(from.ID, id); err != nil {
			return out, ErrScopeConflict
		}
	}
	c, err := r.agentConversation(w, a)
	if err != nil {
		return out, err
	}
	if stoppedByStep != "" {
		if execute || req.Kind != KindStop {
			return out, ErrDenied
		}
		// Stop necessarily revoked its own leaf. Verify the exact effect
		// instead of requiring the delegation to still authorize a new send.
		d, err := w.BotDelegation(req.DelegationID)
		if err != nil || d.State != string(DelegationStopped) || d.ExpiresAt <= r.now().UnixMilli() || d.Issuer != participant(req.Actor) {
			return out, ErrStaleVersion
		}
		m, err := w.ResolveMessage(c.ID, stoppedByStep)
		var flags MessageFlags
		if err != nil || m.Legacy || m.From != d.Issuer || m.BotKind != string(KindStop) || m.Content != req.Body || json.Unmarshal(m.Flags, &flags) != nil ||
			flags.Control == nil || *flags.Control != (ControlLink{DelegationID: d.DelegationID, Revision: d.Revision}) {
			return out, ErrStaleVersion
		}
		return out, nil
	}
	return r.applyAgentControl(ctx, w, db, a, c, req, execute)
}
