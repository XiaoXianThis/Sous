package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

type scriptedTurnDriver func(context.Context, TurnInput, ToolCatalog, ToolExecutor) TurnResult

func (d scriptedTurnDriver) RunTurn(ctx context.Context, input TurnInput, catalog ToolCatalog, tools ToolExecutor) TurnResult {
	return d(ctx, input, catalog, tools)
}

func useTestDriver(t *testing.T, f *botFixture, opt *Options, d scriptedTurnDriver) {
	t.Helper()
	// The production profile has no driver-write API yet.
	if _, err := f.st.DB().ExecContext(f.ctx, `UPDATE bots SET driver='contract-test' WHERE id=?`, f.p.ID); err != nil {
		t.Fatal(err)
	}
	opt.Bot.Drivers = map[string]TurnDriver{"contract-test": d}
}

func TestBotDriverCheckpointOrderingAndTrailingText(t *testing.T) {
	f := newBotFixture(t)
	if f.p.Driver != store.BuiltinBotDriver || f.sup.Driver != store.BuiltinBotDriver {
		t.Fatal("new bot did not default to builtin")
	}
	router := &botchat.Router{Log: f.log, Now: f.now}
	post := func(c store.Conversation, key string) botchat.PostedMessage {
		t.Helper()
		p, err := router.PostUser(f.ctx, c.ID, botchat.UserMessage{Body: key, ClientMessageID: key})
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	first, second, third := post(f.pm, "first"), post(f.pm, "second"), post(f.topic, "third")
	const discarded = "never put this text in messages or events"
	var effects, models int
	opt := f.options(scriptedBot(func(context.Context, provider.Request, func(provider.Delta)) (provider.Response, error) {
		models++
		return botText(discarded), nil
	}), scriptedBotTools{call: func(_ context.Context, w *store.Writer, _ BotTurnContext, _ BotStepKey, _ provider.ToolCall) (BotToolOutcome, error) {
		effects++
		return BotToolOutcome{Content: "durable receipt", EffectRef: "effect-1"}, w.Enqueue("fixture", "effect-1", nil)
	}})
	opt.Bot.Team = func(context.Context, string) ([]BotTeamItem, error) {
		return []BotTeamItem{{ID: "one", State: "running"}}, nil
	}
	attempt, interrupt := context.WithCancel(f.ctx)
	defer interrupt()
	var original TurnInput
	var runs int
	useTestDriver(t, f, &opt, func(ctx context.Context, in TurnInput, catalog ToolCatalog, tools ToolExecutor) TurnResult {
		runs++
		if in.Role != botchat.RoleLead || in.Mode != botchat.ModeChat || in.Environment.Revision == 0 || len(in.Environment.Projects) != 1 || in.Environment.Projects[0].ID != "p" {
			t.Fatalf("unscoped or incomplete driver input: %+v", in)
		}
		switch runs {
		case 1, 2:
			if len(in.Inbox) != 2 || in.Inbox[0].ID != first.MessageID || in.Inbox[1].ID != second.MessageID || in.Inbox[0].Seq >= in.Inbox[1].Seq || in.Inbox[0].Actor != "user" || in.Inbox[0].Authority != "instruction" {
				t.Fatalf("unexpected inbox order or authority: %+v", in.Inbox)
			}
		case 3:
			if len(in.Inbox) != 1 || in.Inbox[0].ID != third.MessageID || in.Checkpoint.ConversationID != f.topic.ID || len(in.History) != 0 {
				t.Fatalf("cross-topic input leaked into new checkpoint: %+v", in)
			}
			return TurnResult{}
		default:
			t.Fatal("duplicate input was claimed as new work")
		}
		batch := TurnToolBatch{Calls: botCall("memory_search", `{"query":"once"}`).Message.ToolCalls()}
		out, err := tools.Execute(ctx, batch)
		if err != nil || len(out) != 1 || out[0].Content != "durable receipt" {
			t.Fatalf("receipt: %+v %v", out, err)
		}
		if runs == 1 {
			original = in
			interrupt() // after the effect commits, before FinishTurn
			return TurnResult{Err: ctx.Err()}
		}
		if !in.Checkpoint.Resumed {
			t.Fatal("rebuild did not resume the checkpoint")
		}
		in.Checkpoint.Resumed = false
		if !reflect.DeepEqual(in, original) {
			t.Fatalf("checkpoint drift: got %+v want %+v", in, original)
		}
		model := tools.ProxyModel(ctx, "/v1/chat/completions", []byte(`{"model":"test","messages":[{"role":"user","content":"answer"}]}`))
		if model.Status != 200 || !strings.Contains(string(model.Body), discarded) {
			t.Fatalf("leased model: %+v", model)
		}
		return TurnResult{TailText: discarded}
	})
	if err := durableBotRun(attempt, opt, f.p.ID); !errors.Is(err, context.Canceled) {
		t.Fatalf("interrupted run: %v", err)
	}
	if f.receipt(first.MessageID).ProcessedAt != 0 || f.receipt(second.MessageID).ProcessedAt != 0 {
		t.Fatal("interrupted turn acknowledged uncompleted items")
	}
	if !f.next(opt, f.p.ID) || !f.next(opt, f.p.ID) || f.next(opt, f.p.ID) {
		t.Fatal("expected exactly one resumed turn and one next-topic turn")
	}
	if replay := post(f.pm, "first"); !replay.Replayed || replay.MessageID != first.MessageID || f.next(opt, f.p.ID) {
		t.Fatal("replayed message ID was processed again")
	}
	for _, p := range []botchat.PostedMessage{first, second, third} {
		if r := f.receipt(p.MessageID); r.ProcessedAt == 0 || r.Receipt.State != "read" {
			t.Fatalf("wrong receipt: %+v", r)
		}
	}
	if effects != 1 || models != 1 {
		t.Fatalf("effect or upstream repeated: effects=%d models=%d", effects, models)
	}
	msgs, err := f.st.ConversationMessagesAfter(f.ctx, f.pm.ID, 0, 0)
	if err != nil || len(msgs) != 2 {
		t.Fatalf("replacement driver's text was published: %+v %v", msgs, err)
	}
	var raw string
	if err := f.st.DB().QueryRowContext(f.ctx, `SELECT payload FROM events WHERE type=?`, event.BotTrailingTextDropped).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var diagnostic event.BotTrailingTextDroppedPayload
	if err := json.Unmarshal([]byte(raw), &diagnostic); err != nil || diagnostic.Bytes != len(discarded) || diagnostic.Hash != botHash([]byte(discarded)) || strings.Contains(raw, discarded) {
		t.Fatalf("trailing diagnostic included more than byte count and hash: %s %v", raw, err)
	}
}

func TestBotDriverStopFencesLeasedProxyAndDiscardedResult(t *testing.T) {
	f := newBotFixture(t)
	f.msg(f.pm, "first", "start model", "chat", "user", false, true, false)
	entered := make(chan struct{})
	stopped := make(chan int, 1)
	opt := f.options(scriptedBot(func(ctx context.Context, _ provider.Request, _ func(provider.Delta)) (provider.Response, error) {
		close(entered)
		<-ctx.Done()
		return botText("late upstream result"), nil
	}), scriptedBotTools{})
	useTestDriver(t, f, &opt, func(ctx context.Context, _ TurnInput, _ ToolCatalog, tools ToolExecutor) TurnResult {
		response := tools.ProxyModel(ctx, "/v1/chat/completions", []byte(`{"model":"test","messages":[{"role":"user","content":"answer"}]}`))
		stopped <- response.Status
		return TurnResult{TailText: "late driver result"}
	})
	s := New(opt)
	ctx, cancel := context.WithCancel(f.ctx)
	s.Start(ctx)
	defer func() { cancel(); s.Wait() }()
	recvBot(t, entered)
	turn := f.latest(f.p.ID)
	router := &botchat.Router{Log: f.log, Now: f.now}
	if _, err := router.PostUser(f.ctx, f.pm.ID, botchat.UserMessage{
		ClientMessageID: "stop", Body: "stop now", Kind: botchat.KindStop, ExpectedTurnNo: turn.TurnNo,
	}); err != nil {
		t.Fatal(err)
	}
	if status := recvBot(t, stopped); status != 409 {
		t.Fatalf("late upstream response escaped proxy fence: HTTP %d", status)
	}
	cancel()
	s.Wait()
	msgs, err := f.st.ConversationMessagesAfter(f.ctx, f.pm.ID, 0, 0)
	if err != nil || len(msgs) != 2 || f.latest(f.p.ID).State != "stopped" || f.receipt("first").ProcessedAt != 0 {
		t.Fatalf("cancellation published or completed stale input: %+v %v", msgs, err)
	}
}

type askContractTools struct{ scriptedBotTools }

func (a askContractTools) Specs(ctx context.Context, b store.Bot, mode botchat.TurnMode) ([]provider.ToolSpec, error) {
	specs, err := a.scriptedBotTools.Specs(ctx, b, mode)
	return append(specs, provider.ToolSpec{Name: "ask"}), err
}

func TestBotDriverExecutorOwnsToolLimits(t *testing.T) {
	f := newBotFixture(t)
	f.msg(f.pm, "first", "check budgets", "chat", "user", false, true, false)
	var effects int
	opt := f.options(scriptedBot(func(context.Context, provider.Request, func(provider.Delta)) (provider.Response, error) {
		t.Fatal("tool-only driver called model")
		return provider.Response{}, nil
	}), askContractTools{scriptedBotTools{call: func(context.Context, *store.Writer, BotTurnContext, BotStepKey, provider.ToolCall) (BotToolOutcome, error) {
		effects++
		return BotToolOutcome{Content: "executed"}, nil
	}}})
	opt.Bot.Permissions = func(ctx context.Context, b store.Bot) (botchat.BotPerms, error) {
		p, err := testBotPerms(ctx, b)
		p.Tools = append(p.Tools, "ask")
		return p, err
	}
	useTestDriver(t, f, &opt, func(ctx context.Context, _ TurnInput, catalog ToolCatalog, tools ToolExecutor) TurnResult {
		specs := catalog.Specs()
		if len(specs) == 0 {
			t.Fatal("empty catalog")
		}
		specs[0].Name = "unauthorized"
		check := func(name, args string, text, rejected bool) {
			t.Helper()
			out, err := tools.Execute(ctx, TurnToolBatch{Calls: botCall(name, args).Message.ToolCalls(), HasText: text})
			if err != nil || len(out) != 1 || out[0].IsError != rejected {
				t.Fatalf("tool %q got %+v %v; want rejected=%v", name, out, err, rejected)
			}
		}
		check("unauthorized", `{}`, false, true)
		check("stay_silent", `{}`, true, true)
		for i := range 2 {
			check("ask", fmt.Sprintf(`{"to":"user","question":"question %d","deadline":%d,"wait":false,"on_expire":"close"}`, i, f.now().Add(time.Minute).UnixMilli()), false, i == 1)
		}
		for i := range maxSameCall + 1 {
			check("memory_search", `{ "query" : "same" }`, false, i >= maxSameCall)
		}
		for i := maxSameCall + 5; i < MaxSteps; i++ {
			check("memory_search", fmt.Sprintf(`{"query":"call-%d"}`, i), false, false)
		}
		if _, err := tools.Execute(ctx, TurnToolBatch{Calls: botCall("memory_search", `{"query":"51"}`).Message.ToolCalls()}); !errors.Is(err, errBotToolBudget) {
			t.Fatalf("51st call was not blocked: %v", err)
		}
		return TurnResult{} // claiming success cannot hide the executor failure
	})
	if !f.next(opt, f.p.ID) || effects != MaxSteps-4 || f.latest(f.p.ID).Reason != "tool_limit" || f.receipt("first").ProcessedAt != 0 {
		t.Fatalf("budget failure was not authoritative: effects=%d turn=%+v", effects, f.latest(f.p.ID))
	}
}

func TestBotDriverModelAndToolBudgetsAreIndependent(t *testing.T) {
	for _, modelFirst := range []bool{true, false} {
		t.Run(fmt.Sprintf("models-first=%v", modelFirst), func(t *testing.T) {
			f := newBotFixture(t)
			f.msg(f.pm, "first", "check separate budgets", "chat", "user", false, true, false)
			var calls, effects int
			opt := f.options(scriptedBot(func(context.Context, provider.Request, func(provider.Delta)) (provider.Response, error) {
				calls++
				return botText("model result"), nil
			}), scriptedBotTools{call: func(context.Context, *store.Writer, BotTurnContext, BotStepKey, provider.ToolCall) (BotToolOutcome, error) {
				effects++
				return BotToolOutcome{Content: "tool result"}, nil
			}})
			useTestDriver(t, f, &opt, func(ctx context.Context, _ TurnInput, _ ToolCatalog, tools ToolExecutor) TurnResult {
				model := func() {
					for i := range MaxSteps {
						out := tools.ProxyModel(ctx, "/v1/responses", []byte(`{"input":"model call"}`))
						if out.Status != 200 {
							t.Fatalf("model call %d after %d tools: %+v", i+1, effects, out)
						}
					}
				}
				tool := func() {
					for i := range MaxSteps {
						out, err := tools.Execute(ctx, TurnToolBatch{Calls: botCall("memory_search", fmt.Sprintf(`{"query":"call-%d"}`, i)).Message.ToolCalls()})
						if err != nil || len(out) != 1 || out[0].IsError || out[0].Content != "tool result" {
							t.Fatalf("tool call %d after %d models: %+v %v", i+1, calls, out, err)
						}
					}
				}
				if modelFirst {
					model()
					tool()
				} else {
					tool()
					model()
				}
				return TurnResult{}
			})
			if !f.next(opt, f.p.ID) || calls != MaxSteps || effects != MaxSteps || f.receipt("first").ProcessedAt == 0 {
				t.Fatalf("independent budgets: models=%d tools=%d turn=%+v", calls, effects, f.latest(f.p.ID))
			}
		})
	}
}

func TestBotDriverUsesOnlyCheckpointedCollaborationSummary(t *testing.T) {
	summary := store.InboxItem{ID: "anchor", Seq: 10, Ref: "anchor", CollaborationID: "room", Authority: "data", Actor: "system", Intent: "collaboration_queue", Priority: "interrupt", Body: "one coalesced summary", ExpiresAt: 20, Supersedes: "prior", MergeKey: "key"}
	queue := &CollaborationQueueSnapshot{Total: 4, Pending: []store.InboxItem{{ID: "queued", Summary: "one pending"}}, Expired: []string{"expired"}, Superseded: []string{"old"}, Dropped: []string{"overflow"}}
	snapshot, err := json.Marshal(botSnapshot{CollaborationInboxItem: &summary, Environment: &EnvironmentSnapshot{Revision: 12, CollaborationQueue: queue}})
	if err != nil {
		t.Fatal(err)
	}
	b := botWork{inputs: []botInput{{ID: "anchor", Seq: 10}, {ID: "another-wake", Seq: 12}}}
	if err := json.Unmarshal(snapshot, &b.snapshot); err != nil {
		t.Fatal(err)
	}
	// A later arrival in the live queue must not leak into the frozen turn.
	later := cloneEnvironment(*b.snapshot.Environment)
	later.CollaborationQueue.Pending = append(later.CollaborationQueue.Pending, store.InboxItem{ID: "later"})
	b.input.Inbox = makeDriverInbox(b)
	input := b.driverInput()
	if !reflect.DeepEqual(input.Environment.CollaborationQueue, queue) || reflect.DeepEqual(input.Environment.CollaborationQueue, later.CollaborationQueue) {
		t.Fatalf("frozen queue drift: %+v", input.Environment.CollaborationQueue)
	}
	input.Environment.CollaborationQueue.Pending[0].ID = "mutated"
	if b.snapshot.Environment.CollaborationQueue.Pending[0].ID != "queued" {
		t.Fatal("driver modified frozen queue metadata")
	}
	got := input.Inbox
	if !reflect.DeepEqual(got, []store.InboxItem{summary}) {
		t.Fatalf("wrong collaboration envelope: %+v", got)
	}
	got[0].Body = "mutated"
	if b.snapshot.CollaborationInboxItem.Body != summary.Body {
		t.Fatal("driver modified checkpointed summary")
	}
}
