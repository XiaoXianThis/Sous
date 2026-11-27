package supervisor

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

func TestBotResponsesDelegatePreservesReviewFieldOmission(t *testing.T) {
	f := newBotFixture(t)
	f.msg(f.pm, "delegate-omission", "implement CLI", "chat", "user", false, true, false)
	dev := fmt.Sprintf(`{"helper":"codex","authorization_id":"grant","title":"Implement CLI","brief":"Implement main.go","scope":{"objects":[{"type":"project","id":"p"}],"operations":["execute"],"paths":["main.go"]},"deadline":%d,"kind":"dev","acceptance":"go test ./... passes"}`, f.now().Add(time.Minute).UnixMilli())
	devWithReviewID := strings.TrimSuffix(dev, "}") + `,"review_task_id":"source-task"}`
	review := strings.Replace(devWithReviewID, `"kind":"dev"`, `"kind":"review"`, 1)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Tools []struct {
				Name, Description string
				Strict            *bool
				Parameters        struct {
					Required   []string
					Properties map[string]struct{ Description string }
				}
			}
			Input []struct {
				Type, Output string
				CallID       string `json:"call_id"`
			}
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		var foundDelegate, foundTime bool
		for _, tool := range req.Tools {
			switch tool.Name {
			case "delegate":
				foundDelegate = true
				if tool.Strict == nil || *tool.Strict || slices.Contains(tool.Parameters.Required, "review_task_id") ||
					!strings.Contains(tool.Description, "完全省略 review_task_id") ||
					!strings.Contains(tool.Parameters.Properties["review_task_id"].Description, "必须完全省略此字段") {
					t.Error("delegate declaration does not preserve and explain review_task_id omission")
				}
			case "current_time":
				foundTime = true
				if tool.Strict != nil {
					t.Error("strict setting leaked to another tool")
				}
			}
		}
		if !foundDelegate || !foundTime {
			t.Error("expected delegate and current_time on the wire")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		call := func(id, args string) {
			fmt.Fprintf(w, "data: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"function_call\",\"call_id\":%q,\"name\":\"delegate\",\"arguments\":%q}}\n\n", id, args)
		}
		switch requests.Add(1) {
		case 1:
			call("bad-dev", devWithReviewID)
		case 2:
			last := req.Input[len(req.Input)-1]
			if last.Type != "function_call_output" || last.CallID != "bad-dev" ||
				!strings.Contains(last.Output, "invalid_arguments at /review_task_id: Omit this field unless kind is review.") {
				t.Error("first call did not receive a field-specific pre-effect refusal")
			}
			call("corrected-dev", dev)
			call("valid-review", review)
		case 3:
			fmt.Fprint(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"accepted\"}\n\n")
		default:
			t.Error("unexpected model request")
		}
		fmt.Fprint(w, "data: {\"type\":\"response.completed\"}\n\n")
	}))
	defer server.Close()
	model, err := provider.New(provider.Config{Kind: "openai-responses", BaseURL: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	var checked, executed []string
	tools := botDelegateFixtureTools{scriptedBotTools{
		check: func(_ context.Context, _ *store.Writer, _ BotTurnContext, c provider.ToolCall) error {
			checked = append(checked, c.ID)
			return nil
		},
		call: func(_ context.Context, _ *store.Writer, _ BotTurnContext, _ BotStepKey, c provider.ToolCall) (BotToolOutcome, error) {
			executed = append(executed, c.ID)
			return BotToolOutcome{Content: "accepted by fixture"}, nil
		},
	}}
	opt := f.options(model, tools)
	opt.Bot.Permissions = func(ctx context.Context, b store.Bot) (botchat.BotPerms, error) {
		p, err := testBotPerms(ctx, b)
		p.Tools = append(p.Tools, "delegate")
		return p, err
	}
	want := []string{"corrected-dev", "valid-review"}
	if !f.next(opt, f.p.ID) || requests.Load() != 3 || !slices.Equal(checked, want) || !slices.Equal(executed, want) {
		t.Fatalf("requests=%d, checked=%v, executed=%v", requests.Load(), checked, executed)
	}
	turn := f.latest(f.p.ID)
	bad, err := f.st.BotTurnStep(f.ctx, f.pm.ID, turn.TurnNo, 0)
	if err != nil || turn.State != "done" || bad.State != "rejected" || bad.EffectRef != "" ||
		!strings.Contains(bad.Result, `"source":"bot_parser"`) || !strings.Contains(bad.Result, `"rule":"review_kind"`) {
		t.Fatalf("expected parser rejection and successful correction: turn=%+v step=%+v (%v)", turn, bad, err)
	}
}

func TestBotParserArgumentStreakCountsRounds(t *testing.T) {
	for _, tc := range []struct {
		name                       string
		missingRound, modelFailure bool
	}{
		{name: "multiple refusals in one round"},
		{name: "missing tool resets streak", missingRound: true},
		{name: "ordinary model failure cannot replay refusals", modelFailure: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newBotFixture(t)
			f.msg(f.pm, "argument-streak", "answer the user", "chat", "user", false, true, false)
			var rounds int
			badTime := func(id string) provider.Part {
				return provider.Part{ToolCall: &provider.ToolCall{ID: id, Name: "current_time", Args: json.RawMessage(`{"private-key-marker":"private-value-marker"}`)}}
			}
			model := scriptedBot(func(context.Context, provider.Request, func(provider.Delta)) (provider.Response, error) {
				rounds++
				if tc.modelFailure && rounds == 2 {
					return provider.Response{}, &provider.APIError{Status: 400}
				}
				parts := []provider.Part{badTime(fmt.Sprint(rounds))}
				switch {
				case rounds == 1:
					parts = append(parts, badTime("same-round-2"), badTime("same-round-3"))
				case tc.missingRound && rounds == 2:
					parts = []provider.Part{{ToolCall: &provider.ToolCall{ID: "other", Name: "not_a_tool", Args: json.RawMessage(`{}`)}}}
				case tc.missingRound && rounds == 5:
					return provider.Response{Message: provider.Text(provider.RoleAssistant, "finished")}, nil
				}
				return provider.Response{Message: provider.Message{Role: provider.RoleAssistant, Parts: parts}}, nil
			})
			if !f.next(f.options(model, nil), f.p.ID) {
				t.Fatal("turn did not run")
			}
			turn := f.latest(f.p.ID)
			switch {
			case tc.modelFailure:
				failure, err := f.st.BotModelFailure(f.ctx, f.pm.ID, "argument-streak")
				if rounds != 2 || turn.Reason != "model_failed" || err != nil || failure == nil || failure.Retryable || failure.Reason != "" {
					t.Fatalf("ordinary failure replayed parser rejections: rounds=%d turn=%+v failure=%+v (%v)", rounds, turn, failure, err)
				}
			case tc.missingRound:
				if rounds != 5 || turn.State != "done" {
					t.Fatalf("absent tool did not reset the streak: rounds=%d turn=%+v", rounds, turn)
				}
			default:
				if rounds != 3 || turn.Reason != "tool_arguments" {
					t.Fatalf("batch was not counted as one round: rounds=%d turn=%+v", rounds, turn)
				}
			}
			step, err := f.st.BotTurnStep(f.ctx, f.pm.ID, turn.TurnNo, 0)
			if err != nil || step.State != "rejected" || strings.Contains(step.Result, "private-") || !strings.Contains(step.Result, `"rule":"properties"`) {
				t.Fatalf("parser diagnostics exposed undeclared keys or values: %+v (%v)", step, err)
			}
		})
	}
}

type responsesToolFixture struct{ scriptedBotTools }

func (responsesToolFixture) Specs(context.Context, store.Bot, botchat.TurnMode) ([]provider.ToolSpec, error) {
	return []provider.ToolSpec{{Name: "memory_search", Schema: json.RawMessage(`{"type":"object","required":["refs"],"properties":{"refs":{"type":"array","items":{"type":"string"},"uniqueItems":true}}}`)}}, nil
}

func TestBotResponsesReturnsToolArgumentErrorAndContinues(t *testing.T) {
	f := newBotFixture(t)
	f.msg(f.pm, "responses-input", "answer the user", "chat", "user", false, true, false)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input []struct {
				Type   string `json:"type"`
				CallID string `json:"call_id"`
				Output string `json:"output"`
			} `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		call := func(id, args string) {
			fmt.Fprintf(w, "data: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"function_call\",\"call_id\":%q,\"name\":\"memory_search\",\"arguments\":%q}}\n\n", id, args)
		}
		last := func(id, result string) {
			v := req.Input[len(req.Input)-1]
			if v.Type != "function_call_output" || v.CallID != id || !strings.Contains(v.Output, result) {
				t.Errorf("model did not receive matching tool result: %+v", v)
			}
		}
		switch requests.Add(1) {
		case 1:
			call("bad", `{"refs":["same","same"]}`)
		case 2:
			last("bad", "invalid_arguments at /refs: Array items must be unique")
			call("good", `{"refs":["one","two"]}`)
		case 3:
			last("good", "found")
			fmt.Fprint(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"answered\"}\n\n")
		default:
			t.Error("unexpected model request")
		}
		fmt.Fprint(w, "data: {\"type\":\"response.completed\"}\n\n")
	}))
	defer server.Close()
	model, err := provider.New(provider.Config{Kind: "openai-responses", BaseURL: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	var checked, executed int
	tools := responsesToolFixture{scriptedBotTools{
		check: func(_ context.Context, _ *store.Writer, _ BotTurnContext, c provider.ToolCall) error {
			checked++
			if c.ID != "good" || c.InvalidArguments() {
				t.Errorf("invalid call reached authority check: %+v", c)
			}
			return nil
		},
		call: func(_ context.Context, _ *store.Writer, _ BotTurnContext, _ BotStepKey, c provider.ToolCall) (BotToolOutcome, error) {
			executed++
			if c.ID != "good" {
				t.Errorf("invalid call reached execution: %+v", c)
			}
			return BotToolOutcome{Content: "found"}, nil
		},
	}}
	if !f.next(f.options(model, tools), f.p.ID) || requests.Load() != 3 || checked != 1 || executed != 1 {
		t.Fatalf("requests=%d checked=%d executed=%d", requests.Load(), checked, executed)
	}
	turn := f.latest(f.p.ID)
	bad, err := f.st.BotTurnStep(f.ctx, f.pm.ID, turn.TurnNo, 0)
	if err != nil || turn.State != "done" || bad.State != "rejected" || f.receipt("responses-input").Receipt.State != "replied" {
		t.Fatalf("did not finish after invalid tool arguments: turn=%+v step=%+v (%v)", turn, bad, err)
	}
	var result botResult
	if err := json.Unmarshal([]byte(bad.Result), &result); err != nil || !result.IsError || result.ArgumentRejection == nil ||
		result.ArgumentRejection.Source != "responses_schema" || result.ArgumentRejection.Rule != "uniqueItems" ||
		result.ArgumentRejection.Pointer != "/refs" || result.ArgumentRejection.Bytes != len(`{"refs":["same","same"]}`) ||
		strings.Contains(bad.Result, "same") || len(bad.ArgsHash) != 64 || bad.EffectRef != "" {
		t.Fatalf("invalid durable argument issue: %+v (%v)", bad, err)
	}
}
