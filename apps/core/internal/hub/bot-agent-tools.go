package hub

import (
	"context"

	"github.com/XiaoXianThis/Sous/apps/core/internal/autowork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/botwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
	"github.com/XiaoXianThis/Sous/apps/core/internal/supervisor"
)

type agentTools struct {
	botwork.P3Dispatcher
	router  *botchat.Router
	enabled func() bool
	profile botchat.AgentToolProfile
	order   bool
}

func (a agentTools) Specs(_ context.Context, row store.Bot, mode botchat.TurnMode) ([]provider.ToolSpec, error) {
	if !a.enabled() || row.ArchivedAt != 0 {
		return nil, nil
	}
	var queue []botchat.ToolSpec
	if a.order {
		queue = append(queue, botchat.ToolSpec(autowork.OrderDeliveryToolSpec()))
	}
	specs := a.router.P3ToolSpecs(botchat.Role(row.Kind), mode, true, a.profile, queue...)
	out := make([]provider.ToolSpec, 0, len(specs))
	for _, s := range specs {
		out = append(out, provider.ToolSpec(s))
	}
	return out, nil
}

func (a agentTools) Check(ctx context.Context, w *store.Writer, t supervisor.BotTurnContext, c provider.ToolCall) error {
	_, err := a.P3Dispatcher(ctx, w, t, supervisor.BotStepKey{}, c, botwork.P3Check)
	return err
}

func (a agentTools) CheckReplay(ctx context.Context, w *store.Writer, t supervisor.BotTurnContext, k supervisor.BotStepKey, c provider.ToolCall) error {
	_, err := a.P3Dispatcher(ctx, w, t, k, c, botwork.P3Replay)
	return err
}

func (a agentTools) Execute(ctx context.Context, w *store.Writer, t supervisor.BotTurnContext, k supervisor.BotStepKey, c provider.ToolCall) (supervisor.BotToolOutcome, error) {
	return a.P3Dispatcher(ctx, w, t, k, c, botwork.P3Execute)
}
