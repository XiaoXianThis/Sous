// Package botwork adapts the AutoWork bridge to the lead tool registry.
package botwork

import (
	"context"
	"fmt"

	"github.com/XiaoXianThis/Sous/apps/core/internal/autowork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
	"github.com/XiaoXianThis/Sous/apps/core/internal/supervisor"
	"github.com/XiaoXianThis/Sous/apps/core/internal/tool"
)

// ToolHandler adapts a parsed tool call to the current bot-step writer.
type ToolHandler struct {
	CheckReplay func(context.Context, *store.Writer, supervisor.BotTurnContext, supervisor.BotStepKey, any) error
	Check       func(context.Context, *store.Writer, supervisor.BotTurnContext, any) error
	Execute     func(context.Context, *store.Writer, supervisor.BotTurnContext, supervisor.BotStepKey, any) (supervisor.BotToolOutcome, error)
}

func delegateReceipt(taskID, state string) string {
	outcome := "已登记委派"
	switch state {
	case autowork.StateQueued:
		outcome = "已排队，等待调度"
	case autowork.StateWaitingDeps:
		outcome = "已登记委派，等待依赖任务完成"
	case autowork.StateAwaitingConfirm:
		outcome = "已登记委派，正在等待老板确认，请提醒老板"
	}
	return fmt.Sprintf("任务（编号 %s）%s。", taskID, outcome)
}

// DelegateHandler handles the lead -> helper arm only. The sup -> lead arm
// must keep its own router and must not call AutoWork.
func DelegateHandler(b *autowork.BotBridge) ToolHandler {
	if b == nil {
		return ToolHandler{}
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
	return ToolHandler{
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
			var state string
			if err := w.Tx().QueryRowContext(ctx, `SELECT state FROM auto_work WHERE id=?`, receipt.TaskID).Scan(&state); err != nil {
				return out, err
			}
			out.Content, out.EffectRef = delegateReceipt(receipt.TaskID, state), receipt.TaskID
			return out, nil
		},
	}
}
