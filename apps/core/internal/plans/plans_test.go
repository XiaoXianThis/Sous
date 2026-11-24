package plans

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/autowork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/eventlog"
	"github.com/XiaoXianThis/Sous/apps/core/internal/ids"
	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
	"github.com/XiaoXianThis/Sous/apps/core/internal/tool"
)

// fakeWork records the requests and dedupes like autowork does.
type fakeWork struct {
	mu    sync.Mutex
	reqs  []autowork.Request
	byKey map[string]autowork.TaskView
	state string
}

func (f *fakeWork) Execute(_ context.Context, r autowork.Request) (autowork.TaskView, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := fmt.Sprintf("%s/%d/%d", r.ThreadID, r.SourceSeq, r.Index)
	if v, ok := f.byKey[key]; ok {
		return v, nil
	}
	f.reqs = append(f.reqs, r)
	state := autowork.StateQueued
	if r.External {
		state = autowork.StateAwaitingConfirm
	}
	v := autowork.TaskView{ID: ids.New(), ProjectID: r.ProjectID, ThreadID: r.ThreadID, TopicID: r.TopicID, PlanID: r.PlanID, Kind: r.Kind, Title: r.Title, State: state, DependsOn: r.DependsOn}
	f.byKey[key] = v
	return v, nil
}

func (f *fakeWork) List(_ context.Context, project string, _ bool) ([]autowork.TaskView, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []autowork.TaskView
	for _, v := range f.byKey {
		if f.state != "" {
			v.State = f.state
		}
		out = append(out, v)
	}
	return out, nil
}

type env struct {
	t    *testing.T
	ctx  context.Context
	log  *eventlog.Log
	s    *Service
	work *fakeWork
	main string
}

func newEnv(t *testing.T) *env {
	t.Helper()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	log := eventlog.New(st, event.NewBus())
	ctx := context.Background()
	for _, p := range []string{"proj", "other"} {
		if _, err := log.Append(ctx, event.New(event.ProjectPut, event.ActorUser, "", event.ProjectPayload{ProjectID: p, Name: strings.ToUpper(p)})); err != nil {
			t.Fatal(err)
		}
	}
	main, err := log.EnsureMainThread(ctx)
	if err != nil {
		t.Fatal(err)
	}
	work := &fakeWork{byKey: map[string]autowork.TaskView{}}
	return &env{t: t, ctx: ctx, log: log, s: New(log, work), work: work, main: main}
}

func (e *env) signal(project, text string) store.Signal {
	e.t.Helper()
	sig, dup, err := e.s.AddSignal(e.ctx, SignalInput{ProjectID: project, Content: text}, event.ActorUser)
	if err != nil || dup {
		e.t.Fatal(err, dup)
	}
	return sig
}

func (e *env) say(thread, text string) int64 {
	e.t.Helper()
	evs, err := e.log.Append(e.ctx, event.New(event.MessageUser, event.ActorUser, thread, event.MessagePayload{MessageID: ids.New(), Content: text}))
	if err != nil {
		e.t.Fatal(err)
	}
	return evs[0].Seq
}

func body(cite string) event.PlanBody {
	return event.PlanBody{
		Problem: "登录太慢 " + cite, Approach: "给 token 校验加缓存", OutOfScope: "不换框架", Risks: "缓存失效；回滚删掉缓存",
		Acceptance: []string{"P95 小于 300ms"}, Delivery: "branch",
		Tasks: []event.PlanTask{
			{Kind: "dev", Title: "加缓存", Goal: "给 token 校验加缓存", Acceptance: "测试通过"},
			{Kind: "review", Title: "验收", Goal: "对照验收标准检查", Acceptance: "逐条通过", DependsOn: []int{0}},
			{Kind: "research", Title: "测耗时", Goal: "测登录耗时", Acceptance: "有数据", DependsOn: []int{0, 1}},
		},
	}
}

func TestMigrationAddsTopicsAndPlans(t *testing.T) {
	e := newEnv(t)
	for _, table := range []string{"signals", "topic_links", "plans", "plan_topics", "plan_comments"} {
		var n int
		if err := e.log.Store.DB().QueryRow(`SELECT COUNT(*) FROM sqlite_schema WHERE name = ?`, table).Scan(&n); err != nil || n != 1 {
			t.Fatalf("table %s missing", table)
		}
	}
	for _, col := range []string{"project_id", "kind", "stage", "close_reason", "heat", "discussion_thread_id", "board"} {
		var n int
		if err := e.log.Store.DB().QueryRow(`SELECT COUNT(*) FROM pragma_table_info('topics') WHERE name = ?`, col).Scan(&n); err != nil || n != 1 {
			t.Fatalf("topics.%s missing", col)
		}
	}
}

func TestSignalsAreDeduped(t *testing.T) {
	e := newEnv(t)
	first := e.signal("proj", "登录  太慢了")
	again, dup, err := e.s.AddSignal(e.ctx, SignalInput{ProjectID: "proj", Content: "登录 太慢了\n"}, event.ActorUser)
	if err != nil || !dup || again.ID != first.ID {
		t.Fatalf("not deduped: %v %v %v", again.ID, dup, err)
	}
	// The same text in another project is another signal.
	if _, dup, err := e.s.AddSignal(e.ctx, SignalInput{ProjectID: "other", Content: "登录 太慢了"}, event.ActorUser); err != nil || dup {
		t.Fatal("other project deduped", err)
	}
	// A channel's own id wins over the text.
	a, _, _ := e.s.AddSignal(e.ctx, SignalInput{ProjectID: "proj", Source: "github", ExternalID: "42", Content: "x"}, event.ActorUser)
	b, dup, _ := e.s.AddSignal(e.ctx, SignalInput{ProjectID: "proj", Source: "github", ExternalID: "42", Content: "x edited"}, event.ActorUser)
	if !dup || a.ID != b.ID {
		t.Fatal("external id not deduped")
	}
	if !e.signal("proj", "线上支付失败了").Urgent || first.Urgent {
		t.Fatal("urgency")
	}
}

func TestTriageOpensTopicsAndSummarizes(t *testing.T) {
	e := newEnv(t)
	a, b := e.signal("proj", "登录要等 5 秒"), e.signal("proj", "每次登录都很慢")
	noise := e.signal("proj", "加我微信领优惠")
	unsure := e.signal("proj", "有点怪")
	res, err := e.s.Triage(e.ctx, "", []TriageItem{
		{Signal: a.ID, Result: "new_topic", NewTopic: "登录太慢", Kind: "bug", Reason: "性能"},
		{Signal: b.ID, Result: "new_topic", NewTopic: "登录太慢", Kind: "bug", Reason: "同上"},
		{Signal: noise.ID, Result: "ignore", Kind: "noise", Reason: "广告"},
		{Signal: unsure.ID, Result: "needs_user", Reason: "看不懂"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.NewTopics) != 1 || res.Ignored != 1 || res.NeedsUser != 1 {
		t.Fatalf("result %+v", res)
	}
	topic, err := e.log.Store.ProjectTopic(e.ctx, res.NewTopics[0].ID)
	if err != nil || topic.Heat != 2 || topic.Stage != event.StageDiscussing || topic.ProjectID != "proj" {
		t.Fatalf("topic %+v %v", topic, err)
	}
	th, err := e.log.Store.Thread(e.ctx, topic.ThreadID)
	if err != nil || th.Kind != event.KindTopic || th.ProjectID != "proj" || !strings.Contains(th.Brief, "[signal:"+a.ID+"]") {
		t.Fatalf("thread %+v", th)
	}
	// A discussion thread is not a chat of its own.
	if ts, _ := e.log.Store.ProjectThreads(e.ctx, "proj"); len(ts) != 0 {
		t.Fatal("topic thread listed as a project chat")
	}
	// Messages in the discussion belong to the topic.
	e.say(topic.ThreadID, "先测一下")
	msgs, _ := e.log.Store.TopicMessages(e.ctx, topic.ThreadID, topic.ID, 0, 10)
	if len(msgs) != 1 {
		t.Fatalf("topic messages %+v", msgs)
	}
	main, _ := e.log.Store.Messages(e.ctx, e.main, 0, 10)
	if len(main) == 0 || main[len(main)-1].Kind != event.KindTriageSummary || !strings.Contains(main[len(main)-1].Content, "收到 4 条线索") {
		t.Fatalf("summary %+v", main)
	}
	// Triaged signals are not triaged again.
	if r, err := e.s.Triage(e.ctx, "", []TriageItem{{Signal: noise.ID, Result: "new_topic", NewTopic: "x", Reason: "r"}}); err != nil || len(r.NewTopics) != 0 {
		t.Fatal("re-triaged", err)
	}
	// Scope keeps a project turn to its project.
	o := e.signal("other", "别的项目")
	if _, err := e.s.Triage(e.ctx, "proj", []TriageItem{{Signal: o.ID, Result: "ignore", Reason: "r"}}); err == nil {
		t.Fatal("scope not checked")
	}
}

func TestIgnoredSignalsCanBeRestoredFor30Days(t *testing.T) {
	e := newEnv(t)
	sig := e.signal("proj", "噪音")
	if _, err := e.s.Triage(e.ctx, "", []TriageItem{{Signal: sig.ID, Result: "ignore", Reason: "噪音"}}); err != nil {
		t.Fatal(err)
	}
	if list, _ := e.s.Inbox(e.ctx, "proj", event.SignalIgnored, false); len(list) != 1 {
		t.Fatal("ignored not listed")
	}
	back, err := e.s.Restore(e.ctx, sig.ID)
	if err != nil || back.Status != event.SignalPending {
		t.Fatal(back.Status, err)
	}
	if _, err := e.s.Restore(e.ctx, sig.ID); err == nil {
		t.Fatal("restored a pending signal")
	}
	if _, err := e.s.Triage(e.ctx, "", []TriageItem{{Signal: sig.ID, Result: "ignore", Reason: "噪音"}}); err != nil {
		t.Fatal(err)
	}
	e.s.Now = func() time.Time { return time.Now().Add(31 * 24 * time.Hour) }
	if _, err := e.s.Restore(e.ctx, sig.ID); err == nil {
		t.Fatal("restored after 30 days")
	}
	if list, _ := e.s.Inbox(e.ctx, "proj", event.SignalIgnored, false); len(list) != 0 {
		t.Fatal("old ignored still listed")
	}
}

func (e *env) topic(withSignal bool) store.ProjectTopic {
	e.t.Helper()
	in := TopicInput{ProjectID: "proj", Title: "登录太慢", Origin: "lead"}
	if withSignal {
		in.Signals = []string{e.signal("proj", "登录慢 "+ids.New()).ID}
	}
	t, err := e.s.OpenTopic(e.ctx, in)
	if err != nil {
		e.t.Fatal(err)
	}
	return t
}

func TestCitationsMustExist(t *testing.T) {
	e := newEnv(t)
	topic := e.topic(true)
	seq := e.say(topic.ThreadID, "瓶颈在查库")
	if _, err := e.s.Draft(e.ctx, "", DraftInput{TopicID: topic.ID, Title: "登录改造", Body: body("[#999999]")}); err == nil || !strings.Contains(err.Error(), "[#999999]") {
		t.Fatal("missing seq accepted:", err)
	}
	mainSeq := e.say(e.main, "主对话里的话")
	if _, err := e.s.Draft(e.ctx, "", DraftInput{TopicID: topic.ID, Title: "登录改造", Body: body(fmt.Sprintf("[#%d]", mainSeq))}); err == nil {
		t.Fatal("a seq of another thread accepted")
	}
	other := e.signal("other", "别的项目的线索")
	if _, err := e.s.Draft(e.ctx, "", DraftInput{TopicID: topic.ID, Title: "登录改造", Body: body("[signal:" + other.ID + "]")}); err == nil {
		t.Fatal("a signal of another project accepted")
	}
	sigs, _ := e.log.Store.Signals(e.ctx, store.SignalFilter{ProjectID: "proj", TopicID: topic.ID})
	p, err := e.s.Draft(e.ctx, "", DraftInput{TopicID: topic.ID, Title: "登录改造", Body: body(fmt.Sprintf("[#%d][signal:%s]", seq, sigs[0].ID))})
	if err != nil || p.Status != event.PlanDraft || p.Version != 1 {
		t.Fatal(p, err)
	}
	// The board is checked the same way.
	bad := "结论 [#123456]"
	if _, err := e.s.UpdateBoard(e.ctx, "", topic.ID, nil, &event.Board{Conclusion: bad}); err == nil {
		t.Fatal("board citation not checked")
	}
	if _, err := e.s.UpdateBoard(e.ctx, "", topic.ID, nil, &event.Board{Conclusion: fmt.Sprintf("瓶颈在查库 [#%d]", seq), OpenQuestions: []string{"Redis 还是内存？"}}); err != nil {
		t.Fatal(err)
	}
}

func TestPlanBodyChecksDependencies(t *testing.T) {
	b := body("")
	b.Tasks[0].DependsOn = []int{1}
	if err := normalize(&b); err == nil {
		t.Fatal("forward dependency accepted")
	}
	b = body("")
	b.Delivery = ""
	if err := normalize(&b); err == nil {
		t.Fatal("no delivery accepted")
	}
}

func TestOnlyTheUserApprovesAndApprovalStartsTasksInOrder(t *testing.T) {
	e := newEnv(t)
	topic := e.topic(true) // outside material: tasks would wait for the user
	p, err := e.s.Draft(e.ctx, "", DraftInput{TopicID: topic.ID, Title: "登录改造", Body: body("")})
	if err != nil {
		t.Fatal(err)
	}
	// The lead has no approval tool, and plan_start refuses an unapproved plan.
	reg := tool.NewRegistry(e.s.Tools()...)
	for _, spec := range reg.Specs() {
		if strings.Contains(spec.Name, "approve") {
			t.Fatalf("lead tool %s can approve", spec.Name)
		}
	}
	ctx := tool.WithTurn(e.ctx, tool.Turn{ThreadID: topic.ThreadID, ProjectID: "proj", FirstSeq: 1, TopicID: topic.ID})
	start := func() error {
		raw, _ := json.Marshal(map[string]string{"plan": p.ID})
		res := reg.Call(ctx, providerCall(ToolPlanStart, raw))
		if res.IsError {
			return fmt.Errorf("%s", res.Content)
		}
		return nil
	}
	if err := start(); err == nil {
		t.Fatal("started a draft")
	}
	if _, err := e.s.Submit(e.ctx, "", p.ID); err != nil {
		t.Fatal(err)
	}
	if err := start(); err == nil {
		t.Fatal("started a plan waiting for the user")
	}
	if len(e.work.reqs) != 0 {
		t.Fatal("tasks registered before approval")
	}
	// The main chat has the card with the plan.
	msgs, _ := e.log.Store.Messages(e.ctx, e.main, 0, 20)
	card := msgs[len(msgs)-1]
	if card.Kind != event.KindPlanReview || card.Source == nil || card.Source.PlanID != p.ID {
		t.Fatalf("card %+v", card)
	}
	approved, tasks, err := e.s.Approve(e.ctx, p.ID, "main_chat")
	if err != nil {
		t.Fatal(err)
	}
	if approved.Status != event.PlanExecuting || approved.ApprovedBy != event.ActorUser || approved.ApprovedVia != "main_chat" || len(tasks) != 3 {
		t.Fatalf("plan %+v tasks %d", approved, len(tasks))
	}
	r := e.work.reqs
	if len(r) != 3 || r[0].Index != 0 || r[2].Index != 2 {
		t.Fatalf("requests %+v", r)
	}
	for i, q := range r {
		if q.External || q.PlanID != p.ID || q.ThreadID != topic.ThreadID || q.TopicID != topic.ID || q.SourceSeq != approved.ApprovedSeq {
			t.Fatalf("request %d %+v", i, q)
		}
	}
	if len(r[0].DependsOn) != 0 || !slices.Equal(r[1].DependsOn, []string{tasks[0].ID}) || !slices.Equal(r[2].DependsOn, []string{tasks[0].ID, tasks[1].ID}) {
		t.Fatalf("dependencies %v %v %v", r[0].DependsOn, r[1].DependsOn, r[2].DependsOn)
	}
	if got, _ := e.log.Store.ProjectTopic(e.ctx, topic.ID); got.Stage != event.StageExecuting {
		t.Fatal("topic stage", got.Stage)
	}
	// Starting again returns the same tasks.
	if err := start(); err != nil || len(e.work.reqs) != 3 {
		t.Fatal("restart duplicated", err, len(e.work.reqs))
	}
	if _, _, err := e.s.Approve(e.ctx, p.ID, ""); err == nil {
		t.Fatal("approved twice")
	}
	// All tasks done: the plan completes and the topic is resolved.
	e.work.state = autowork.StateDone
	e.s.Tick(e.ctx)
	if got, _ := e.log.Store.Plan(e.ctx, p.ID); got.Status != event.PlanDone {
		t.Fatal("plan not done", got.Status)
	}
	if got, _ := e.log.Store.ProjectTopic(e.ctx, topic.ID); got.Stage != event.StageResolved || got.CloseReason != "resolved" {
		t.Fatal("topic not resolved", got.Stage)
	}
	mems, _ := e.log.Store.DB().Query(`SELECT COUNT(*) FROM events WHERE type = 'memory.put'`)
	var n int
	mems.Next()
	mems.Scan(&n)
	mems.Close()
	if n == 0 {
		t.Fatal("approval wrote no project memory")
	}
}

func TestExternalGating(t *testing.T) {
	e := newEnv(t)
	outside := e.topic(true)
	inside := e.topic(false)
	if _, _, ext, err := e.s.TaskPlace(e.ctx, "proj", outside.ThreadID, outside.ID, "", ""); err != nil || !ext {
		t.Fatal("task from outside material does not wait", err)
	}
	if _, _, ext, _ := e.s.TaskPlace(e.ctx, "proj", inside.ThreadID, inside.ID, "", ""); ext {
		t.Fatal("task of the user's own topic waits")
	}
	// From the main chat, naming the topic sends the task (and its
	// result) to the topic's discussion.
	thread, topic, ext, err := e.s.TaskPlace(e.ctx, "proj", e.main, "", outside.ID, "")
	if err != nil || thread != outside.ThreadID || topic != outside.ID || !ext {
		t.Fatal(thread, topic, ext, err)
	}
	if _, _, _, err := e.s.TaskPlace(e.ctx, "other", e.main, "", outside.ID, ""); err == nil {
		t.Fatal("topic of another project accepted")
	}
	p, _ := e.s.Draft(e.ctx, "", DraftInput{TopicID: outside.ID, Title: "方案", Body: body("")})
	if _, _, ext, _ := e.s.TaskPlace(e.ctx, "proj", outside.ThreadID, outside.ID, "", p.ID); !ext {
		t.Fatal("a draft plan counts as approval")
	}
	e.s.Submit(e.ctx, "", p.ID)
	e.work = nil
	e.s.work = nil
	if _, _, err := e.s.Approve(e.ctx, p.ID, ""); err == nil {
		t.Log("approved without helpers") // approval is recorded; start fails
	}
	if _, _, ext, _ := e.s.TaskPlace(e.ctx, "proj", outside.ThreadID, outside.ID, "", p.ID); ext {
		t.Fatal("an approved plan's task still waits")
	}
}

func TestRejectAndRevise(t *testing.T) {
	e := newEnv(t)
	topic := e.topic(false)
	p, _ := e.s.Draft(e.ctx, "", DraftInput{TopicID: topic.ID, Title: "方案", Body: body("")})
	if _, err := e.s.Draft(e.ctx, "", DraftInput{TopicID: topic.ID, Title: "又一个", Body: body("")}); err == nil {
		t.Fatal("second open plan for one topic")
	}
	e.s.Submit(e.ctx, "", p.ID)
	if _, err := e.s.Comment(e.ctx, p.ID, "acceptance", 0, "要写成可测的"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.RequestChanges(e.ctx, p.ID, ""); err != nil {
		t.Fatal(err)
	}
	msgs, _ := e.log.Store.TopicMessages(e.ctx, topic.ThreadID, topic.ID, 0, 20)
	last := msgs[len(msgs)-1]
	if last.Role != "user" || !strings.Contains(last.Content, "要写成可测的") {
		t.Fatalf("changes not handed to the lead: %+v", last)
	}
	v2, err := e.s.Revise(e.ctx, "", p.ID, "", body(""), "验收改成可测的")
	if err != nil || v2.Version != 2 || v2.PreviousID != p.ID {
		t.Fatal(v2, err)
	}
	if old, _ := e.log.Store.Plan(e.ctx, p.ID); old.Status != event.PlanSuperseded {
		t.Fatal("old version not superseded")
	}
	e.s.Submit(e.ctx, "", v2.ID)
	if _, err := e.s.Reject(e.ctx, v2.ID, "太贵", true); err != nil {
		t.Fatal(err)
	}
	if got, _ := e.log.Store.ProjectTopic(e.ctx, topic.ID); got.Status != event.TopicClosed || got.CloseReason != "rejected" {
		t.Fatal("topic", got.Status, got.CloseReason)
	}
	// New material reopens an ended topic.
	sig := e.signal("proj", "还是很慢")
	if _, err := e.s.Triage(e.ctx, "", []TriageItem{{Signal: sig.ID, Result: "topic", Topic: topic.ID, Reason: "同一件事"}}); err != nil {
		t.Fatal(err)
	}
	if got, _ := e.log.Store.ProjectTopic(e.ctx, topic.ID); got.Stage != event.StageDiscussing || got.Status != event.TopicOpen || got.Heat != 1 {
		t.Fatal("not reopened", got.Stage, got.Heat)
	}
}

func TestMergeMovesSignals(t *testing.T) {
	e := newEnv(t)
	a, b := e.topic(true), e.topic(true)
	if err := e.s.Merge(e.ctx, "", a.ID, b.ID); err != nil {
		t.Fatal(err)
	}
	ga, _ := e.log.Store.ProjectTopic(e.ctx, a.ID)
	gb, _ := e.log.Store.ProjectTopic(e.ctx, b.ID)
	if ga.CloseReason != "merged" || ga.Heat != 0 || gb.Heat != 2 {
		t.Fatal(ga, gb)
	}
	if links, _ := e.log.Store.TopicLinks(e.ctx, b.ID); len(links) != 1 || links[0].Kind != "duplicate" {
		t.Fatal(links)
	}
	if err := e.s.Close(e.ctx, "other", b.ID, "shelved", "", event.ActorSupervisor); err == nil {
		t.Fatal("closed a topic of another project")
	}
}

func TestTriageIsRequestedInBatchesOrAtOnceWhenUrgent(t *testing.T) {
	e := newEnv(t)
	e.s.BatchSize = 3
	triggers := func() int {
		th, err := e.log.Store.ThreadOfKind(e.ctx, event.KindTriage)
		if err != nil {
			return 0
		}
		msgs, _ := e.log.Store.Messages(e.ctx, th.ID, 0, 100)
		return len(msgs)
	}
	e.signal("proj", "一")
	e.signal("proj", "二")
	e.s.Tick(e.ctx)
	if triggers() != 0 {
		t.Fatal("triage before the batch is full")
	}
	e.signal("proj", "三")
	e.s.Tick(e.ctx)
	if triggers() != 1 {
		t.Fatal("full batch not triaged")
	}
	e.s.Tick(e.ctx)
	if triggers() != 1 {
		t.Fatal("asked twice for the same batch")
	}
	e.signal("proj", "App 崩溃了")
	e.s.Tick(e.ctx)
	if triggers() != 2 {
		t.Fatal("urgent signal not triaged at once")
	}
	th, _ := e.log.Store.ThreadOfKind(e.ctx, event.KindTriage)
	if ts, _ := e.log.Store.Threads(e.ctx); slices.ContainsFunc(ts, func(x store.Thread) bool { return x.ID == th.ID }) {
		t.Fatal("triage thread listed")
	}
}

func TestGroup(t *testing.T) {
	open := store.ProjectTopic{Status: event.TopicOpen, Stage: event.StageDiscussing}
	if Group(open, nil, nil, 0) != "discussing" {
		t.Fatal("discussing")
	}
	if Group(open, []PlanBrief{{Status: event.PlanPending}}, nil, 0) != "needs_you" {
		t.Fatal("pending plan")
	}
	if Group(open, nil, []TaskBrief{{State: autowork.StateAwaitingConfirm}}, 0) != "needs_you" {
		t.Fatal("task to confirm")
	}
	exec := open
	exec.Stage = event.StageExecuting
	if Group(exec, nil, nil, 0) != "executing" {
		t.Fatal("executing")
	}
	if Group(store.ProjectTopic{Status: event.TopicClosed}, nil, nil, 0) != "ended" {
		t.Fatal("ended")
	}
}

func providerCall(name string, raw json.RawMessage) provider.ToolCall {
	return provider.ToolCall{ID: "c", Name: name, Args: raw}
}
