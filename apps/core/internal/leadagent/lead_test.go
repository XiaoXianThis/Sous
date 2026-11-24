package leadagent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/autowork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/config"
	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/eventlog"
	"github.com/XiaoXianThis/Sous/apps/core/internal/hub"
	"github.com/XiaoXianThis/Sous/apps/core/internal/plans"
	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
	"github.com/XiaoXianThis/Sous/apps/core/internal/tool"
)

// fake answers each model call with the next scripted response and keeps
// the requests.
type fake struct {
	mu        sync.Mutex
	responses []provider.Response
	requests  []provider.Request
}

func (f *fake) Name() string { return "fake" }
func (f *fake) Stream(_ context.Context, req provider.Request, onDelta func(provider.Delta)) (provider.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	i := len(f.requests)
	f.requests = append(f.requests, req)
	if i >= len(f.responses) {
		return provider.Response{Message: provider.Text(provider.RoleAssistant, "多余的一次调用")}, nil
	}
	r := f.responses[i]
	if t := r.Message.PlainText(); t != "" && onDelta != nil {
		onDelta(provider.Delta{Text: t})
	}
	return r, nil
}

func (f *fake) calls() []provider.Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]provider.Request(nil), f.requests...)
}

func text(s string) provider.Response {
	return provider.Response{Message: provider.Text(provider.RoleAssistant, s)}
}

func calls(cs ...provider.ToolCall) provider.Response {
	m := provider.Message{Role: provider.RoleAssistant}
	for i := range cs {
		m.Parts = append(m.Parts, provider.Part{ToolCall: &cs[i]})
	}
	return provider.Response{Message: m}
}

func call(id, name string, args any) provider.ToolCall {
	raw, _ := json.Marshal(args)
	return provider.ToolCall{ID: id, Name: name, Args: raw}
}

type env struct {
	t    *testing.T
	log  *eventlog.Log
	main string
	auto *autowork.Service
	p    *fake
	ctx  context.Context
	mod  hub.AgentModule
	// plans is set by newEnvWith(…, true).
	plans *plans.Service
}

// newEnv opens a workspace with two projects, "proj" authorized for helpers
// and "other" not, and a lead using p. Start begins its loop.
func newEnv(t *testing.T, p *fake, gather time.Duration) *env {
	t.Helper()
	return newEnvWith(t, p, gather, false)
}

// newEnvWith is newEnv, with topics and plans when withPlans is set.
func newEnvWith(t *testing.T, p *fake, gather time.Duration, withPlans bool) *env {
	t.Helper()
	return newEnvFull(t, p, p, gather, withPlans)
}

// newEnvProvider is newEnv with a provider wrapping p.
func newEnvProvider(t *testing.T, prov provider.Provider, p *fake, gather time.Duration) *env {
	t.Helper()
	return newEnvFull(t, prov, p, gather, false)
}

func newEnvFull(t *testing.T, prov provider.Provider, p *fake, gather time.Duration, withPlans bool) *env {
	t.Helper()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, "auto-runtime"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"msb", "libkrunfw.dylib", "image.tar"} {
		if err := os.WriteFile(filepath.Join(home, "auto-runtime", n), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	log := eventlog.New(st, event.NewBus())
	auto := autowork.New(log, autowork.Config{Home: home})
	auto.Identity = func() string { return "model" }
	dir := t.TempDir()
	_, err = log.Write(context.Background(), func(w *store.Writer) error {
		for _, q := range []string{
			`INSERT INTO projects(id,name,created_at,updated_at) VALUES('proj','Fixture',1,1)`,
			`INSERT INTO projects(id,name,created_at,updated_at) VALUES('other','Other',1,1)`,
		} {
			if _, err := w.Tx().Exec(q); err != nil {
				return err
			}
		}
		_, err := w.Tx().Exec(`INSERT INTO auto_work_grants(project_id,directory,identity,model,epoch,since_seq) VALUES('proj',?,'id','model','epoch',0)`, dir)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	main, err := log.EnsureMainThread(ctx)
	if err != nil {
		t.Fatal(err)
	}
	tools := tool.NewRegistry(tool.CurrentTime{}, tool.Notify{Log: log}, tool.ThreadSearch{Log: log}, tool.ThreadRead{Log: log},
		tool.MemorySave{Log: log}, tool.MemorySearch{Log: log}, tool.MemoryForget{Log: log})
	d := hub.AgentDeps{Config: &config.Hub{DataDir: t.TempDir()}, Log: log, Tools: tools, AutoWork: auto}
	if withPlans {
		d.Plans = plans.New(log, auto)
	}
	mod, err := New(d, Options{Model: Model{ID: "m", Identity: "model", Provider: prov}, TaskBatch: -1, Gather: gather})
	if err != nil {
		t.Fatal(err)
	}
	e := &env{t: t, log: log, main: main, auto: auto, p: p, ctx: ctx, mod: mod, plans: d.Plans}
	t.Cleanup(func() { cancel(); mod.Wait(); st.Close() })
	return e
}

func (e *env) start() { e.mod.Start(e.ctx) }

func (e *env) say(thread, content string) int64 {
	e.t.Helper()
	ev, err := e.log.Append(context.Background(), event.New(event.MessageUser, event.ActorUser, thread, event.MessagePayload{MessageID: content, Content: content}))
	if err != nil {
		e.t.Fatal(err)
	}
	return ev[0].Seq
}

func (e *env) projectThread(project string) string {
	e.t.Helper()
	ev := event.New(event.ThreadCreated, event.ActorSystem, "", event.ThreadCreatedPayload{Title: "项目", Kind: "project", ProjectID: project})
	ev.ThreadID = ev.ID
	if _, err := e.log.Append(context.Background(), ev); err != nil {
		e.t.Fatal(err)
	}
	return ev.ThreadID
}

// replies waits until the thread has n assistant messages, and a little
// longer so an extra turn would show.
func (e *env) replies(thread string, n int) []store.Message {
	e.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		msgs, _ := e.log.Store.Messages(context.Background(), thread, 0, 200)
		var out []store.Message
		for _, m := range msgs {
			if m.Role == "assistant" && m.Kind != event.KindReport {
				out = append(out, m)
			}
		}
		if len(out) >= n && !e.mod.Active(thread) {
			time.Sleep(150 * time.Millisecond)
			if !e.mod.Active(thread) {
				msgs, _ = e.log.Store.Messages(context.Background(), thread, 0, 200)
				out = out[:0]
				for _, m := range msgs {
					if m.Role == "assistant" && m.Kind != event.KindReport {
						out = append(out, m)
					}
				}
				return out
			}
		}
		if time.Now().After(deadline) {
			e.t.Fatalf("timed out waiting for %d replies, have %+v", n, msgs)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func visible(msgs []store.Message) []store.Message {
	var out []store.Message
	for _, m := range msgs {
		if m.Kind != event.KindSilent {
			out = append(out, m)
		}
	}
	return out
}

func toolNames(req provider.Request) []string {
	var out []string
	for _, s := range req.Tools {
		out = append(out, s.Name)
	}
	return out
}

func TestBurstIsOneTurnWithOneReply(t *testing.T) {
	p := &fake{responses: []provider.Response{text("好的，三件事我都记下了。")}}
	e := newEnv(t, p, 300*time.Millisecond)
	e.start()
	for _, m := range []string{"登录页坏了", "注册页也是", "还有找回密码"} {
		e.say(e.main, m)
	}
	msgs := e.replies(e.main, 1)
	if n := len(p.calls()); n != 1 {
		t.Fatalf("model calls: %d, want 1", n)
	}
	if v := visible(msgs); len(v) != 1 || v[0].Content != "好的，三件事我都记下了。" {
		t.Fatalf("visible replies: %+v", v)
	}
	first := p.calls()[0]
	all := ""
	for _, m := range first.Messages {
		for _, part := range m.Parts {
			all += part.Text
		}
	}
	for _, want := range []string{"登录页坏了", "注册页也是", "还有找回密码", "【本轮环境】", "可以派活的项目：Fixture（proj）"} {
		if !strings.Contains(all, want) {
			t.Errorf("the turn did not see %q", want)
		}
	}
	if strings.Contains(first.System, "topic_attach") || slices.Contains(toolNames(first), "topic_attach") {
		t.Error("the lead has topic tools")
	}
	if !strings.Contains(first.System, "项目负责人") {
		t.Error("the lead's prompt is not used")
	}
}

func TestStaySilentLeavesNoVisibleReply(t *testing.T) {
	p := &fake{responses: []provider.Response{calls(call("c1", "stay_silent", map[string]string{"reason": "只是道谢"}))}}
	e := newEnv(t, p, -1)
	e.start()
	e.say(e.main, "谢谢")
	msgs := e.replies(e.main, 1)
	if len(visible(msgs)) != 0 || len(msgs) != 1 || msgs[0].Kind != event.KindSilent {
		t.Fatalf("replies: %+v", msgs)
	}
}

func TestEmptyReplyIsSilent(t *testing.T) {
	p := &fake{responses: []provider.Response{text("")}}
	e := newEnv(t, p, -1)
	e.start()
	e.say(e.main, "嗯")
	msgs := e.replies(e.main, 1)
	if len(msgs) != 1 || msgs[0].Kind != event.KindSilent || strings.Contains(msgs[0].Content, "没有返回内容") {
		t.Fatalf("replies: %+v", msgs)
	}
}

func TestMainThreadDispatchesSeveralTasks(t *testing.T) {
	p := &fake{responses: []provider.Response{
		calls(
			call("c1", ToolTaskExecute, map[string]string{"project": "proj", "title": "修登录", "goal": "登录页报 500", "acceptance": "能登录"}),
			call("c2", ToolTaskExecute, map[string]string{"project": "proj", "title": "修注册", "goal": "注册页报 500", "acceptance": "能注册"}),
		),
		text("已经安排了两个任务，好了告诉你。"),
	}}
	e := newEnv(t, p, -1)
	e.start()
	seq := e.say(e.main, "登录和注册都坏了，修一下")
	msgs := e.replies(e.main, 1)
	if v := visible(msgs); len(v) != 1 || v[0].Content != "已经安排了两个任务，好了告诉你。" {
		t.Fatalf("replies: %+v", v)
	}
	rows, err := e.log.Store.DB().Query(`SELECT idx, first_seq, thread_id, title, state FROM auto_work ORDER BY idx`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var idx int
		var first int64
		var thread, title, state string
		if err := rows.Scan(&idx, &first, &thread, &title, &state); err != nil {
			t.Fatal(err)
		}
		if first != seq || thread != e.main || state != autowork.StateQueued {
			t.Errorf("task %q: first_seq %d thread %s state %s", title, first, thread, state)
		}
		got = append(got, title)
		if want := []string{"修登录", "修注册"}[idx]; title != want {
			t.Errorf("index %d is %q, want %q", idx, title, want)
		}
	}
	if len(got) != 2 {
		t.Fatalf("tasks: %v", got)
	}
}

func TestProjectChatCannotDispatchToAnotherProject(t *testing.T) {
	p := &fake{responses: []provider.Response{
		calls(call("c1", ToolTaskExecute, map[string]string{"project": "other", "title": "改别的", "goal": "x", "acceptance": "y"})),
		text("这件事请到主对话里说。"),
	}}
	e := newEnv(t, p, -1)
	thread := e.projectThread("proj")
	e.start()
	e.say(thread, "顺便把 other 项目也改了")
	e.replies(thread, 1)
	if vs, _ := e.auto.List(context.Background(), "", false); len(vs) != 0 {
		t.Fatalf("tasks were created: %+v", vs)
	}
	reqs := p.calls()
	if len(reqs) != 2 {
		t.Fatalf("model calls: %d", len(reqs))
	}
	last := reqs[1].Messages[len(reqs[1].Messages)-1]
	if len(last.Parts) == 0 || last.Parts[0].ToolResult == nil || !last.Parts[0].ToolResult.IsError || !strings.Contains(last.Parts[0].ToolResult.Content, "只能给本项目派活") {
		t.Fatalf("tool result: %+v", last)
	}
}

func TestProjectChatDispatchesToItsOwnProject(t *testing.T) {
	p := &fake{responses: []provider.Response{
		calls(call("c1", ToolTaskExecute, map[string]string{"title": "修登录", "goal": "x", "acceptance": "y"})),
		text("我安排一下，好了告诉你。"),
	}}
	e := newEnv(t, p, -1)
	thread := e.projectThread("proj")
	e.start()
	e.say(thread, "修一下登录")
	e.replies(thread, 1)
	vs, _ := e.auto.List(context.Background(), "proj", false)
	if len(vs) != 1 || vs[0].ThreadID != thread {
		t.Fatalf("tasks: %+v", vs)
	}
}

func TestTaskNewsWakesTheLead(t *testing.T) {
	p := &fake{responses: []provider.Response{calls(call("c1", "stay_silent", map[string]string{"reason": "顺利完成，卡片上看得到"}))}}
	e := newEnv(t, p, -1)
	e.start()
	ev := event.New(event.TriggerFired, event.ActorSystem, e.main, event.TriggerPayload{Kind: event.TriggerTask, Key: "auto:x:done", MessageID: "trig", Title: "修登录", Content: "助手任务「修登录」结束：已完成。", At: time.Now().UnixMilli()})
	if _, err := e.log.Append(context.Background(), ev); err != nil {
		t.Fatal(err)
	}
	msgs := e.replies(e.main, 1)
	if len(msgs) != 1 || msgs[0].Kind != event.KindSilent {
		t.Fatalf("replies: %+v", msgs)
	}
	reqs := p.calls()
	if len(reqs) != 1 {
		t.Fatalf("model calls: %d", len(reqs))
	}
	names := toolNames(reqs[0])
	for _, hidden := range HideOnInternal {
		if slices.Contains(names, hidden) {
			t.Errorf("an internal turn offers %s", hidden)
		}
	}
	if !slices.Contains(names, ToolTaskStatus) || !slices.Contains(names, "stay_silent") {
		t.Errorf("tools of the wake turn: %v", names)
	}
}

func TestAskPostsAQuestionCard(t *testing.T) {
	p := &fake{responses: []provider.Response{
		calls(call("c1", ToolAsk, map[string]any{"question": "先修哪个？", "options": []string{"登录", "支付"}})),
		text(""),
	}}
	e := newEnv(t, p, -1)
	e.start()
	e.say(e.main, "两个都坏了")
	msgs := e.replies(e.main, 2)
	var asks []store.Message
	for _, m := range msgs {
		if m.Kind == event.KindAsk {
			asks = append(asks, m)
		} else if m.Kind != event.KindSilent {
			t.Errorf("unexpected reply: %+v", m)
		}
	}
	if len(asks) != 1 || asks[0].Content != "先修哪个？" || !slices.Equal(asks[0].Options, []string{"登录", "支付"}) || asks[0].Source != nil {
		t.Fatalf("question cards: %+v", asks)
	}
	if len(p.calls()) != 2 {
		t.Fatalf("model calls: %d", len(p.calls()))
	}
}

// slow is a model that takes a while, so later messages arrive mid-turn.
type slow struct {
	fake
	delay time.Duration
}

func (s *slow) Stream(ctx context.Context, req provider.Request, onDelta func(provider.Delta)) (provider.Response, error) {
	time.Sleep(s.delay)
	return s.fake.Stream(ctx, req, onDelta)
}

func TestBurstWithASlowModelIsStillOneReply(t *testing.T) {
	p := &slow{fake: fake{responses: []provider.Response{text("收到。"), text("收到，我来安排。")}}, delay: 800 * time.Millisecond}
	e := newEnvWith(t, &p.fake, time.Second, false)
	// Swap the provider for the slow one.
	mod, err := New(hub.AgentDeps{Config: &config.Hub{DataDir: t.TempDir()}, Log: e.log, Tools: tool.NewRegistry(tool.CurrentTime{}), AutoWork: e.auto}, Options{Model: Model{ID: "m", Identity: "model", Provider: p}, TaskBatch: -1, Gather: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	mod.Start(e.ctx)
	defer mod.Wait()
	e.say(e.main, "calc 项目的单元测试挂了")
	time.Sleep(50 * time.Millisecond)
	e.say(e.main, "帮我修一下，修好告诉我")
	time.Sleep(4 * time.Second)
	msgs, _ := e.log.Store.Messages(context.Background(), e.main, 0, 50)
	var replies []string
	for _, m := range msgs {
		if m.Role == "assistant" && m.Kind == "" {
			replies = append(replies, m.Content)
		}
	}
	if len(replies) != 1 || replies[0] != "收到，我来安排。" {
		for _, m := range msgs {
			t.Logf("%s/%s topic=%s reply_to=%d seq=%d %q", m.Role, m.Kind, m.TopicID, m.ReplyTo, m.Seq, m.Content)
		}
		t.Fatalf("replies: %q (model calls %d)", replies, len(p.calls()))
	}
}

// gated holds the first model call until release is closed.
type gated struct {
	*fake
	once    sync.Once
	started chan struct{}
	release chan struct{}
}

func (g *gated) Stream(ctx context.Context, req provider.Request, onDelta func(provider.Delta)) (provider.Response, error) {
	first := false
	g.once.Do(func() { first = true })
	if first {
		close(g.started)
		<-g.release
	}
	return g.fake.Stream(ctx, req, onDelta)
}

// A user message that arrives while the lead answers task news turns the
// turn into one with human input: the next model call is offered dispatch.
func TestUserMessageDuringWakeTurnOffersDispatch(t *testing.T) {
	f := &fake{responses: []provider.Response{
		text("收到。"),
		calls(call("c1", ToolTaskExecute, map[string]string{"project": "proj", "title": "修登录", "goal": "x", "acceptance": "y"})),
		text("我安排一下，好了告诉你。"),
	}}
	g := &gated{fake: f, started: make(chan struct{}), release: make(chan struct{})}
	e := newEnvProvider(t, g, f, -1)
	e.start()
	ev := event.New(event.TriggerFired, event.ActorSystem, e.main, event.TriggerPayload{Kind: event.TriggerTask, Key: "auto:x:done", MessageID: "trig", Title: "修登录", Content: "助手任务「修登录」结束：已完成。", At: time.Now().UnixMilli()})
	if _, err := e.log.Append(context.Background(), ev); err != nil {
		t.Fatal(err)
	}
	<-g.started
	e.say(e.main, "再修一下登录")
	close(g.release)
	e.replies(e.main, 1)
	reqs := f.calls()
	if len(reqs) < 2 {
		t.Fatalf("model calls: %d", len(reqs))
	}
	if slices.Contains(toolNames(reqs[0]), ToolTaskExecute) {
		t.Errorf("the wake turn offered %s before the user wrote", ToolTaskExecute)
	}
	if !slices.Contains(toolNames(reqs[1]), ToolTaskExecute) {
		t.Errorf("after the user wrote, tools are %v", toolNames(reqs[1]))
	}
	vs, _ := e.auto.List(context.Background(), "proj", false)
	if len(vs) != 1 {
		t.Fatalf("tasks: %+v", vs)
	}
}
