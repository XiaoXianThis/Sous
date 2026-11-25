package botchat_test

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/eventlog"
	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
	"github.com/XiaoXianThis/Sous/apps/core/internal/supervisor"
	"github.com/XiaoXianThis/Sous/apps/core/internal/trigger"
)

type modelFunc func(provider.Request) provider.Response

func (modelFunc) Name() string { return "scripted" }

func (f modelFunc) Stream(_ context.Context, req provider.Request, _ func(provider.Delta)) (provider.Response, error) {
	return f(req), nil
}

func TestDirectRoutesNeverCallSupervisorModel(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	log := eventlog.New(st, event.NewBus())
	if _, err := log.EnsureMainThread(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := log.Append(ctx, event.New(event.ProjectPut, event.ActorUser, "", event.ProjectPayload{ProjectID: "p", Name: "App"})); err != nil {
		t.Fatal(err)
	}
	if err := log.EnableBotChat(ctx); err != nil {
		t.Fatal(err)
	}
	sup, err := st.BotMainConversation(ctx, botchat.SupervisorID)
	if err != nil {
		t.Fatal(err)
	}
	b, err := st.BotForProject(ctx, "p")
	if err != nil {
		t.Fatal(err)
	}
	lead, err := st.BotMainConversation(ctx, b.ID)
	if err != nil {
		t.Fatal(err)
	}
	var supCalls, leadCalls atomic.Int64
	var leaked atomic.Bool
	model := modelFunc(func(req provider.Request) provider.Response {
		if strings.Contains(req.System, "你是主管。") {
			supCalls.Add(1)
			for _, m := range req.Messages {
				for _, part := range m.Parts {
					if strings.Contains(part.Text, "lead input sentinel") {
						leaked.Store(true)
					}
				}
			}
		} else {
			leadCalls.Add(1)
		}
		return provider.Response{Message: provider.Text(provider.RoleAssistant, "收到。")}
	})
	r := &botchat.Router{Log: log}
	seen := make(chan string, 8)
	unlisten := log.Listen(func(ev event.Event) {
		if ev.Type == event.BotMessageReceipt {
			var p event.BotMessageReceiptPayload
			if ev.Decode(&p) == nil && (p.Receipt.State == "read" || p.Receipt.State == "replied") {
				seen <- p.MessageID
			}
		}
	})
	defer unlisten()
	s := supervisor.New(supervisor.Options{Log: log, Provider: model, Model: "fixture", Bot: &supervisor.BotOptions{
		BindingVersion: "route-fixture",
		Replies: supervisor.BotReplyFunc(func(ctx context.Context, w *store.Writer, reply supervisor.BotReply) error {
			_, err := r.AppendOutput(ctx, w, botchat.Output{MessageID: reply.MessageID, ConversationID: reply.Turn.Conversation.ID,
				Actor: botchat.Actor{Kind: botchat.ActorBot, ID: reply.Turn.Authorization.BotID}, To: reply.To,
				Kind: botchat.KindChat, Body: reply.Text, ReplyToID: reply.ReplyToID})
			return err
		}),
	}})
	s.Start(ctx)
	trigger.New(log, trigger.Options{}).Start(ctx)
	defer func() { cancel(); s.Wait() }()
	post := func(c store.Conversation, key, body string) botchat.PostedMessage {
		t.Helper()
		p, err := r.PostUser(ctx, c.ID, botchat.UserMessage{ClientMessageID: key, Body: body})
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	wait := func(inputs ...botchat.PostedMessage) {
		t.Helper()
		pending := map[string]bool{}
		for _, p := range inputs {
			pending[p.MessageID] = true
		}
		for len(pending) != 0 {
			select {
			case id := <-seen:
				delete(pending, id)
			case <-ctx.Done():
				t.Fatalf("no terminal receipt for %v: %v", pending, ctx.Err())
			}
		}
	}
	a := post(sup, "mentioned", "@App lead input sentinel one")
	d := post(lead, "direct", "lead input sentinel two")
	wait(a, d)
	if got := supCalls.Load(); got != 0 || leadCalls.Load() == 0 {
		t.Fatalf("direct routes called supervisor %d times and lead %d times", got, leadCalls.Load())
	}
	wait(post(sup, "normal", "normal supervisor control"))
	if got := supCalls.Load(); got != 1 || leaked.Load() {
		t.Fatalf("supervisor control called %d times, leaked lead input: %v", got, leaked.Load())
	}
}

func TestBotScheduleRoutesAsDataWithoutWritingOldChat(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	log := eventlog.New(st, event.NewBus())
	main, err := log.EnsureMainThread(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := log.Append(ctx, event.New(event.ProjectPut, event.ActorUser, "", event.ProjectPayload{ProjectID: "p", Name: "App"}),
		event.New(event.ThreadCreated, event.ActorSystem, "old-proj", event.ThreadCreatedPayload{Kind: "project", ProjectID: "p", Title: "App"})); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	s := trigger.New(log, trigger.Options{Now: func() time.Time { return now }})
	cron, prompt, tz, src := "*/5 * * * *", "定时检查项目", "UTC", "old-proj"
	sch, err := s.Put(ctx, "", trigger.ScheduleInput{Cron: &cron, Prompt: &prompt, TZ: &tz, ThreadID: &src}, event.ActorUser)
	if err != nil {
		t.Fatal(err)
	}
	if err := log.EnableBotChat(ctx); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Hour)
	s.RunSchedules(ctx)
	s.RunSchedules(ctx)
	if sch, err = st.Schedule(ctx, sch.ID); err != nil || sch.LastRun != now.UnixMilli() {
		t.Fatalf("schedule cursor: %+v %v", sch, err)
	}
	for _, old := range []string{main, src} {
		if ms, err := st.Messages(ctx, old, 0, 20); err != nil || len(ms) != 0 {
			t.Fatalf("legacy timeline: %+v %v", ms, err)
		}
	}
	b, err := st.BotForProject(ctx, "p")
	if err != nil {
		t.Fatal(err)
	}
	c, err := st.BotMainConversation(ctx, b.ID)
	if err != nil {
		t.Fatal(err)
	}
	ms, err := st.ConversationMessages(ctx, c.ID, nil, "", 10)
	if err != nil || len(ms) != 1 || ms[0].Origin != "system" || !strings.Contains(ms[0].Content, prompt) || strings.Contains(ms[0].Content, "照着做") {
		t.Fatalf("bot timeline: %+v %v", ms, err)
	}
	r := botchat.Router{Log: log, Now: func() time.Time { return now }}
	if rows, next, err := r.ReadyInbox(ctx, b.ID, 10); err != nil || len(rows) != 0 || !next.Equal(time.UnixMilli(now.UnixMilli()).Add(botchat.InfoGather)) {
		t.Fatalf("gather: %+v until %v / %v", rows, next, err)
	}
	now = now.Add(botchat.InfoGather)
	if rows, _, err := r.ReadyInbox(ctx, b.ID, 10); err != nil || len(rows) != 1 || rows[0].Receipt.Authority != "data" || rows[0].Receipt.State != "delivered" {
		t.Fatalf("scheduled route: %+v %v", rows, err)
	}
	if rows, _, err := r.ReadyInbox(ctx, botchat.SupervisorID, 10); err != nil || len(rows) != 0 {
		t.Fatalf("unexpected supervisor route: %+v %v", rows, err)
	}
}
