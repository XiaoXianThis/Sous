package supervisor

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

// botModelProxy belongs to one claimed Hub turn. The caller owns the turn
// cancellation function and the provider binding; neither comes from the Guest.
// Only a request translated into Provider.Stream spends a model request. Local
// model discovery, token estimates and malformed requests do not reach upstream.
type botModelProxy struct {
	s      *Supervisor
	work   botWork
	ctx    context.Context
	cancel context.CancelCauseFunc
	p      provider.Provider
	model  string
	effort string

	mu sync.Mutex // one relay generation in flight, including its usage append
}

func (s *Supervisor) newBotModelProxy(ctx context.Context, b botWork, p provider.Provider, model, effort string) *botModelProxy {
	ctx, cancel := context.WithCancelCause(ctx)
	return &botModelProxy{s: s, work: b, ctx: ctx, cancel: cancel, p: p, model: model, effort: effort}
}

func (m *botModelProxy) Serve(ctx context.Context, path string, body []byte) provider.Served {
	if m.ctx.Err() != nil {
		return stoppedBotProxy(context.Cause(m.ctx))
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(m.ctx, cancel)
	defer stop()
	out := provider.ServeHTTPBody(ctx, m, m.model, m.effort, path, body, provider.ServeLimits{OnlyFunctionNamespace: "mcp__sous"})
	if cause := context.Cause(m.ctx); cause != nil {
		return stoppedBotProxy(cause)
	}
	return out
}

func stoppedBotProxy(cause error) provider.Served {
	if errors.Is(cause, errBotBudget) {
		return provider.Served{Status: http.StatusTooManyRequests, ContentType: "application/json", Body: []byte(`{"error":{"type":"model_limit","code":"model_limit","message":"Bot turn model request limit reached"}}`)}
	}
	return provider.Served{Status: http.StatusConflict, ContentType: "application/json", Body: []byte(`{"error":{"type":"turn_closed","code":"turn_closed","message":"Bot turn is no longer active"}}`)}
}

func (m *botModelProxy) Name() string { return m.p.Name() }

func (m *botModelProxy) Stream(ctx context.Context, req provider.Request, onDelta func(provider.Delta)) (provider.Response, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := context.Cause(m.ctx); err != nil {
		return provider.Response{}, err
	}
	n, err := m.s.reserveProxyModelCall(ctx, m.work)
	if err != nil {
		if errors.Is(err, errBotBudget) || errors.Is(err, errBotStale) {
			// A CLI may retry errors, return end_turn, or try another tool.
			// The Hub must use the proxy's cause, not the CLI stop reason.
			m.cancel(err)
		}
		return provider.Response{}, err
	}
	return m.s.streamBotModel(ctx, m.work, n, m.p, req, onDelta)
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
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if _, err := s.opt.Log.Append(writeCtx, event.New(event.UsageRecorded, event.ActorSupervisor, b.conv.ThreadID, event.UsagePayload{
		Provider: p.Name(), Model: provider.ModelOf(resp, req.Model), Role: b.bot.Kind,
		InputTokens: usage.InputTokens, OutputTokens: usage.OutputTokens, CachedTokens: usage.CachedTokens,
		BotID: b.bot.ID, ConversationID: b.conv.ID, TurnNo: b.turn.TurnNo, RequestNo: n + 1,
	})); err != nil {
		// Fail closed instead of returning an unmetered result to the driver.
		return provider.Response{}, err
	}
	return resp, streamErr
}
