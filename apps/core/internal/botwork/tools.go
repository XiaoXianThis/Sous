// Package botwork adapts the AutoWork bridge to the lead tool registry.
package botwork

import (
	"context"
	"encoding/json"

	"github.com/XiaoXianThis/Sous/apps/core/internal/autowork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/leadagent"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
	"github.com/XiaoXianThis/Sous/apps/core/internal/supervisor"
	"github.com/XiaoXianThis/Sous/apps/core/internal/tool"
)

// DelegateHandler handles the lead -> helper arm only. The sup -> lead arm
// must keep its own router and must not call AutoWork.
func DelegateHandler(b *autowork.BotBridge) leadagent.BotToolHandler {
	if b == nil {
		return leadagent.BotToolHandler{}
	}
	turn := func(t supervisor.BotTurnContext) tool.BotTurn {
		return tool.BotTurn{Policy: t.Authorization, ConversationID: t.Conversation.ID, TurnNo: t.TurnNo, SignalIDs: t.SignalIDs}
	}
	check := func(ctx context.Context, w *store.Writer, t supervisor.BotTurnContext, v any) error {
		a, ok := v.(*botchat.DelegateArgs)
		if !ok {
			return botchat.ErrDenied
		}
		return b.CheckDelegate(ctx, w, turn(t), a)
	}
	return leadagent.BotToolHandler{
		Check: check,
		Execute: func(ctx context.Context, w *store.Writer, t supervisor.BotTurnContext, key supervisor.BotStepKey, v any) (supervisor.BotToolOutcome, error) {
			var out supervisor.BotToolOutcome
			a, ok := v.(*botchat.DelegateArgs)
			if !ok || key.ConversationID != t.Conversation.ID || key.TurnNo != t.TurnNo {
				return out, botchat.ErrDenied
			}
			receipt, err := b.Delegate(ctx, w, turn(t), key.Ordinal, a)
			if err != nil {
				return out, err
			}
			raw, err := json.Marshal(receipt)
			out.Content, out.EffectRef = string(raw), receipt.TaskID
			return out, err
		},
	}
}
