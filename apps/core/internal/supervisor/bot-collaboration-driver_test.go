package supervisor

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

func TestCollaborationClaimAndFinishDriverParity(t *testing.T) {
	const tailText = "unrequested driver tail prose"
	const humanReply = "builtin compatibility reply"
	for _, external := range []bool{false, true} {
		t.Run(fmt.Sprintf("external=%v", external), func(t *testing.T) {
			f := newBotFixture(t)
			router := &botchat.Router{Log: f.log, Now: f.now}
			var room store.Collaboration
			var normal, urgent, expired string
			_, err := f.log.Write(f.ctx, func(w *store.Writer) error {
				var err error
				room, err = w.CreateCollaboration(f.q.ID, f.p.ID, "driver parity", f.now())
				if err != nil {
					return err
				}
				for _, in := range []struct {
					priority, label string
					ttl             int64
					id              *string
				}{
					{"normal", "keep normal summary", 0, &normal},
					{"low", "expired summary", 1, &expired},
					{"interrupt", "keep urgent summary", 0, &urgent},
				} {
					_, id, err := router.RunCollaborationTool(f.ctx, w, f.q, &botchat.CollaborationSendArgs{
						ID: room.ID, To: f.p.ID, Intent: "tell", Priority: in.priority,
						Body: "private peer body: " + in.label, Summary: in.label, TTLSeconds: in.ttl,
					}, true)
					if err != nil {
						return err
					}
					*in.id = id
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			f.clock.Add(time.Second.Milliseconds()) // eligible at, not just after, the expiry boundary
			f.msg(f.pm, "ordinary", "ordinary human instruction", "chat", "user", false, true, false)
			preview, err := f.st.CollaborationQueueFor(f.ctx, f.p.ID, room.ID, f.now())
			if err != nil {
				t.Fatal(err)
			}
			if preview.Total != 3 || len(preview.Pending) != 2 || preview.Pending[0].ID != urgent || preview.Pending[1].ID != normal || !slices.Equal(preview.Expired, []string{expired}) {
				t.Fatalf("wrong claim preview: %+v", preview)
			}
			for _, it := range preview.Pending {
				if it.Authority != "data" || it.Body != "" || it.Actor != f.q.ID {
					t.Fatalf("unsafe queue row: %+v", it)
				}
			}
			wantSummary := botchat.FormatCollaborationInbox(preview)
			denied := provider.ToolCall{ID: "denied", Name: "delegate", Args: json.RawMessage(`{}`)}
			allowed := provider.ToolCall{ID: "allowed", Name: "memory_search", Args: json.RawMessage(`{"query":"read"}`)}
			var calls, effects int
			stream, unsubscribe := f.log.Bus.Subscribe(256)
			defer unsubscribe()
			countDrafts := func() (n int) {
				for {
					select {
					case ev := <-stream:
						if ev.Type == event.BotMessageDelta {
							n++
						}
					default:
						return n
					}
				}
			}
			opt := f.options(scriptedBot(func(_ context.Context, req provider.Request, _ func(provider.Delta)) (provider.Response, error) {
				calls++
				switch calls {
				case 1:
					if external {
						t.Fatal("fake driver should use the executor directly")
					}
					var text string
					for _, m := range req.Messages {
						text += m.PlainText()
					}
					if strings.Count(text, botchat.RenderData("collaboration_queue", wantSummary)) != 1 || strings.Contains(text, "private peer body:") || strings.Contains(text, "ordinary human instruction") {
						t.Fatalf("builtin did not receive exactly the frozen data summary: %s", text)
					}
					return provider.Response{Message: provider.Message{Role: provider.RoleAssistant, Parts: []provider.Part{{ToolCall: &denied}, {ToolCall: &allowed}}}}, nil
				case 2:
					return botText(tailText), nil
				case 3:
					return botText(humanReply), nil
				default:
					t.Fatal("unexpected model round")
					return provider.Response{}, nil
				}
			}), scriptedBotTools{call: func(_ context.Context, _ *store.Writer, turn BotTurnContext, _ BotStepKey, call provider.ToolCall) (BotToolOutcome, error) {
				effects++
				if turn.Authorization.BotID != f.p.ID || turn.Authorization.ProjectID != "p" || turn.Authorization.Mode != botchat.ModeChat || call.Name != allowed.Name {
					t.Fatalf("wrong authority or disallowed tool reached adapter: %+v %s", turn, call.Name)
				}
				return BotToolOutcome{Content: "same effect", EffectRef: "committed-fixture-effect"}, nil
			}})
			var driverRuns int
			if external {
				useTestDriver(t, f, &opt, func(ctx context.Context, in TurnInput, catalog ToolCatalog, executor ToolExecutor) TurnResult {
					driverRuns++
					if driverRuns == 2 {
						if len(in.Inbox) != 1 || in.Inbox[0].ID != "ordinary" || in.Inbox[0].Authority != "instruction" || in.Environment.CollaborationQueue != nil {
							t.Fatalf("wrong following human turn: %+v", in.Inbox)
						}
						return TurnResult{TailText: humanReply}
					}
					if len(in.Inbox) != 1 || in.Inbox[0].Authority != "data" || in.Inbox[0].Actor != "system" || in.Inbox[0].Body != wantSummary || in.Inbox[0].CollaborationID != room.ID {
						t.Fatalf("wrong driver inbox: %+v", in.Inbox)
					}
					if in.Environment.CollaborationQueue == nil || !reflect.DeepEqual(*in.Environment.CollaborationQueue, CollaborationQueueSnapshot(preview)) {
						t.Fatalf("wrong driver queue: %+v", in.Environment.CollaborationQueue)
					}
					if slices.ContainsFunc(catalog.Specs(), func(s provider.ToolSpec) bool { return s.Name == denied.Name }) {
						t.Fatal("forbidden tool advertised")
					}
					out, err := executor.Execute(ctx, TurnToolBatch{Calls: []provider.ToolCall{denied, allowed}})
					if err != nil || len(out) != 2 || !out[0].IsError || out[1].IsError {
						t.Fatalf("tools: %+v %v", out, err)
					}
					return TurnResult{TailText: tailText}
				})
			}
			if !f.next(opt, f.p.ID) {
				t.Fatal("did not run collaboration")
			}
			turn := f.latest(f.p.ID)
			var snapshot botSnapshot
			if err := json.Unmarshal(turn.Snapshot, &snapshot); err != nil {
				t.Fatal(err)
			}
			drafts := countDrafts()
			if turn.State != "done" || !turn.IsAuto || snapshot.Collaboration != room.ID || snapshot.CollaborationInboxItem == nil || snapshot.CollaborationInboxItem.Body != wantSummary || snapshot.CollaborationInboxItem.Authority != "data" || f.receipt("ordinary").ProcessedAt != 0 || drafts != 0 {
				t.Fatalf("incorrect collaboration finish, ordinary input consumption or draft: %+v, %d drafts", turn, drafts)
			}
			var inputs []botInput
			if err := json.Unmarshal(turn.Inputs, &inputs); err != nil {
				t.Fatal(err)
			}
			if len(inputs) == 0 {
				t.Fatal("claim had no inputs")
			}
			for i, item := range inputs {
				if item.Authority != "data" || i > 0 && item.Seq <= inputs[i-1].Seq || f.receipt(item.ID).ProcessedAt == 0 {
					t.Fatalf("wake order, authority or receipt: %+v", inputs)
				}
			}
			var finished bool
			if err := f.st.DB().QueryRowContext(f.ctx, `SELECT finished_at IS NOT NULL FROM bot_collaboration_turns WHERE id=?`, store.CollaborationTurnKey(f.pm.ID, turn.TurnNo)).Scan(&finished); err != nil || !finished {
				t.Fatalf("G claim not finished: %v %v", finished, err)
			}
			room, err = f.st.Collaboration(f.ctx, room.ID)
			if err != nil || room.Rounds != 1 || room.NoProgress != 0 || effects != 1 {
				t.Fatalf("wrong effect or progress: %+v effects=%d err=%v", room, effects, err)
			}
			for i, want := range []struct{ tool, result, effect string }{{"delegate", "tool_not_allowed", ""}, {"memory_search", "same effect", "committed-fixture-effect"}} {
				step, err := f.st.BotTurnStep(f.ctx, f.pm.ID, turn.TurnNo, i)
				if err != nil || step.Tool != want.tool || !strings.Contains(step.Result, want.result) || step.EffectRef != want.effect {
					t.Fatalf("step %d: %+v %v", i, step, err)
				}
			}
			if !f.next(opt, f.p.ID) || f.next(opt, f.p.ID) || f.receipt("ordinary").ProcessedAt == 0 {
				t.Fatal("human turn did not finish exactly once")
			}
			messages, err := f.st.ConversationMessagesAfter(f.ctx, f.pm.ID, 0, 0)
			if err != nil {
				t.Fatal(err)
			}
			var replies []string
			for _, m := range messages {
				if strings.Contains(m.Content, tailText) {
					t.Fatal("private turn tail prose was published")
				}
				if m.Content == humanReply {
					replies = append(replies, m.Content)
				}
			}
			drafts = countDrafts()
			if external && (len(replies) != 0 || drafts != 0 || driverRuns != 2) || !external && (len(replies) != 1 || drafts != 1 || calls != 3) {
				t.Fatalf("normal reply compatibility changed: replies=%v drafts=%d driverRuns=%d modelCalls=%d", replies, drafts, driverRuns, calls)
			}
		})
	}
}
