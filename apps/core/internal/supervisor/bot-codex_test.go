package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/acp"
	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/botdriver"
	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

type codexTestGuest func(context.Context, *acp.Conn, botdriver.Prompt) (any, error)

func (g codexTestGuest) Run(ctx context.Context, use func(io.ReadWriter) error) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	host, guest := net.Pipe()
	defer host.Close()
	defer guest.Close()
	stop := context.AfterFunc(ctx, func() { _ = guest.Close() })
	defer stop()
	ready := make(chan *acp.Conn, 1)
	c := acp.NewRequestConn(guest, guest, func(_ context.Context, method string, raw json.RawMessage) (any, error) {
		var p botdriver.Prompt
		if method != botdriver.MethodPrompt || json.Unmarshal(raw, &p) != nil || p.Profile != botdriver.Codex(p.Profile.Role) {
			return nil, errors.New("wrong Codex prompt")
		}
		return g(ctx, <-ready, p)
	})
	ready <- c
	return use(host)
}

func codexProbe(g codexTestGuest) scriptedTurnDriver {
	d := CodexDriver{Guest: func(string) botdriver.Guest { return g }}
	return func(ctx context.Context, in TurnInput, catalog ToolCatalog, executor ToolExecutor) TurnResult {
		return d.run(ctx, in, catalog, executor, botdriver.Probe)
	}
}

func testTurnExecutor(t *testing.T, s *Supervisor, b botWork) *turnExecutor {
	t.Helper()
	ctx, cancel := context.WithCancelCause(t.Context())
	t.Cleanup(func() { cancel(nil) })
	s.active[b.bot.ID] = &activity{}
	return &turnExecutor{s: s, work: b, ctx: ctx, cancel: cancel, seen: make(map[string]int), admitted: make(map[int]bool)}
}

func registerCodexProbe(t *testing.T, f *botFixture, opt *Options, driver scriptedTurnDriver) {
	t.Helper()
	if _, err := f.st.DB().ExecContext(f.ctx, `UPDATE bots SET driver=? WHERE id=?`, botdriver.DriverCodex, f.p.ID); err != nil {
		t.Fatal(err)
	}
	opt.Bot.Drivers = map[string]TurnDriver{botdriver.DriverCodex: driver}
}

func codexModelRequest(ctx context.Context, c *acp.Conn, path, body string) (botdriver.ModelReply, error) {
	var out botdriver.ModelReply
	err := c.Call(ctx, botdriver.MethodModel, botdriver.ModelRequest{Path: path, Body: []byte(body)}, &out)
	return out, err
}

func TestCodexUnqualifiedDoesNotLaunchGuest(t *testing.T) {
	for _, role := range []botchat.Role{botchat.RoleSupervisor, botchat.RoleLead} {
		if botdriver.Codex(string(role)).IsQualified() {
			continue // the gate is exercised only with unqualified profiles
		}
		d := CodexDriver{Guest: func(string) botdriver.Guest {
			t.Fatal("unqualified Codex reached the Guest factory")
			return nil
		}}
		if got := d.RunTurn(t.Context(), TurnInput{Role: role}, ToolCatalog{}, nil); !errors.Is(got.Err, botdriver.ErrNotQualified) {
			t.Fatalf("%s: got %v, want unqualified", role, got.Err)
		}
	}
}

func TestCodexTailProseDoesNotEnterConversation(t *testing.T) {
	f := newBotFixture(t)
	f.msg(f.pm, "codex-inbox", "go", "chat", "user", false, true, false)
	const tail = "private Codex trailing prose"
	const first = `{"input":"go","tools":[{"type":"namespace","name":"mcp__sous","tools":[{"type":"function","name":"memory_search","parameters":{"type":"object"}}]},{"type":"web_search"}]}`
	calls := 0
	opt := f.options(scriptedBot(func(_ context.Context, req provider.Request, _ func(provider.Delta)) (provider.Response, error) {
		calls++
		if calls == 1 {
			if len(req.Tools) != 1 || req.Tools[0].Name != "mcp__sous__memory_search" {
				return provider.Response{}, fmt.Errorf("wrong relay catalog: %+v", req.Tools)
			}
			return botCall("mcp__sous__memory_search", `{"query":"codex"}`), nil
		}
		return botText(tail), nil
	}), scriptedBotTools{call: func(context.Context, *store.Writer, BotTurnContext, BotStepKey, provider.ToolCall) (BotToolOutcome, error) {
		return BotToolOutcome{Content: "checked tool receipt"}, nil
	}})
	registerCodexProbe(t, f, &opt, codexProbe(func(ctx context.Context, c *acp.Conn, p botdriver.Prompt) (any, error) {
		if !strings.Contains(string(p.Turn.Inbox), `"id":"codex-inbox"`) || !strings.Contains(string(p.Turn.Inbox), `"authority":"instruction"`) {
			return nil, fmt.Errorf("wrong current inbox: %s", p.Turn.Inbox)
		}
		got, err := codexModelRequest(ctx, c, "/v1/responses", first)
		if err != nil || got.Status != 200 || !strings.Contains(string(got.Body), `"namespace":"mcp__sous"`) {
			return nil, fmt.Errorf("scoped model response: %s (%v)", got.Body, err)
		}
		var tool botdriver.ToolReply
		if err := c.Call(ctx, botdriver.MethodTool, botdriver.ToolRequest{Name: "memory_search", Args: json.RawMessage(`{"query":"codex"}`)}, &tool); err != nil || tool.IsError || tool.Content != "checked tool receipt" {
			return nil, fmt.Errorf("tool receipt: %+v (%v)", tool, err)
		}
		got, err = codexModelRequest(ctx, c, "/v1/responses", `{"input":"done?","stream":true}`)
		if err != nil || got.Status != 200 || !strings.Contains(string(got.Body), tail) {
			return nil, fmt.Errorf("missing model tail: %s (%v)", got.Body, err)
		}
		_ = c.Notify("session/update", map[string]string{"text": tail})
		return map[string]string{"stop_reason": "end_turn", "text": tail}, nil
	}))
	if !f.next(opt, f.p.ID) || f.latest(f.p.ID).State != "done" || calls != 2 {
		t.Fatalf("Codex turn: %+v; model calls %d", f.latest(f.p.ID), calls)
	}
	msgs, err := f.st.ConversationMessagesAfter(f.ctx, f.pm.ID, 0, 0)
	if err != nil || len(msgs) != 1 || msgs[0].ID != "codex-inbox" {
		t.Fatalf("Codex prose entered chat: %+v (%v)", msgs, err)
	}
}

func TestCodexProxyRejectsExpiredLease(t *testing.T) {
	f := newBotFixture(t)
	f.msg(f.pm, "expired", "go", "chat", "user", false, true, false)
	calls := 0
	opt := f.options(scriptedBot(func(context.Context, provider.Request, func(provider.Delta)) (provider.Response, error) {
		calls++
		return botText("must not reach provider"), nil
	}), scriptedBotTools{})
	driver := codexProbe(func(ctx context.Context, c *acp.Conn, _ botdriver.Prompt) (any, error) {
		for _, path := range []string{"/v1/models", "/v1/responses"} {
			got, err := codexModelRequest(ctx, c, path, `{"input":"go"}`)
			if err != nil || got.Status != http.StatusConflict || !strings.Contains(string(got.Body), "turn_closed") {
				return nil, fmt.Errorf("expired lease: %+v (%v)", got, err)
			}
		}
		return botdriver.Result{StopReason: "end_turn"}, nil
	})
	registerCodexProbe(t, f, &opt, driver)
	s, b := claimCodexFixture(t, f, opt)
	e := testTurnExecutor(t, s, b)
	if err := s.endBotTurn(f.ctx, b, "blocked", "authority_changed", "", 0); err != nil {
		t.Fatal(err)
	}
	if got := driver.RunTurn(e.ctx, b.driverInput(), ToolCatalog{}, e); got.Err != nil || !errors.Is(e.failure, errBotStale) {
		t.Fatalf("stale lease: %+v (%v)", got, e.failure)
	}
	if _, err := f.st.BotTurnStep(f.ctx, b.conv.ID, b.turn.TurnNo, store.BotModelOrdinal); !errors.Is(err, store.ErrNotFound) || calls != 0 || len(proxyUsage(t, f)) != 0 {
		t.Fatalf("expired lease spent quota: step %v, calls %d", err, calls)
	}
}

func TestCodexProxyDiscardsLateResultAtDurableFence(t *testing.T) {
	f := newBotFixture(t)
	f.msg(f.pm, "late", "go", "chat", "user", false, true, false)
	const late = "late provider body must not reach Guest"
	var s *Supervisor
	var b botWork
	opt := f.options(scriptedBot(func(ctx context.Context, _ provider.Request, emit func(provider.Delta)) (provider.Response, error) {
		// The model has already started. Commit the fence before it returns,
		// without notifying the in-memory turn listener of the cancellation.
		if err := s.endBotTurn(ctx, b, "blocked", "authority_changed", "", 0); err != nil {
			return provider.Response{}, err
		}
		resp := botText(late)
		resp.Usage.OutputTokens = 7
		return resp, nil
	}), scriptedBotTools{})
	driver := codexProbe(func(ctx context.Context, c *acp.Conn, _ botdriver.Prompt) (any, error) {
		got, err := codexModelRequest(ctx, c, "/v1/responses", `{"input":"go","stream":true}`)
		if err != nil || got.Status != http.StatusConflict || strings.Contains(string(got.Body), late) || !strings.Contains(string(got.Body), "turn_closed") {
			return nil, fmt.Errorf("late result leaked: %+v (%v)", got, err)
		}
		return botdriver.Result{StopReason: "end_turn"}, nil
	})
	registerCodexProbe(t, f, &opt, driver)
	s, b = claimCodexFixture(t, f, opt)
	e := testTurnExecutor(t, s, b)
	if got := driver.RunTurn(e.ctx, b.driverInput(), ToolCatalog{}, e); got.Err != nil || !errors.Is(e.failure, errBotStale) || e.ctx.Err() != nil {
		t.Fatalf("late result was not rejected by the durable fence: %+v, %v", got, e.failure)
	}
	if usage := proxyUsage(t, f); len(usage) != 1 || usage[0].OutputTokens != 7 || f.receipt("late").ProcessedAt != 0 {
		t.Fatalf("late result must still be metered without processing the inbox: %+v", usage)
	}
}

func TestCodexRefusedCallDoesNotReenterHub(t *testing.T) {
	f := newBotFixture(t)
	f.msg(f.pm, "refusal", "go", "chat", "user", false, true, false)
	checks, effects := 0, 0
	opt := f.options(scriptedBot(func(context.Context, provider.Request, func(provider.Delta)) (provider.Response, error) {
		return botText("unused"), nil
	}), scriptedBotTools{
		check: func(_ context.Context, _ *store.Writer, _ BotTurnContext, call provider.ToolCall) error {
			checks++
			if botArgsHash(call.Args) == botArgsHash([]byte(`{"query":"denied"}`)) && checks == 1 {
				return botchat.ErrDenied
			}
			// The underlying precondition could change. A retry must not get
			// another chance just because the writer would now allow the call.
			return nil
		},
		call: func(context.Context, *store.Writer, BotTurnContext, BotStepKey, provider.ToolCall) (BotToolOutcome, error) {
			effects++
			return BotToolOutcome{Content: "accepted", EffectRef: "different-call"}, nil
		},
	})
	registerCodexProbe(t, f, &opt, codexProbe(func(ctx context.Context, c *acp.Conn, _ botdriver.Prompt) (any, error) {
		for i, args := range []string{`{"query":"denied"}`, `{"query":"\u0064enied"}`, `{"query":"different"}`} {
			got, err := callCodexMemoryTool(ctx, c, args)
			if err != nil || got.IsError != (i < 2) || i == 1 && !strings.Contains(got.Content, "already refused") {
				return nil, fmt.Errorf("tool attempt %d: %+v (%v)", i+1, got, err)
			}
		}
		return botdriver.Result{StopReason: "end_turn"}, nil
	}))
	if !f.next(opt, f.p.ID) {
		t.Fatal("Codex turn did not run")
	}
	turn := f.latest(f.p.ID)
	first, e0 := f.st.BotTurnStep(f.ctx, f.pm.ID, turn.TurnNo, 0)
	next, e1 := f.st.BotTurnStep(f.ctx, f.pm.ID, turn.TurnNo, 1)
	_, e2 := f.st.BotTurnStep(f.ctx, f.pm.ID, turn.TurnNo, 2)
	if turn.State != "done" || checks != 2 || effects != 1 || e0 != nil || first.State != "rejected" || first.EffectRef != "" || e1 != nil || next.State != "committed" || next.EffectRef != "different-call" || !errors.Is(e2, store.ErrNotFound) {
		t.Fatalf("refusal fence: turn=%+v checks=%d effects=%d steps=%+v/%+v errors=%v/%v/%v", turn, checks, effects, first, next, e0, e1, e2)
	}
}

func TestCodexCommittedEffectSurvivesLostReceiptAndReopen(t *testing.T) {
	f := &botFixture{t: t, ctx: t.Context()}
	f.clock.Store(time.Now().UnixMilli())
	path := filepath.Join(t.TempDir(), "hub.sqlite")
	f.open(path)
	f.seed()
	f.msg(f.pm, "resume-once", "go", "chat", "user", false, true, false)
	const args = `{"query":"one-effect"}`
	effects := 0
	opt := f.options(scriptedBot(func(context.Context, provider.Request, func(provider.Delta)) (provider.Response, error) {
		return botText("unused"), nil
	}), scriptedBotTools{call: func(_ context.Context, w *store.Writer, _ BotTurnContext, _ BotStepKey, _ provider.ToolCall) (BotToolOutcome, error) {
		effects++
		return BotToolOutcome{Content: "persisted receipt", EffectRef: "once"}, w.Enqueue("fixture", "once", nil)
	}})
	attempt, interrupt := context.WithCancel(f.ctx)
	defer interrupt()
	guest := codexProbe(func(ctx context.Context, c *acp.Conn, _ botdriver.Prompt) (any, error) {
		got, err := callCodexMemoryTool(ctx, c, args)
		if err != nil || got.IsError || got.Content != "persisted receipt" {
			return nil, errors.New("did not receive stored MCP result")
		}
		return botdriver.Result{StopReason: "end_turn"}, nil
	})
	registerCodexProbe(t, f, &opt, func(ctx context.Context, in TurnInput, catalog ToolCatalog, executor ToolExecutor) TurnResult {
		return guest.RunTurn(ctx, in, catalog, loseCodexReceipt{executor, interrupt})
	})
	if err := durableBotRun(attempt, opt, f.p.ID); !errors.Is(err, context.Canceled) {
		t.Fatalf("did not interrupt after the tool commit: %v", err)
	}
	turn := f.latest(f.p.ID)
	step, err := f.st.BotTurnStep(f.ctx, f.pm.ID, turn.TurnNo, 0)
	if err != nil || step.State != "committed" || step.EffectRef != "once" || effects != 1 || f.receipt("resume-once").ProcessedAt != 0 {
		t.Fatalf("interrupted window: effects=%d step=%+v (%v)", effects, step, err)
	}
	if err := f.st.Close(); err != nil {
		t.Fatal(err)
	}
	f.open(path)
	if err := f.log.EnableBotChat(f.ctx); err != nil {
		t.Fatal(err)
	}
	f.load()
	opt.Log = f.log
	opt.Bot.Drivers[botdriver.DriverCodex] = scriptedTurnDriver(func(ctx context.Context, in TurnInput, catalog ToolCatalog, executor ToolExecutor) TurnResult {
		if !in.Checkpoint.Resumed || in.Checkpoint.TurnNo != turn.TurnNo || len(in.Inbox) != 1 || in.Inbox[0].ID != "resume-once" {
			return TurnResult{Err: errors.New("recovery did not use the same Hub claim")}
		}
		return guest.RunTurn(ctx, in, catalog, executor)
	})
	if !f.next(opt, f.p.ID) || f.latest(f.p.ID).State != "done" || f.next(opt, f.p.ID) || effects != 1 || f.receipt("resume-once").ProcessedAt == 0 {
		t.Fatalf("reopened Hub did not finish once: turn=%+v, effects=%d", f.latest(f.p.ID), effects)
	}
	after, err := f.st.BotTurnStep(f.ctx, f.pm.ID, turn.TurnNo, 0)
	if err != nil || after.Result != step.Result || after.EffectRef != step.EffectRef {
		t.Fatalf("recovery changed the ledger receipt: %+v (%v)", after, err)
	}
	var intents int
	if err := f.st.DB().QueryRowContext(f.ctx, `SELECT count(*) FROM effects WHERE kind='fixture' AND key='once'`).Scan(&intents); err != nil || intents != 1 {
		t.Fatalf("durable effect intents = %d (%v)", intents, err)
	}
}

type loseCodexReceipt struct {
	ToolExecutor
	interrupt context.CancelFunc
}

func (e loseCodexReceipt) Execute(ctx context.Context, batch TurnToolBatch) ([]TurnToolResult, error) {
	if _, err := e.ToolExecutor.Execute(ctx, batch); err != nil {
		return nil, err
	}
	e.interrupt() // the writer committed, but the Guest never gets the result
	return nil, context.Canceled
}

func callCodexMemoryTool(ctx context.Context, c *acp.Conn, args string) (botdriver.ToolReply, error) {
	var out botdriver.ToolReply
	err := c.Call(ctx, botdriver.MethodTool, botdriver.ToolRequest{Name: "memory_search", Args: json.RawMessage(args)}, &out)
	return out, err
}

func claimCodexFixture(t *testing.T, f *botFixture, opt Options) (*Supervisor, botWork) {
	t.Helper()
	s := New(opt)
	bot, err := f.st.Bot(f.ctx, f.p.ID)
	if err != nil {
		t.Fatal(err)
	}
	b, _, err := s.claimBotWork(f.ctx, bot, store.BotTurn{})
	if err != nil || b.turn.TurnNo == 0 {
		t.Fatalf("claim: %+v (%v)", b.turn, err)
	}
	return s, b
}
