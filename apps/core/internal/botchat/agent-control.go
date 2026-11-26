package botchat

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/ids"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

type agentControl struct {
	Actor
	Kind                   MessageKind
	DelegationID, Body     string
	Refs, Attachments      []string
	Mode                   store.DeliveryMode
	Scope                  *Scope
	Deadline               time.Time
	ExpectedRevision       int64
	ExpectedGeneration     int64
	ClientKey, RequestHash string
	ReplyToID              string
}

func (r *Router) appendAgentControl(ctx context.Context, w *store.Writer, db AgentLedger, a store.AgentRef, c store.Conversation, req agentControl) (PostedMessage, error) {
	return r.applyAgentControl(ctx, w, db, a, c, req, true)
}

func (r *Router) applyAgentControl(ctx context.Context, w *store.Writer, db AgentLedger, a store.AgentRef, c store.Conversation, req agentControl, execute bool) (PostedMessage, error) {
	var out PostedMessage
	if !validID(req.DelegationID) || !validText(req.Body, maxMessageRunes) || !validRefs(req.Refs, "") || req.ReplyToID != "" || len(req.Attachments) != 0 {
		return out, ErrInvalid
	}
	bot := Actor{Kind: ActorBot, ID: a.BotID}
	if req.DelegationID != a.DelegationID || req.Actor != bot && req.Actor != (Actor{Kind: ActorUser, ID: "user"}) {
		return out, store.ErrNotFound
	}
	d, err := w.BotDelegation(a.DelegationID)
	if err != nil {
		return out, err
	}
	if d.BotID != a.BotID || d.Issuer != participant(bot) || d.ProjectID != a.ProjectID ||
		d.Assignee != "agent:"+a.ID && d.Assignee != "helper:"+a.HelperID {
		return out, store.ErrNotFound
	}
	now := r.now()
	// Expiry still never counts as a stop; this only lets the user record one.
	closing := req.Kind == KindStop && req.Actor.Kind == ActorUser && r.Agents != nil && r.Agents.StopBlocked != nil &&
		r.Agents.StopBlocked(ctx, w, a) == nil
	if d.State != string(DelegationActive) || !closing && d.ExpiresAt <= now.UnixMilli() || req.ExpectedRevision != 0 && req.ExpectedRevision != d.Revision {
		return out, ErrStaleVersion
	}
	action := AgentSteer
	if req.Kind == KindStop {
		action = AgentStop
		if req.Mode != "" || req.Scope != nil || !req.Deadline.IsZero() {
			return out, ErrInvalid
		}
	} else if req.Kind != KindSteer {
		return out, ErrInvalid
	}
	var deadline time.Time
	if !closing {
		if deadline, err = r.authorizeAgent(ctx, w, a, action, now); err != nil {
			return out, err
		}
	}
	if req.ExpectedGeneration != 0 && a.RuntimeEpoch != req.ExpectedGeneration {
		return out, ErrStaleVersion
	}
	updated := req.Kind == KindStop || req.Scope != nil || !req.Deadline.IsZero()
	if req.Scope != nil {
		var prior Scope
		if err := json.Unmarshal(d.Scope, &prior); err != nil {
			return out, err
		}
		if !ScopeWithin(*req.Scope, prior) {
			return out, ErrScopeConflict
		}
		d.Scope, _ = json.Marshal(req.Scope)
	}
	if !req.Deadline.IsZero() {
		if !req.Deadline.After(now) || req.Deadline.UnixMilli() > d.ExpiresAt || req.Deadline.After(deadline) {
			return out, ErrScopeConflict
		}
		d.ExpiresAt = req.Deadline.UnixMilli()
	}
	var routes []event.BotRoute
	if req.Kind == KindSteer {
		if updated {
			// A scope/expiry reduction must fence an old wider turn. Do not
			// replace an explicitly requested but unsupported piggyback.
			switch req.Mode {
			case "", store.DeliveryInterrupt:
			case store.DeliveryPiggyback:
				if !r.Agents.Modes(a, req.Mode) {
					return out, ErrUnsupportedDelivery
				}
			default:
				return out, ErrUnsupportedDelivery
			}
			req.Mode = store.DeliveryInterrupt
		} else if req.Mode == "" {
			req.Mode = r.Agents.defaultDelivery(a)
		}
		if req.Mode == "" || !r.Agents.Modes(a, req.Mode) {
			return out, ErrUnsupportedDelivery
		}
		routes = append(routes, inboxRoute(req.Actor, Actor{Kind: ActorAgent, ID: a.ID}, RouteDirect, req.Kind, true, now, bot))
	}
	if !execute {
		return out, nil
	}
	if req.Actor.Kind == ActorUser {
		routes = append(routes, inboxRoute(req.Actor, bot, RouteCC, req.Kind, true, now, Actor{}))
	}
	if updated {
		d.Revision++
	}
	out, err = appendMessage(ctx, w, now, c, req.Actor, event.MessagePayload{Content: req.Body}, event.BotMessageRoutedPayload{
		MessageID: ids.New(), Kind: string(req.Kind), Refs: req.Refs, Urgent: true, Delivery: string(req.Mode), Routes: routes,
		ClientKey: req.ClientKey, RequestHash: req.RequestHash,
		Flags: encodeFlags(MessageFlags{Control: &ControlLink{DelegationID: d.DelegationID, Revision: d.Revision}}),
	})
	if err != nil || !updated {
		return out, err
	}
	if req.Kind == KindStop {
		d.State = string(DelegationStopped)
	}
	if err := appendAt(w, now, event.BotDelegationPut, d.Issuer, c.ThreadID, d.BotDelegationPayload); err != nil {
		return out, err
	}
	if req.Kind == KindStop {
		err = r.closeAgentAsks(ctx, w, db, c, a.ID, event.BotTodoReasonStopped, now)
	}
	return out, err
}

// appendAgentBotControl only takes the arm whose task has a real P3 agent.
// A P2 helper with no such agent still falls through to the P2 refusal.
func (r *Router) appendAgentBotControl(ctx context.Context, w *store.Writer, req ControlRequest) (PostedMessage, bool, error) {
	var out PostedMessage
	if r.Agents == nil || req.Actor.ID == SupervisorID {
		return out, false, nil
	}
	db, err := r.agentLedger(w)
	if err != nil {
		return out, true, err
	}
	a, err := db.AgentForDelegation(req.DelegationID)
	if errors.Is(err, store.ErrNotFound) {
		return out, false, nil
	}
	if err != nil {
		return out, true, err
	}
	if req.Actor.ID != a.BotID {
		return out, true, store.ErrNotFound
	}
	c, err := r.agentConversation(w, a)
	if err != nil {
		return out, true, err
	}
	out, err = r.appendAgentControl(ctx, w, db, a, c, agentControl{Actor: req.Actor, Kind: req.Kind, DelegationID: req.DelegationID,
		Body: req.Body, Refs: req.Refs, Scope: req.Scope, Deadline: req.Deadline, ExpectedRevision: req.ExpectedRevision, ExpectedGeneration: req.ExpectedGeneration})
	return out, true, err
}
