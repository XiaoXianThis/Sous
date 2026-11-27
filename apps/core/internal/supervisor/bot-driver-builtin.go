package supervisor

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
)

// builtinTurnDriver preserves the existing provider transcript and cache layout.
// Its renderer packet is reconstructed by the Hub, never by a driver session.
type builtinTurnDriver struct {
	req provider.Request
}

func (d builtinTurnDriver) RunTurn(ctx context.Context, input TurnInput, catalog ToolCatalog, tools ToolExecutor) TurnResult {
	req := d.req
	req.Tools = catalog.Specs()
	argumentStreaks := map[string]int{}
	for {
		n, err := tools.BeginModelCall(ctx)
		if err != nil {
			return TurnResult{Err: err}
		}
		modelReq := req.WithToolArgumentErrors()
		if string(input.Role) == string(botchat.RoleLead) {
			modelReq = modelReq.WithNonStrictResponsesTool("delegate")
		}
		resp, err := tools.StreamModel(ctx, n, modelReq, nil)
		if ctx.Err() != nil {
			return TurnResult{Err: ctx.Err()}
		}
		if err != nil {
			return TurnResult{Err: err}
		}
		calls, text := resp.Message.ToolCalls(), resp.Message.PlainText()
		if len(calls) == 0 {
			// The Hub constructs this private adapter; replacement drivers cannot speak through this channel.
			tools.(*turnExecutor).legacyReply = boundBotReply(text)
			return TurnResult{}
		}
		if n == MaxSteps-1 || len(calls) > 128 {
			return TurnResult{Err: errBotBudget}
		}
		batch, err := tools.Execute(ctx, TurnToolBatch{Calls: calls, HasText: strings.TrimSpace(text) != ""})
		if err != nil {
			return TurnResult{Err: err}
		}
		results := provider.Message{Role: provider.RoleTool}
		rejected := map[string]bool{}
		for i, result := range batch {
			call := calls[i]
			previous, seenThisRound := rejected[call.Name]
			rejected[call.Name] = (previous || !seenThisRound) && result.ArgumentRejection != nil
			if result.Silent {
				return TurnResult{}
			}
			origin := result.Origin
			r := &provider.ToolResult{CallID: call.ID, IsError: result.IsError, Content: botchat.RenderData(origin, result.Content)}
			if result.NewMessages > 0 {
				r.Content += fmt.Sprintf("\n\n【sous】收件箱有 %d 条新消息。", result.NewMessages)
			}
			results.Parts = append(results.Parts, provider.Part{ToolResult: r})
		}
		// One strike per tool per completed model round, not per call in a
		// batch. A missing tool or a different result breaks its streak.
		for name := range argumentStreaks {
			if !rejected[name] {
				delete(argumentStreaks, name)
			}
		}
		for name, invalid := range rejected {
			if invalid {
				argumentStreaks[name]++
				if argumentStreaks[name] >= 3 {
					return TurnResult{Err: errBotArguments}
				}
			}
		}
		if n == MaxSteps-2 {
			results.Parts[len(results.Parts)-1].ToolResult.Content += wrapUpNote
		}
		msg := resp.Message
		msg.Role = provider.RoleAssistant
		msg.Parts = slices.Clone(msg.Parts)
		for i, p := range msg.Parts {
			if p.Text != "" {
				msg.Parts[i].Text = botchat.RenderData("assistant", p.Text)
			}
		}
		req.Messages = append(req.Messages, msg, results)
		req.CacheAt = slices.Clone(req.CacheAt)
		if len(req.CacheAt) > 0 {
			req.CacheAt[len(req.CacheAt)-1] = len(req.Messages) - 1
		}
	}
}
