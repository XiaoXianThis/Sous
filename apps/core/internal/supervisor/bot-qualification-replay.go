//go:build sous_bot_live_test

package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/botdriver"
	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/eventlog"
	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

// QualifyCodexReplay uses a private disk ledger. killGuest runs while the first
// real MCP response is held after Execute commits, with the Hub still running.
// Only after it confirms Guest death do we shut down and reopen the Hub.
func QualifyCodexReplay(ctx context.Context, path string, role botchat.Role, first, second botdriver.Guest, killGuest func(context.Context) error) error {
	st, err := store.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()
	f, err := seedCodexQualification(ctx, eventlog.New(st, event.NewBus()), role)
	if err != nil {
		return err
	}

	attempt, shutdown := context.WithCancel(ctx)
	defer shutdown()
	var original store.BotTurnStep
	var claim TurnCheckpoint
	var killErr error
	killed := false
	interrupt := func(out TurnToolResult) error {
		// Read through the Store, independently of the writer transaction.
		step, err := st.BotTurnStep(ctx, f.convID, claim.TurnNo, 0)
		original = step
		if err != nil || original.Tool != "reply" || original.State != "committed" || original.EffectRef == "" || out.Content != qualificationReceipt {
			killErr = fmt.Errorf("reply not committed before the receipt barrier: %v", err)
		} else if err := f.checkReplayState(ctx, original.EffectRef, false); err != nil {
			killErr = err
		} else {
			killErr = killGuest(ctx)
			killed = killErr == nil
		}
		shutdown() // do not turn a lost transport into a terminal failure in the ledger
		return context.Canceled
	}
	model1 := &codexReplayModel{messageID: f.messageID}
	driver1 := codexReplayDriver{guest: first, inbox: f.messageID, enter: func(cp TurnCheckpoint) error {
		claim = cp
		if cp.Resumed || cp.ConversationID != f.convID || cp.TurnNo == 0 {
			return errors.New("first Guest did not start a fresh claim")
		}
		return nil
	}, receipt: interrupt}
	s := f.supervisor(model1, "scripted-replay", driver1)
	s.ctx = attempt
	_, _, err = s.nextBotTurn(attempt, f.botID)
	if killErr != nil {
		return killErr
	}
	if !killed || model1.calls != 1 || !errors.Is(err, context.Canceled) || ctx.Err() != nil {
		return fmt.Errorf("did not interrupt the real Guest after commit and before receipt: models=%d, error=%v, parent=%v", model1.calls, err, ctx.Err())
	}
	if err := st.Close(); err != nil {
		return err
	}
	reopened, err := store.Open(path)
	if err != nil {
		return err
	}
	st = reopened
	log := eventlog.New(st, event.NewBus())
	if err := log.EnableBotChat(ctx); err != nil {
		return err
	}
	f.router = &botchat.Router{Log: log, Now: f.router.Now}
	active, err := st.ActiveBotTurn(ctx, f.botID)
	if err != nil || active.ConversationID != claim.ConversationID || active.TurnNo != claim.TurnNo {
		return fmt.Errorf("original claim missing on reopen: %v", err)
	}
	if err := f.checkReplayState(ctx, original.EffectRef, false); err != nil {
		return err
	}

	model2 := &codexReplayModel{messageID: f.messageID, replay: true}
	replayed := 0
	driver2 := codexReplayDriver{guest: second, inbox: f.messageID, enter: func(cp TurnCheckpoint) error {
		if !cp.Resumed || cp.ConversationID != claim.ConversationID || cp.TurnNo != claim.TurnNo || cp.Generation != claim.Generation || cp.SegmentRevision != claim.SegmentRevision {
			return errors.New("second Guest did not resume the original claim")
		}
		return nil
	}, receipt: func(out TurnToolResult) error {
		replayed++
		if out.Content != qualificationReceipt {
			return errors.New("replay did not return the committed receipt")
		}
		return nil
	}}
	s = f.supervisor(model2, "scripted-replay", driver2)
	s.ctx = ctx
	if ran, _, err := s.nextBotTurn(ctx, f.botID); err != nil || !ran || replayed != 1 || model2.calls != 2 || !model2.sawReceipt {
		return fmt.Errorf("second Guest did not consume the replayed receipt: ran=%t, tools=%d, models=%d, saw receipt=%t (%v)", ran, replayed, model2.calls, model2.sawReceipt, err)
	}
	latest, err := st.LatestBotTurn(ctx, f.botID)
	if err != nil || latest.TurnNo != claim.TurnNo || latest.State != "done" {
		return fmt.Errorf("original claim was not completed: turn=%d state=%s (%v)", latest.TurnNo, latest.State, err)
	}
	after, err := st.BotTurnStep(ctx, f.convID, claim.TurnNo, 0)
	if err != nil || after.State != original.State || after.EffectRef != original.EffectRef || after.Result != original.Result || after.ArgsHash != original.ArgsHash {
		return fmt.Errorf("replay changed the persisted tool step: %v", err)
	}
	var steps int
	if err := st.DB().QueryRowContext(ctx, `SELECT count(*) FROM bot_turn_steps WHERE tool <> '@model'`).Scan(&steps); err != nil || steps != 1 {
		return fmt.Errorf("expected one tool step after replay, got %d (%v)", steps, err)
	}
	return f.checkReplayState(ctx, original.EffectRef, true)
}

func (f codexQualificationFixture) checkReplayState(ctx context.Context, effect string, processed bool) error {
	st := f.router.Log.Store
	msgs, err := st.ConversationMessagesAfter(ctx, f.convID, 0, 0)
	if err != nil || len(msgs) != 2 || msgs[0].ID != f.messageID || msgs[1].ID != effect || msgs[1].ReplyToID != f.messageID {
		return fmt.Errorf("expected one persisted linked reply and no other output: %v", err)
	}
	routes, err := st.BotMessageRoutes(ctx, f.messageID)
	if err != nil || len(routes) != 1 || (routes[0].ProcessedAt != 0) != processed {
		return fmt.Errorf("unexpected original inbox settlement (want processed=%t): %v", processed, err)
	}
	if r := routes[0].Receipt; r.State != "replied" || r.ReplyMessageID != effect || r.RepliedAt == 0 {
		return errors.New("the original inbox lost its linked reply receipt")
	}
	return nil
}

type codexReplayDriver struct {
	guest   botdriver.Guest
	inbox   string
	enter   func(TurnCheckpoint) error
	receipt func(TurnToolResult) error
}

func (d codexReplayDriver) RunTurn(ctx context.Context, in TurnInput, catalog ToolCatalog, executor ToolExecutor) TurnResult {
	if len(in.Inbox) != 1 || in.Inbox[0].ID != d.inbox || in.Inbox[0].Authority != "instruction" {
		return TurnResult{Err: errors.New("wrong claimed inbox")}
	}
	if err := d.enter(in.Checkpoint); err != nil {
		return TurnResult{Err: err}
	}
	codex := CodexDriver{Guest: func(string) botdriver.Guest { return d.guest }}
	return codex.run(ctx, in, catalog, codexReplayExecutor{executor, d.receipt}, botdriver.Probe)
}

type codexReplayExecutor struct {
	ToolExecutor
	receipt func(TurnToolResult) error
}

func (e codexReplayExecutor) Execute(ctx context.Context, batch TurnToolBatch) ([]TurnToolResult, error) {
	out, err := e.ToolExecutor.Execute(ctx, batch)
	if err != nil {
		return nil, err
	}
	if len(out) != 1 || out[0].IsError {
		return nil, errors.New("expected one accepted reply")
	}
	// This is the barrier: the Hub writer returned, but CodexDriver has not
	// received a result to serialize onto the real Guest's sideband.
	if err := e.receipt(out[0]); err != nil {
		return nil, err
	}
	return out, nil
}

type codexReplayModel struct {
	messageID  string
	replay     bool
	calls      int
	sawReceipt bool
}

func (*codexReplayModel) Name() string { return "codex-replay-probe" }
func (p *codexReplayModel) Stream(_ context.Context, req provider.Request, _ func(provider.Delta)) (provider.Response, error) {
	const tool = "mcp__sous__reply"
	const id = "call_lost_receipt"
	p.calls++
	switch p.calls {
	case 1:
		for _, m := range req.Messages {
			if strings.Contains(m.PlainText(), p.messageID) && len(req.Tools) == 1 && req.Tools[0].Name == tool {
				args, _ := json.Marshal(botchat.ReplyArgs{Ref: p.messageID, Body: "qualification ok"})
				return provider.Response{Message: provider.Message{Role: provider.RoleAssistant, Parts: []provider.Part{{
					ToolCall: &provider.ToolCall{ID: id, Name: tool, Args: args},
				}}}}, nil
			}
		}
	case 2:
		if p.replay {
			for _, m := range req.Messages {
				for _, part := range m.Parts {
					if r := part.ToolResult; r != nil && r.CallID == id && strings.Contains(r.Content, qualificationReceipt) {
						p.sawReceipt = true
						return provider.Response{Message: provider.Text(provider.RoleAssistant, "unpublished after replay")}, nil
					}
				}
			}
		}
	}
	return provider.Response{}, &provider.APIError{Status: 422}
}
