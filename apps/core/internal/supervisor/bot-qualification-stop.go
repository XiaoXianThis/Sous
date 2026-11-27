//go:build sous_bot_live_test

package supervisor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/botdriver"
	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/eventlog"
	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

const cancelProbeText = "synthetic text that must never reach the conversation"

// QualifyCodexStop runs the normal Hub dispatcher and stop route on a disposable
// ledger. The provider is entirely in-process; inFlight observes the test-owned
// Guest before the stop while the model stream is still blocked.
func QualifyCodexStop(ctx context.Context, log *eventlog.Log, role botchat.Role, guest botdriver.Guest, inFlight func(context.Context) error) error {
	f, err := seedCodexQualification(ctx, log, role)
	if err != nil {
		return err
	}
	const model = "scripted-codex-stop"
	const tool = "mcp__sous__reply"
	want := provider.Usage{InputTokens: 11, OutputTokens: 4, CachedTokens: 2}
	var calls atomic.Int32
	started, stopped := make(chan error, 1), make(chan error, 1)
	fake := codexStopModel(func(ctx context.Context, req provider.Request, emit func(provider.Delta)) (provider.Response, error) {
		if calls.Add(1) != 1 {
			return provider.Response{}, errors.New("unexpected second model attempt")
		}
		found := false
		for _, m := range req.Messages {
			found = found || strings.Contains(m.PlainText(), f.messageID)
		}
		if !found || len(req.Tools) != 1 || req.Tools[0].Name != tool {
			err := errors.New("unexpected inbox or MCP catalog in model request")
			started <- err
			return provider.Response{}, err
		}
		emit(provider.Delta{Text: cancelProbeText})
		started <- nil
		<-ctx.Done()
		stopped <- context.Cause(ctx)
		// Simulate a provider that sends a final result as cancellation arrives.
		// Include a valid, otherwise publishable MCP reply and plain text.
		return provider.Response{Usage: want, Message: provider.Message{Role: provider.RoleAssistant, Parts: []provider.Part{
			{Text: cancelProbeText}, {ToolCall: &provider.ToolCall{ID: "late_reply", Name: tool,
				Args: json.RawMessage(fmt.Sprintf(`{"ref":%q,"body":"qualification ok"}`, f.messageID))}},
		}}}, nil
	})
	driver := &codexStopDriver{guest: guest, done: make(chan error, 1), proxy: make(chan error, 1)}
	s := f.supervisor(fake, model, driver)
	events, unsubscribe := log.Bus.Subscribe(128)
	defer unsubscribe()
	work, cancel := context.WithCancel(ctx)
	s.Start(work)
	shutdown := sync.OnceFunc(func() { cancel(); s.Wait() })
	defer shutdown()
	s.wakeBots()
	select {
	case err := <-started:
		if err != nil {
			return err
		}
	case err := <-driver.done:
		return fmt.Errorf("Codex exited before the scripted stream began: %v", err)
	case <-ctx.Done():
		return fmt.Errorf("waiting for the scripted stream: %w", ctx.Err())
	}
	turn, err := log.Store.ActiveBotTurn(ctx, f.botID)
	if err != nil || turn.ConversationID != f.convID {
		return fmt.Errorf("expected an active fixture turn: %v", err)
	}
	if err := inFlight(ctx); err != nil {
		return err
	}
	msg, err := f.router.PostUser(ctx, f.convID, botchat.UserMessage{
		ClientMessageID: "qualification-stop", Body: "Stop this turn.", Kind: botchat.KindStop, ExpectedTurnNo: turn.TurnNo,
	})
	if err != nil {
		return fmt.Errorf("route user stop: %w", err)
	}
	select {
	case err := <-driver.done:
		if !errors.Is(err, errBotStopped) {
			return fmt.Errorf("Codex did not exit because of the Hub stop: %v", err)
		}
	case <-ctx.Done():
		return fmt.Errorf("waiting for Codex to exit: %w", ctx.Err())
	}
	// The real Guest Run (including its destruction) and all sideband
	// callbacks have returned before we cancel the supervisor itself.
	shutdown()
	select {
	case cause := <-stopped:
		if !errors.Is(cause, errBotStopped) {
			return fmt.Errorf("model stream lost the Hub stop cause: %v", cause)
		}
	default:
		return errors.New("model stream did not observe cancellation")
	}
	select {
	case err := <-driver.proxy:
		if err != nil {
			return err
		}
	default:
		return errors.New("the in-flight model relay did not return")
	}
	if calls.Load() != 1 || driver.toolCalls.Load() != 0 {
		return fmt.Errorf("unexpected callback counts: models=%d tools=%d", calls.Load(), driver.toolCalls.Load())
	}
	unsubscribe()
	if len(events) == cap(events) {
		return errors.New("event capture filled before the prose check")
	}
	for ev := range events {
		if ev.Type == event.BotMessageDelta {
			return errors.New("the cancelled turn published draft prose")
		}
	}
	latest, err := log.Store.LatestBotTurn(ctx, f.botID)
	if err != nil || latest.TurnNo != turn.TurnNo || latest.State != "stopped" || latest.Reason != "user_control" {
		return fmt.Errorf("the original turn did not stay stopped: turn=%d state=%s reason=%s (%v)", latest.TurnNo, latest.State, latest.Reason, err)
	}
	messages, err := log.Store.ConversationMessagesAfter(ctx, f.convID, 0, 0)
	if err != nil || len(messages) != 2 || messages[0].ID != f.messageID || messages[1].ID != msg.MessageID {
		return fmt.Errorf("expected the original inbox and user stop only: %v", err)
	}
	routes, err := log.Store.BotMessageRoutes(ctx, f.messageID)
	if err != nil || len(routes) != 1 || routes[0].ProcessedAt != 0 {
		return fmt.Errorf("the cancelled inbox was processed or lost: %v", err)
	}
	return f.checkStoppedModel(ctx, turn.TurnNo, role, model, want)
}

func (f codexQualificationFixture) checkStoppedModel(ctx context.Context, turnNo int64, role botchat.Role, model string, want provider.Usage) error {
	st := f.router.Log.Store
	step, err := st.BotTurnStep(ctx, f.convID, turnNo, store.BotModelOrdinal)
	if err != nil || step.Tool != "@model" || step.State != "committed" {
		return fmt.Errorf("the original model reservation is missing: %v", err)
	}
	var total int
	if err := st.DB().QueryRowContext(ctx, `SELECT count(*) FROM bot_turn_steps`).Scan(&total); err != nil || total != 1 {
		return fmt.Errorf("expected only the single model step; got %d steps (%v)", total, err)
	}
	events, err := st.AuditEventsSince(ctx, 0, 1000)
	if err != nil {
		return err
	}
	records := 0
	for _, ev := range events {
		if ev.Type != event.UsageRecorded {
			continue
		}
		records++
		var u event.UsagePayload
		if ev.Decode(&u) != nil || u.BotID != f.botID || u.ConversationID != f.convID || u.TurnNo != turnNo || u.RequestNo != 1 ||
			u.Role != string(role) || u.Model != model || u.Provider != "codex-stop-probe" || u.InputTokens != want.InputTokens || u.OutputTokens != want.OutputTokens || u.CachedTokens != want.CachedTokens {
			return errors.New("model usage lost its original attribution or token counts")
		}
	}
	if records != 1 {
		return fmt.Errorf("expected exactly one usage record, got %d", records)
	}
	return nil
}

type codexStopModel func(context.Context, provider.Request, func(provider.Delta)) (provider.Response, error)

func (codexStopModel) Name() string { return "codex-stop-probe" }
func (p codexStopModel) Stream(ctx context.Context, req provider.Request, emit func(provider.Delta)) (provider.Response, error) {
	return p(ctx, req, emit)
}

type codexStopDriver struct {
	guest     botdriver.Guest
	done      chan error
	proxy     chan error
	toolCalls atomic.Int32
}

func (d *codexStopDriver) RunTurn(ctx context.Context, in TurnInput, catalog ToolCatalog, executor ToolExecutor) TurnResult {
	codex := CodexDriver{Guest: func(string) botdriver.Guest { return d.guest }}
	result := codex.run(ctx, in, catalog, codexStopExecutor{executor, d}, botdriver.Probe)
	select {
	case d.done <- result.Err:
	default:
	}
	return result
}

type codexStopExecutor struct {
	ToolExecutor
	d *codexStopDriver
}

func (e codexStopExecutor) ProxyModel(ctx context.Context, path string, body []byte) provider.Served {
	out := e.ToolExecutor.ProxyModel(ctx, path, body)
	if path == "/v1/responses" {
		var req struct{ Stream bool }
		var err error
		if json.Unmarshal(body, &req) != nil || !req.Stream {
			err = errors.New("Codex did not request a Responses stream")
		} else if out.Status != http.StatusConflict || !bytes.Contains(out.Body, []byte(`"turn_closed"`)) ||
			bytes.Contains(out.Body, []byte(cancelProbeText)) || bytes.Contains(out.Body, []byte("late_reply")) {
			err = fmt.Errorf("the cancelled model stream escaped the lease fence (HTTP %d)", out.Status)
		}
		select {
		case e.d.proxy <- err:
		default:
		}
	}
	return out
}

func (e codexStopExecutor) Execute(ctx context.Context, batch TurnToolBatch) ([]TurnToolResult, error) {
	e.d.toolCalls.Add(int32(len(batch.Calls)))
	return e.ToolExecutor.Execute(ctx, batch)
}
