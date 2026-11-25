package botwork

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"

	"github.com/XiaoXianThis/Sous/apps/core/internal/autowork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
	"github.com/XiaoXianThis/Sous/apps/core/internal/supervisor"
)

// OrderDeliveryAuthority checks the live rollout gate and the lead's right
// to order the target in the supplied writer, including delegation and policy.
type OrderDeliveryAuthority func(context.Context, *store.Writer, supervisor.BotTurnContext, string) error

// OrderDeliveryHandler consumes the value returned by DecodeOrderDeliveryArgs.
// The registry must additionally gate publication and dispatch of the B spec.
func OrderDeliveryHandler(authorize OrderDeliveryAuthority) ToolHandler {
	if authorize == nil {
		return ToolHandler{}
	}
	check := func(ctx context.Context, w *store.Writer, t supervisor.BotTurnContext, v any) (autowork.OrderDeliveryArgs, error) {
		a, ok := v.(autowork.OrderDeliveryArgs)
		p := t.Authorization
		if !ok || w == nil || p.Mode != botchat.ModeChat || p.BotID == "" || p.BotID == botchat.SupervisorID ||
			p.ProjectID == "" || p.ProjectID == "misc" || t.Conversation.BotID != p.BotID || t.TurnNo <= 0 || a.TaskID == "" {
			return a, botchat.ErrDenied
		}
		return a, authorize(ctx, w, t, a.TaskID)
	}
	return ToolHandler{
		Check: func(ctx context.Context, w *store.Writer, t supervisor.BotTurnContext, v any) error {
			a, err := check(ctx, w, t, v)
			if err != nil {
				return err
			}
			_, err = planOrderDelivery(w, t.Authorization.ProjectID, a)
			return err
		},
		CheckReplay: func(ctx context.Context, w *store.Writer, t supervisor.BotTurnContext, key supervisor.BotStepKey, v any) error {
			a, err := check(ctx, w, t, v)
			if err != nil {
				return err
			}
			step, err := orderDeliveryStep(w, t, key, a, "committed")
			if err != nil {
				return err
			}
			_, found, err := w.ReplayMergeOrder(autowork.StoreMergeOrderStep(step))
			if err == nil && !found {
				return botchat.ErrStaleVersion
			}
			return err
		},
		Execute: func(ctx context.Context, w *store.Writer, t supervisor.BotTurnContext, key supervisor.BotStepKey, v any) (supervisor.BotToolOutcome, error) {
			var out supervisor.BotToolOutcome
			a, err := check(ctx, w, t, v)
			if err != nil {
				return out, err
			}
			step, err := orderDeliveryStep(w, t, key, a, "intended")
			if err != nil {
				return out, err
			}
			prior, found, err := w.ReplayMergeOrder(autowork.StoreMergeOrderStep(step))
			if err != nil {
				return out, err
			}
			result := autowork.OrderDeliveryResult{QueueVersion: prior.QueueVersion, MergeState: prior.MergeState}
			if !found {
				updates, err := planOrderDelivery(w, step.Authority.ProjectID, a)
				if err != nil {
					return out, err
				}
				version, err := autowork.WriteDeliveryProjection(w, step.Authority.ProjectID, a.QueueVersion,
					autowork.DeliveryQueueChange{Entries: updates, Order: &step}, nil)
				if err != nil {
					return out, err
				}
				result = autowork.OrderDeliveryResult{QueueVersion: version, MergeState: updates[0].State}
			}
			raw, err := json.Marshal(result)
			out.Content, out.EffectRef = string(raw), a.TaskID
			return out, err
		},
	}
}

func orderDeliveryStep(w *store.Writer, t supervisor.BotTurnContext, key supervisor.BotStepKey, a autowork.OrderDeliveryArgs, state string) (autowork.DeliveryOrderStep, error) {
	var out autowork.DeliveryOrderStep
	if key.ConversationID == "" || key.ConversationID != t.Conversation.ID || key.TurnNo != t.TurnNo || key.Ordinal < 0 {
		return out, botchat.ErrDenied
	}
	step, err := w.BotTurnStep(key.ConversationID, key.TurnNo, key.Ordinal)
	if err != nil || step.Tool != "order_delivery" || step.State != state {
		return out, botchat.ErrDenied
	}
	raw, err := json.Marshal(a)
	if err != nil {
		return out, err
	}
	out.Authority = autowork.DeliveryOrderAuthority{BotID: t.Authorization.BotID, ProjectID: t.Authorization.ProjectID,
		StepKey: fmt.Sprintf("order:%x", sha256.Sum256(fmt.Appendf(nil, "%s\x00%d\x00%d", key.ConversationID, key.TurnNo, key.Ordinal)))}
	out.TaskID, out.ArgsHash = a.TaskID, fmt.Sprintf("%x", sha256.Sum256(raw))
	return out, nil
}

func planOrderDelivery(w *store.Writer, project string, a autowork.OrderDeliveryArgs) ([]autowork.DeliveryEntry, error) {
	s, err := w.MergeQueue(project)
	if err != nil {
		return nil, err
	}
	// Ordering uses only the projected candidates; no host path or copy
	// metadata is needed to reorder entries in this project.
	v := autowork.DeliveryQueueView{Version: s.Version, Entries: make([]autowork.DeliveryEntry, 0, len(s.Entries))}
	for _, c := range s.Entries {
		v.Entries = append(v.Entries, autowork.DeliveryEntry{MergeCandidate: c})
	}
	return autowork.PlanDeliveryOrder(v, project, a)
}
