package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/autowork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/hub"
	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

const refusalTestInput = "试着写一个 hello.txt 到项目中"

type botRefusalScript struct {
	tool   string
	args   func(string) any
	result chan provider.ToolResult
}

func (*botRefusalScript) Name() string { return "bot-refusal-e2e" }

func (s *botRefusalScript) Stream(_ context.Context, req provider.Request, _ func(provider.Delta)) (provider.Response, error) {
	ack := provider.Response{Message: provider.Text(provider.RoleAssistant, "已检查工具回执。")}
	if len(req.Messages) == 0 {
		return ack, nil
	}
	last := req.Messages[len(req.Messages)-1]
	for _, p := range last.Parts {
		if p.ToolResult != nil && p.ToolResult.CallID == "check-refusal" {
			s.result <- *p.ToolResult
			return ack, nil
		}
	}
	var id string
	for _, m := range slices.Backward(req.Messages) {
		if !strings.Contains(m.PlainText(), refusalTestInput) {
			continue
		}
		for _, p := range m.Parts {
			if _, label, ok := strings.Cut(p.Text, " · "); ok && strings.Contains(p.Text, "消息 #") {
				id, _, _ = strings.Cut(label, "<")
				id, _, _ = strings.Cut(id, " ")
			}
		}
		break
	}
	if id == "" {
		return ack, nil
	}
	if !slices.ContainsFunc(req.Tools, func(spec provider.ToolSpec) bool { return spec.Name == s.tool }) {
		return provider.Response{}, fmt.Errorf("missing %s adapter", s.tool)
	}
	raw, err := json.Marshal(s.args(id))
	return provider.Response{Message: provider.Message{Role: provider.RoleAssistant, Parts: []provider.Part{{
		ToolCall: &provider.ToolCall{ID: "check-refusal", Name: s.tool, Args: raw},
	}}}}, err
}

func checkDesktopToolResult(t *testing.T, f botE2EHub, script *botRefusalScript, c store.Conversation, code string) store.BotTurnStep {
	t.Helper()
	var result provider.ToolResult
	select {
	case result = <-script.result:
	case <-f.ctx.Done():
		turn, _ := f.Store.LatestBotTurn(context.Background(), c.BotID)
		t.Fatalf("no model receipt for %s; turn=%+v", script.tool, turn.BotTurnStartedPayload)
	}
	turn, err := f.Store.LatestBotTurn(f.ctx, c.BotID)
	if err != nil {
		t.Fatal(err)
	}
	step, err := f.Store.BotTurnStep(f.ctx, c.ID, turn.TurnNo, 0)
	if err != nil {
		t.Fatal(err)
	}
	var stored struct {
		Content string `json:"content"`
		IsError bool   `json:"error"`
	}
	if err := json.Unmarshal([]byte(step.Result), &stored); err != nil {
		t.Fatal(err)
	}
	if step.Tool != script.tool || stored.IsError != result.IsError || !strings.HasPrefix(result.Content, botchat.RenderData("tool:"+script.tool, stored.Content)) {
		t.Fatalf("step and model receipt disagree: %+v vs %+v", step, result)
	}
	if code == "" {
		if step.State != "committed" || step.EffectRef == "" || stored.IsError {
			t.Fatalf("expected committed effect, got %+v", step)
		}
	} else {
		first, _, _ := strings.Cut(stored.Content, "\n")
		if step.State != "rejected" || step.EffectRef != "" || !stored.IsError || first != "tool_denied: "+code {
			t.Fatalf("expected %s without effects, got %+v", code, step)
		}
	}
	return step
}

func TestDesktopBotDelegateRefusalE2E(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("workstation runner fixture uses POSIX sh")
	}
	t.Setenv("SOUS_BOT_AGENTS", "0")
	for _, tc := range []struct {
		name   string
		code   string
		change func(*botchat.DelegateArgs)
	}{
		{name: "valid_delegate"}, // positive control: the same post-binding instruction can delegate
		{code: "invalid_delegate_quote", change: func(a *botchat.DelegateArgs) { a.QuoteID = "not-the-user-message" }},
		{name: "redelegate", code: "helper_scope_too_broad", change: func(a *botchat.DelegateArgs) { a.Scope.Operations = append(a.Scope.Operations, botchat.OpDelegate) }},
		{name: "auto_merge", code: "helper_scope_too_broad", change: func(a *botchat.DelegateArgs) { a.Scope.Operations = append(a.Scope.Operations, botchat.OpAutoMerge) }},
		{code: "project_not_bound"},
		{code: "instruction_predates_binding"},
		{code: "invalid_authorization", change: func(a *botchat.DelegateArgs) { a.AuthorizationID = "not-current" }},
		{code: "execute_scope_required", change: func(a *botchat.DelegateArgs) { a.Scope.Operations = []botchat.Operation{botchat.OpDelegate} }},
		{code: "scope_conflict", change: func(a *botchat.DelegateArgs) { a.Scope.Objects[0].ID = "project-two" }},
		{code: "unknown_helper", change: func(a *botchat.DelegateArgs) { a.Helper = "not-a-helper" }},
		{code: "verification_required", change: func(a *botchat.DelegateArgs) { a.Helper = "lite" }},
		{code: "runtime_unavailable"},
	} {
		name := tc.name
		if name == "" {
			name = tc.code
		}
		t.Run(name, func(t *testing.T) {
			script := &botRefusalScript{tool: "delegate", result: make(chan provider.ToolResult, 1), args: func(id string) any {
				a := botchat.DelegateArgs{AuthorizationID: id, Title: "检查 hello.txt", Brief: refusalTestInput, Acceptance: "报告检查结果", Helper: "codex",
					Scope:    botchat.Scope{Objects: []botchat.ObjectRef{{Type: botchat.ObjectProject, ID: "project-one"}}, Operations: []botchat.Operation{botchat.OpExecute}},
					Deadline: time.Now().Add(time.Minute).UnixMilli()}
				if tc.change != nil {
					tc.change(&a)
				}
				return a
			}}
			project := botWorkGitFixture(t)
			f := newBotE2EHub(t, script, func(home string) *autowork.Config {
				cfg := botWorkFixture(t, home)
				if tc.code == "runtime_unavailable" {
					for _, key := range []string{"SOUS_SANDBOX_MSB", "SOUS_SANDBOX_FIRMWARE", "SOUS_SANDBOX_IMAGE_ARCHIVE"} {
						t.Setenv(key, "")
					}
					if err := os.Remove(filepath.Join(home, "auto-runtime", "image.tar")); err != nil {
						t.Fatal(err)
					}
				}
				return cfg
			}, func(ctx context.Context, h *hub.Hub) error {
				if tc.code == "project_not_bound" {
					return nil
				}
				if tc.code == "instruction_predates_binding" {
					bot, err := h.Store.BotForProject(ctx, "project-one")
					if err != nil {
						return err
					}
					c, err := h.Store.BotMainConversation(ctx, bot.ID)
					if err != nil {
						return err
					}
					router := botchat.Router{Log: h.Log}
					if _, err := router.PostUser(ctx, c.ID, botchat.UserMessage{ClientMessageID: "delegate-refusal", Body: refusalTestInput}); err != nil {
						return err
					}
				}
				return h.AutoWork.Bind(ctx, "project-one", project)
			})
			if tc.code != "instruction_predates_binding" {
				sup, err := f.Store.BotMainConversation(f.ctx, event.BotSupervisorID)
				if err != nil {
					t.Fatal(err)
				}
				var posted botchat.PostedMessage
				f.call("POST", "/api/v1/conversations/"+sup.ID+"/messages", `{"client_message_id":"delegate-refusal","to":"bot:`+f.lead.BotID+`","body":"`+refusalTestInput+`"}`, 202, &posted)
				if posted.ConversationID != f.lead.ID || posted.MarkerID == "" {
					t.Fatalf("expected routed lead instruction: %+v", posted)
				}
			}
			step := checkDesktopToolResult(t, f, script, f.lead, tc.code)
			want := 0
			if tc.code == "" {
				want = 1
			}
			jobs, err := f.AutoWork.List(f.ctx, "project-one", false)
			if err != nil || len(jobs) != want || want == 1 && jobs[0].ID != step.EffectRef {
				t.Fatalf("expected %d matching jobs: %v (%v)", want, jobs, err)
			}
			if want == 1 && !strings.Contains(step.Result, `"content":"任务（编号 `+step.EffectRef+`）已排队，等待调度。"`) {
				t.Fatalf("delegate did not acknowledge the persisted queued task: %s", step.Result)
			}
			var delegations int
			if err := f.Store.DB().QueryRowContext(f.ctx, `SELECT count(*) FROM bot_delegations`).Scan(&delegations); err != nil || delegations != want {
				t.Fatalf("expected %d delegations, got %d (%v)", want, delegations, err)
			}
		})
	}
}

func TestDesktopReplyToolDoesNotDuplicateTurnReply(t *testing.T) {
	const body = "这是 reply 工具的回复。"
	script := &botRefusalScript{tool: "reply", result: make(chan provider.ToolResult, 1), args: func(id string) any {
		return botchat.ReplyArgs{Ref: id, Body: body}
	}}
	f := newBotE2EHub(t, script, nil, nil)
	var posted botchat.PostedMessage
	f.call("POST", "/api/v1/conversations/"+f.lead.ID+"/messages", `{"client_message_id":"reply-once","body":"`+refusalTestInput+`"}`, 202, &posted)
	step := checkDesktopToolResult(t, f, script, f.lead, "")
	for {
		_, raw, err := f.ws.Read(f.ctx)
		if err != nil {
			t.Fatal(err)
		}
		var ev event.Event
		var state event.BotTurnStatePayload
		if json.Unmarshal(raw, &ev) == nil && ev.Type == event.BotTurnState && ev.Decode(&state) == nil &&
			state.ConversationID == f.lead.ID && state.State == "done" {
			break
		}
	}
	var n int
	if err := f.Store.DB().QueryRowContext(f.ctx, `SELECT count(*) FROM messages WHERE bot_reply_id=?`, posted.MessageID).Scan(&n); err != nil || n != 1 {
		t.Fatalf("expected exactly one persisted reply, got %d (%v)", n, err)
	}
	msg, err := f.Store.ResolveMessage(f.ctx, f.lead.ID, step.EffectRef)
	if err != nil || msg.Content != body || msg.ReplyToID != posted.MessageID {
		t.Fatalf("wrong reply persisted: %+v (%v)", msg, err)
	}
}

func TestDesktopBatchReplyDeduplicatesByInput(t *testing.T) {
	const hold, explicit, final = "hold the first turn", "explicit reply", "redundant final text"
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	script := deepScript(func(ctx context.Context, req provider.Request) (provider.Response, error) {
		body, id, _ := deepInput(req)
		if body == hold {
			entered <- struct{}{}
			select {
			case <-release:
				return deepText(hold)
			case <-ctx.Done():
				return provider.Response{}, ctx.Err()
			}
		}
		if _, ok := deepResult(req, "reply"); ok {
			return deepText(final)
		}
		return deepTool("reply", botchat.ReplyArgs{Ref: id, Body: explicit})
	})
	f := newBotE2EHub(t, script, nil, nil)
	deepPost(t, f, f.lead, "hold", hold)
	deepReceive(t, entered, "first provider request in flight")
	var posts []botchat.PostedMessage
	for i := 1; i <= 3; i++ {
		key := fmt.Sprintf("mixed-reply-%d", i)
		posts = append(posts, deepPost(t, f, f.lead, key, key))
	}
	close(release)
	deepWait(t, "all batched inputs processed", func() bool {
		var n int
		return f.Store.DB().QueryRowContext(f.ctx, `SELECT count(*) FROM bot_inbox WHERE recipient=? AND processed_at>0 AND message_id IN (?,?,?)`,
			"bot:"+f.lead.BotID, posts[0].MessageID, posts[1].MessageID, posts[2].MessageID).Scan(&n) == nil && n == 3
	})
	var turnNo int64
	for i, p := range posts {
		var turn int64
		if err := f.Store.DB().QueryRowContext(f.ctx, `SELECT t.turn_no FROM bot_turns t,json_each(t.inputs) j
		 WHERE t.conversation_id=? AND json_extract(j.value,'$.id')=?`, f.lead.ID, p.MessageID).Scan(&turn); err != nil || i > 0 && turn != turnNo {
			t.Fatalf("input %d not in the same batch: turn=%d, first=%d (%v)", i, turn, turnNo, err)
		}
		turnNo = turn
		var n int
		var body string
		want := "已收到这条消息。"
		if i == len(posts)-1 {
			want = explicit
		}
		if err := f.Store.DB().QueryRowContext(f.ctx, `SELECT count(*),COALESCE(max(m.content),'') FROM messages m
		 JOIN bot_messages b ON b.id=m.id WHERE b.conversation_id=? AND b.sender=? AND m.bot_reply_id=?`, f.lead.ID, "bot:"+f.lead.BotID, p.MessageID).
			Scan(&n, &body); err != nil || n != 1 || body != want {
			t.Fatalf("input %d: got %d replies with body %q, want one %q (%v)", i, n, body, want, err)
		}
	}
}

func TestDesktopSupervisorSendDelegationE2E(t *testing.T) {
	t.Setenv("SOUS_BOT_AGENTS", "0")
	for _, active := range []bool{false, true} {
		t.Run(fmt.Sprintf("active=%t", active), func(t *testing.T) {
			const body = "发送测试通知"
			var lead store.Conversation
			script := &botRefusalScript{tool: "send", result: make(chan provider.ToolResult, 1), args: func(string) any {
				return botchat.SendArgs{To: "bot:" + lead.BotID, Kind: botchat.KindInfo, Body: body}
			}}
			f := newBotE2EHub(t, script, nil, func(ctx context.Context, h *hub.Hub) error {
				b, err := h.Store.BotForProject(ctx, "project-one")
				if err != nil {
					return err
				}
				lead, err = h.Store.BotMainConversation(ctx, b.ID)
				if err != nil || !active {
					return err
				}
				return seedSupervisorDelegation(ctx, h, lead)
			})
			sup, err := f.Store.BotMainConversation(f.ctx, event.BotSupervisorID)
			if err != nil {
				t.Fatal(err)
			}
			f.call("POST", "/api/v1/conversations/"+sup.ID+"/messages", `{"client_message_id":"send-refusal","body":"`+refusalTestInput+`"}`, 202, nil)
			if active {
				step := checkDesktopToolResult(t, f, script, sup, "")
				if !strings.Contains(step.Result, `"content":"消息已排队，正在合批收集普通通知。"`) &&
					!strings.Contains(step.Result, `"content":"消息已排队，对方当前回合结束后才可处理。"`) {
					t.Fatalf("send did not acknowledge the queued delivery: %s", step.Result)
				}
				msg, err := f.Store.ResolveMessage(f.ctx, lead.ID, step.EffectRef)
				if err != nil || msg.Content != body || msg.From != "bot:"+event.BotSupervisorID {
					t.Fatalf("expected supervisor message in lead conversation: %+v (%v)", msg, err)
				}
				routes, err := f.Store.BotMessageRoutes(f.ctx, msg.ID)
				if err != nil || len(routes) != 1 || routes[0].Receipt.Recipient != "bot:"+lead.BotID || routes[0].Receipt.Authority != "data" {
					t.Fatalf("expected data delivery to lead: %+v (%v)", routes, err)
				}
			} else {
				step := checkDesktopToolResult(t, f, script, sup, "no_active_delegation")
				if !strings.Contains(step.Result, "handoff") || !strings.Contains(step.Result, "delegate") {
					t.Fatalf("missing alternatives: %s", step.Result)
				}
				var n int
				if err := f.Store.DB().QueryRowContext(f.ctx, `SELECT count(*) FROM bot_messages WHERE conversation_id=?`, lead.ID).Scan(&n); err != nil || n != 0 {
					t.Fatalf("rejection sent a message: %d (%v)", n, err)
				}
			}
		})
	}
}

// Seed through the eventlog, since the desktop does not offer the P2
// supervisor delegate adapter. The projection still validates the user root.
func seedSupervisorDelegation(ctx context.Context, h *hub.Hub, lead store.Conversation) error {
	sup, err := h.Store.BotMainConversation(ctx, event.BotSupervisorID)
	if err != nil {
		return err
	}
	r := botchat.Router{Log: h.Log}
	root, err := r.PostUser(ctx, sup.ID, botchat.UserMessage{ClientMessageID: "send-root", Body: "授权测试委派。"})
	if err != nil {
		return err
	}
	message, err := h.Store.ResolveMessage(ctx, sup.ID, root.MessageID)
	if err != nil {
		return err
	}
	scope, err := json.Marshal(botchat.Scope{Objects: []botchat.ObjectRef{{Type: botchat.ObjectProject, ID: "project-one"}}, Operations: []botchat.Operation{botchat.OpExecute}})
	if err != nil {
		return err
	}
	_, err = h.Log.Write(ctx, func(w *store.Writer) error {
		const id = "send-delegation-message"
		issuer, assignee := "bot:"+sup.BotID, "bot:"+lead.BotID
		base := event.New(event.MessageAssistant, event.ActorSupervisor, lead.ThreadID, event.MessagePayload{MessageID: id, Content: "测试委派"})
		if _, _, err := w.AppendBotMessage(base, event.BotMessageRoutedPayload{ConversationID: lead.ID, MessageID: id, Kind: "delegate", From: issuer, Origin: "bot",
			Routes: []event.BotRoute{{Recipient: assignee, Authority: "instruction"}}}); err != nil {
			return err
		}
		_, err := w.Append(event.New(event.BotDelegationPut, issuer, lead.ThreadID, event.BotDelegationPayload{
			DelegationID: "send-delegation", MessageID: id, Issuer: issuer, Assignee: assignee, BotID: lead.BotID, ProjectID: "project-one",
			SourceKind: "user_grant", SourceSeq: message.Seq, Scope: scope, ExpiresAt: time.Now().Add(time.Hour).UnixMilli(), Revision: 1, State: "active",
		}))
		return err
	})
	return err
}
