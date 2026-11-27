package supervisor

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

func stoppedBotProxy(cause error) provider.Served {
	if errors.Is(cause, errBotBudget) {
		return provider.Served{Status: http.StatusTooManyRequests, ContentType: "application/json", Body: []byte(`{"error":{"type":"model_limit","code":"model_limit","message":"Bot turn model request limit reached"}}`)}
	}
	return provider.Served{Status: http.StatusConflict, ContentType: "application/json", Body: []byte(`{"error":{"type":"turn_closed","code":"turn_closed","message":"Bot turn is no longer active"}}`)}
}

func (s *Supervisor) reserveProxyModelCall(ctx context.Context, b botWork) (int, error) {
	var n int
	_, err := s.opt.Log.Write(ctx, func(w *store.Writer) error {
		if err := s.liveBotTurn(ctx, w, b); err != nil {
			return err
		}
		for n = 0; n < MaxSteps; n++ {
			_, err := w.BotTurnStep(b.conv.ID, b.turn.TurnNo, store.BotModelOrdinal+n)
			if errors.Is(err, store.ErrNotFound) {
				return s.appendBotModelCall(w, b, n)
			}
			if err != nil {
				return err
			}
		}
		return errBotBudget
	})
	return n, err
}

func (s *Supervisor) appendBotModelCall(w *store.Writer, b botWork, n int) error {
	_, err := w.Append(botEvent(event.BotTurnStep, b.conv.ThreadID, s.opt.Now().UnixMilli(), event.BotTurnStepPayload{
		ConversationID: b.conv.ID, TurnNo: b.turn.TurnNo, Ordinal: store.BotModelOrdinal + n, Tool: "@model", ArgsHash: b.snapshot.RequestHash, State: "committed"}))
	return err
}

// streamBotModel runs only after an admission was written. Even a failed or
// canceled attempt spends that request; record any usage reported before it
// failed. Do not let cancellation erase an otherwise completed usage append.
func (s *Supervisor) streamBotModel(ctx context.Context, b botWork, n int, p provider.Provider, req provider.Request, onDelta func(provider.Delta)) (provider.Response, error) {
	resp, streamErr := p.Stream(ctx, req, onDelta)
	usage := resp.Usage
	unconfirmed := modelOutcomeUnconfirmed(ctx, streamErr)
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if _, err := s.opt.Log.Append(writeCtx, event.New(event.UsageRecorded, event.ActorSupervisor, b.conv.ThreadID, event.UsagePayload{
		Provider: p.Name(), Model: provider.ModelOf(resp, req.Model), Role: b.bot.Kind,
		InputTokens: usage.InputTokens, OutputTokens: usage.OutputTokens, CachedTokens: usage.CachedTokens,
		BotID: b.bot.ID, ConversationID: b.conv.ID, TurnNo: b.turn.TurnNo, RequestNo: n + 1,
		OutcomeConfirmed: !unconfirmed,
	})); err != nil {
		// Fail closed instead of returning an unmetered result to the driver.
		return provider.Response{}, err
	}
	if unconfirmed {
		return resp, errBotModelUnconfirmed
	}
	if streamErr != nil {
		return resp, &botModelError{cause: streamErr, attempts: n + 1}
	}
	return resp, nil
}

func modelOutcomeUnconfirmed(ctx context.Context, err error) bool {
	var upstream *provider.APIError
	return err != nil && !errors.As(err, &upstream) && (ctx.Err() != nil || errors.Is(err, context.Canceled))
}
