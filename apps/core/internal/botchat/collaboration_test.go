package botchat

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

func TestCollaborationPeerQuestionEscalatesAsSummaryAndUserCanAnswer(t *testing.T) {
	f := newRouteFixture(t, ":memory:")
	left, right := f.project("first", "First"), f.project("second", "Second")
	var id, ref string
	f.write(func(w *store.Writer) error {
		b, err := w.Bot(left.BotID)
		if err != nil {
			return err
		}
		c, err := w.CreateCollaboration(left.BotID, right.BotID, "question", f.now())
		if err != nil {
			return err
		}
		id = c.ID
		result, _, err := f.RunCollaborationTool(f.ctx, w, b, &CollaborationSendArgs{ID: id, To: right.BotID, Intent: "ask", Body: "do not disclose this whole request", Summary: "Choose the supported option"}, true)
		if err != nil {
			return err
		}
		var out struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal([]byte(result), &out); err != nil {
			return err
		}
		ref = out.ID
		return nil
	})
	f.clock.Add((30 * time.Minute).Milliseconds())
	if err := f.TickCollaborations(f.ctx); err != nil {
		t.Fatal(err)
	}
	rows, err := f.Log.Store.OpenCollaborationQuestions(f.ctx)
	if err != nil || len(rows) != 1 || rows[0].SourceID != ref || rows[0].Holder != SupervisorID || rows[0].Deadline == nil {
		t.Fatalf("expected supervisor only: %+v %v", rows, err)
	}
	label, err := f.Log.Store.CollaborationQuestionContent(f.ctx, SupervisorID, ref)
	if err != nil || label != "Choose the supported option" {
		t.Fatalf("supervisor was not restricted to one line: %q %v", label, err)
	}
	if _, err := f.Log.Store.CollaborationQuestionContent(f.ctx, left.BotID, ref); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("former sender learned another holder's data: %v", err)
	}
	f.clock.Add((30 * time.Minute).Milliseconds())
	if err := f.TickCollaborations(f.ctx); err != nil {
		t.Fatal(err)
	}
	rows, err = f.Log.Store.OpenCollaborationQuestions(f.ctx)
	if err != nil || len(rows) != 1 || rows[0].Holder != "user" || rows[0].Deadline != nil || rows[0].UserMessageID == "" {
		t.Fatalf("expected indefinite owner todo: %+v %v", rows, err)
	}
	sup, err := f.Log.Store.BotMainConversation(f.ctx, SupervisorID)
	if err != nil {
		t.Fatal(err)
	}
	ask := f.message(sup.ID, rows[0].UserMessageID)
	if ask.Content != label || ask.Content == "do not disclose this whole request" {
		t.Fatalf("unexpected owner ask: %+v", ask)
	}
	f.post(sup, UserMessage{ReplyToID: ask.ID, Body: "The owner chose option A"})
	rows, err = f.Log.Store.OpenCollaborationQuestions(f.ctx)
	if err != nil || len(rows) != 0 {
		t.Fatalf("owner answer did not resolve: %+v %v", rows, err)
	}
	notices := f.timeline(left.ID)
	if len(notices) == 0 || !strings.Contains(notices[len(notices)-1].Content, "The owner chose option A") {
		t.Fatalf("answer was not routed back to original asker: %+v", notices)
	}
}

func TestStopCollaborationLeavesIndependentChildPromptUntouched(t *testing.T) {
	f := seedWriterAgentFixture(t, newRouteFixture(t, ":memory:"), false)
	peer := f.project("peer", "Peer")
	starter := f.post(f.child, UserMessage{Body: "independent work", Delivery: "queue"}).MessageID
	prompt := writerAgentPrompt(t, f, "independent", starter)
	before, err := f.Log.Store.AgentForTask(f.ctx, f.agent.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	f.write(func(w *store.Writer) error {
		c, err := w.CreateCollaboration(f.main.BotID, peer.BotID, "separate work", f.now())
		if err != nil {
			return err
		}
		_, err = w.StopCollaboration(c.ID, f.now())
		return err
	})
	if after, err := f.Log.Store.AgentForTask(f.ctx, f.agent.TaskID); err != nil || after != before {
		t.Fatalf("child session changed: before=%+v after=%+v err=%v", before, after, err)
	}
	if after, err := f.Log.Store.AgentPromptByKey(f.ctx, f.agent.ID, prompt.Key); err != nil || after.State != prompt.State || after.Version != prompt.Version {
		t.Fatalf("child prompt changed: before=%+v after=%+v err=%v", prompt, after, err)
	}
}

func TestCollaborationChildAskEscalationSurvivesReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "collaboration-ask.db")
	// The native delivery ledger validates claims against event wall time.
	// Keep the simulated answer before wall time and the one-hour grant usable.
	f := seedWriterAgentFixture(t, newRouteFixtureAt(t, path, time.Now().Add(-45*time.Minute)), false)
	f.CollaborationQuestions = true
	starter := f.post(f.child, UserMessage{Body: "start", Delivery: "queue"}).MessageID
	turn := writerAgentPrompt(t, f, "prompt", starter)
	startedAt := f.now()
	raw := readAskArgs(f, "blocking", true, "close")
	// Run the production MCP step without leaving an RPC waiter on the old log.
	ask, waiting, err := f.startAsk(turn, raw)
	if err != nil || !waiting || ask.State != "open" || ask.AskID == "" || ask.AskID != ask.MessageID {
		t.Fatalf("MCP did not open the original ask: %+v waiting=%t err=%v", ask, waiting, err)
	}
	ref := ask.AskID
	reopen := func() {
		t.Helper()
		if err := f.Log.Store.Close(); err != nil {
			t.Fatal(err)
		}
		f.Router = &Router{Files: f.Files, Now: f.Now, Agents: f.Agents, CollaborationQuestions: true}
		f.open(path)
		if err := f.Log.EnableBotChat(f.ctx); err != nil {
			t.Fatal(err)
		}
		f.write((*store.Writer).EnableBotAgents)
	}
	tick := func() {
		t.Helper()
		if err := f.TickCollaborations(f.ctx); err != nil {
			t.Fatal(err)
		}
		if err := f.ExpireQuestions(f.ctx); err != nil {
			t.Fatal(err)
		}
	}
	check := func(at time.Duration, holder, layer string, deadline time.Duration, wantTodos, wantUpserts int) {
		t.Helper()
		f.clock.Store(startedAt.Add(at).UnixMilli())
		for range 2 {
			tick()
		}
		rows, err := f.Log.Store.OpenCollaborationQuestions(f.ctx)
		if err != nil || len(rows) != 1 {
			t.Fatalf("at %v: open questions = %+v, %v", at, rows, err)
		}
		q := rows[0]
		wantUserMessage := ""
		if holder == "user" {
			wantUserMessage = ref
		}
		if q.SourceID != ref || q.ConversationID != f.child.ID || q.Holder != holder || q.HolderLayer != layer || q.UserMessageID != wantUserMessage || (deadline == 0) != (q.Deadline == nil) || (q.Deadline != nil && *q.Deadline != startedAt.Add(deadline).UnixMilli()) {
			t.Fatalf("at %v: question = %+v", at, q)
		}
		todos, err := f.Todos(f.ctx, TodoAsk, "", 10)
		if err != nil || len(todos) != wantTodos || (wantTodos == 1 && (todos[0].SourceID != ref || todos[0].ConversationID != f.child.ID)) {
			t.Fatalf("at %v: user todos = %+v, %v", at, todos, err)
		}
		evs, err := f.Log.Store.AuditEventsSince(f.ctx, 0, 1000)
		if err != nil {
			t.Fatal(err)
		}
		upserts := 0
		for _, e := range evs {
			if e.Type != event.BotTodoChanged {
				continue
			}
			var p event.BotTodoChangedPayload
			if err := e.Decode(&p); err != nil {
				t.Fatal(err)
			}
			if p.SourceID == ref && p.Action == "upsert" {
				upserts++
			}
		}
		if upserts != wantUpserts {
			t.Fatalf("at %v: %d durable todo upserts, want %d", at, upserts, wantUpserts)
		}
	}
	check(0, f.main.BotID, "lead", 10*time.Minute, 0, 0)
	reopen()
	check(10*time.Minute-time.Millisecond, f.main.BotID, "lead", 10*time.Minute, 0, 0)
	check(10*time.Minute, SupervisorID, "supervisor", 40*time.Minute, 0, 0)
	reopen()
	check(40*time.Minute-time.Millisecond, SupervisorID, "supervisor", 40*time.Minute, 0, 0)
	check(40*time.Minute, "user", "user", 0, 1, 1)
	reopen()
	check(41*time.Minute, "user", "user", 0, 1, 1)

	answer := f.post(f.child, UserMessage{ReplyToID: ref, Body: "A"})
	reopen()
	result, err := f.call(turn, "ask", raw)
	if err != nil || result.State != "answered" || result.AskID != ref || result.Answer == nil || result.Answer.ID != answer.MessageID || result.Answer.From != "user" || result.Answer.Body != "A" {
		t.Fatalf("original MCP ask did not receive the user answer: %+v, answer=%+v, %v", result, result.Answer, err)
	}
	if err := f.ConfirmAgentMCP(f.ctx, f.binding, turn.TurnNo, "blocking", "verified-reply"); err != nil {
		t.Fatal(err)
	}
	f.clock.Store(startedAt.Add(2 * time.Hour).UnixMilli())
	tick()
	if rows, err := f.Log.Store.OpenCollaborationQuestions(f.ctx); err != nil || len(rows) != 0 {
		t.Fatalf("answered question reopened: %+v, %v", rows, err)
	}
	if todos, err := f.Todos(f.ctx, TodoAsk, "", 10); err != nil || len(todos) != 0 {
		t.Fatalf("answered todo reopened: %+v, %v", todos, err)
	}
	want := []store.CollaborationQuestionEscalation{
		{QuestionID: ref, ConversationID: f.child.ID, FromLayer: "lead", ToLayer: "supervisor", WaitedMinutes: 10, At: startedAt.Add(10 * time.Minute).UnixMilli(), Automatic: true},
		{QuestionID: ref, ConversationID: f.child.ID, FromLayer: "supervisor", ToLayer: "user", WaitedMinutes: 30, At: startedAt.Add(40 * time.Minute).UnixMilli(), Automatic: true},
	}
	if got, err := f.Log.Store.CollaborationQuestionEvents(f.ctx, f.child.ThreadID); err != nil || !slices.Equal(got, want) {
		t.Fatalf("durable source timeline = %+v, %v; want %+v", got, err, want)
	}
}
