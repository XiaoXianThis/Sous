package plans

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"unicode/utf8"

	"github.com/XiaoXianThis/Sous/apps/core/internal/autowork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/ids"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

// MaxPlanTasks bounds how many tasks a plan splits into.
const MaxPlanTasks = 16

var taskKinds = map[string]bool{"dev": true, "review": true, "research": true, "repro": true, "proto": true}

var deliveries = map[string]string{"branch": "建分支", "merge": "自动合并", "pr": "推送并开 PR"}

// Sections are the plan body's fields a comment may point at.
var Sections = []string{"problem", "approach", "out_of_scope", "acceptance", "risks", "tasks", "delivery"}

// normalize trims a body and checks its fixed sections.
func normalize(b *event.PlanBody) error {
	b.Problem, b.Approach, b.OutOfScope, b.Risks, b.Delivery = strings.TrimSpace(b.Problem), strings.TrimSpace(b.Approach), strings.TrimSpace(b.OutOfScope), strings.TrimSpace(b.Risks), strings.TrimSpace(b.Delivery)
	switch {
	case b.Problem == "" || b.Approach == "" || b.OutOfScope == "" || b.Risks == "":
		return refuse("方案的 要解决什么、做法、不做什么、风险和回滚 都要写")
	case utf8.RuneCountInString(b.Problem+b.Approach+b.OutOfScope+b.Risks) > 12000:
		return refuse("方案正文太长；要点式描述，不贴大段代码")
	case deliveries[b.Delivery] == "":
		return refuse("交付方式只能是 branch / merge / pr")
	case len(b.Tasks) == 0 || len(b.Tasks) > MaxPlanTasks:
		return refuse("任务拆分要有 1 到 %d 个任务", MaxPlanTasks)
	}
	acc := []string{}
	for _, a := range b.Acceptance {
		if a = strings.TrimSpace(a); a != "" {
			if utf8.RuneCountInString(a) > 500 {
				return refuse("每条验收标准最多 500 字")
			}
			acc = append(acc, a)
		}
	}
	if len(acc) == 0 || len(acc) > 30 {
		return refuse("验收标准要有 1 到 30 条可以检查的条目")
	}
	b.Acceptance = acc
	for i := range b.Tasks {
		t := &b.Tasks[i]
		t.Kind, t.Title, t.Goal, t.Acceptance = strings.TrimSpace(t.Kind), strings.TrimSpace(t.Title), strings.TrimSpace(t.Goal), strings.TrimSpace(t.Acceptance)
		switch {
		case !taskKinds[t.Kind]:
			return refuse("任务 %d 的类型只能是 dev / review / research / repro / proto", i)
		case t.Title == "" || utf8.RuneCountInString(t.Title) > 80 || t.Goal == "" || utf8.RuneCountInString(t.Goal) > 4000 || t.Acceptance == "" || utf8.RuneCountInString(t.Acceptance) > 2000:
			return refuse("任务 %d 要有标题（80 字内）、目标和验收标准", i)
		}
		seen := map[int]bool{}
		for _, d := range t.DependsOn {
			// Dependencies point back, so the order is a topological one
			// and there are no cycles.
			if d < 0 || d >= i || seen[d] {
				return refuse("任务 %d 的 depends_on 只能写排在它前面的任务序号（从 0 开始）", i)
			}
			seen[d] = true
		}
	}
	return nil
}

func bodyTexts(b event.PlanBody) []string {
	out := []string{b.Problem, b.Approach, b.OutOfScope, b.Risks}
	out = append(out, b.Acceptance...)
	for _, t := range b.Tasks {
		out = append(out, t.Goal, t.Acceptance)
	}
	return out
}

// DraftInput starts a plan.
type DraftInput struct {
	TopicID       string
	Title         string
	Body          event.PlanBody
	TopicIDs      []string // further topics the plan addresses
	PredecessorID string   // a follow-up plan's earlier plan
}

func (s *Service) planTopics(ctx context.Context, scope, primary string, more []string) ([]store.ProjectTopic, error) {
	t, err := s.topicFor(ctx, scope, primary)
	if err != nil {
		return nil, err
	}
	out := []store.ProjectTopic{t}
	for _, id := range more {
		if id == t.ID {
			continue
		}
		o, err := s.topicFor(ctx, scope, id)
		if err != nil {
			return nil, err
		}
		if o.ProjectID != t.ProjectID {
			return nil, refuse("方案的话题要属于同一项目")
		}
		out = append(out, o)
	}
	return out, nil
}

// Draft writes version 1 of a plan.
func (s *Service) Draft(ctx context.Context, scope string, in DraftInput) (store.Plan, error) {
	in.Title = strings.TrimSpace(in.Title)
	if in.Title == "" || utf8.RuneCountInString(in.Title) > 80 {
		return store.Plan{}, refuse("方案标题不能为空，最多 80 字")
	}
	topics, err := s.planTopics(ctx, scope, in.TopicID, in.TopicIDs)
	if err != nil {
		return store.Plan{}, err
	}
	t := topics[0]
	if t.Status == event.TopicClosed && t.CloseReason != "resolved" {
		return store.Plan{}, refuse("话题已经结束，有新情况时先重新讨论")
	}
	if in.PredecessorID != "" {
		p, err := s.st().Plan(ctx, in.PredecessorID)
		if err != nil || p.ProjectID != t.ProjectID {
			return store.Plan{}, refuse("前序方案不存在或不属于这个项目")
		}
	}
	if open, err := s.st().Plans(ctx, store.PlanFilter{TopicID: t.ID}); err == nil {
		for _, p := range open {
			if p.TopicID == t.ID && (p.Status == event.PlanDraft || p.Status == event.PlanPending) {
				return store.Plan{}, refuse("这个话题已经有一份没定的方案《%s》v%d（%s）；用 plan_revise 修改它", p.Title, p.Version, p.ID)
			}
		}
	}
	if err := normalize(&in.Body); err != nil {
		return store.Plan{}, err
	}
	if err := s.checkCitations(ctx, t.ProjectID, topics, bodyTexts(in.Body)...); err != nil {
		return store.Plan{}, err
	}
	var more []string
	for _, o := range topics[1:] {
		more = append(more, o.ID)
	}
	id := ids.New()
	ev := event.New(event.PlanDrafted, event.ActorSupervisor, t.ThreadID, event.PlanPayload{
		PlanID: id, ProjectID: t.ProjectID, TopicID: t.ID, TopicIDs: more, PredecessorID: in.PredecessorID, Version: 1, Title: in.Title, Body: in.Body,
	})
	if _, err := s.log.Append(ctx, ev); err != nil {
		return store.Plan{}, err
	}
	return s.st().Plan(ctx, id)
}

// planFor loads a plan the scope may touch.
func (s *Service) planFor(ctx context.Context, scope, id string) (store.Plan, error) {
	p, err := s.st().Plan(ctx, strings.TrimSpace(id))
	if err != nil {
		return p, refuse("没有这个方案：%s", id)
	}
	if scope != "" && p.ProjectID != scope {
		return p, refuse("这个方案不属于本项目")
	}
	return p, nil
}

// Revise writes the next version of a plan; the old one is superseded. A
// revised plan is a draft again and needs plan_submit.
func (s *Service) Revise(ctx context.Context, scope, id, title string, body event.PlanBody, note string) (store.Plan, error) {
	old, err := s.planFor(ctx, scope, id)
	if err != nil {
		return old, err
	}
	switch old.Status {
	case event.PlanDraft, event.PlanPending, event.PlanRejectedSt:
	default:
		return old, refuse("这一版已经%s，不能再修订", planStateText(old.Status))
	}
	if title = strings.TrimSpace(title); title == "" {
		title = old.Title
	}
	note = strings.TrimSpace(note)
	if utf8.RuneCountInString(title) > 80 || note == "" || utf8.RuneCountInString(note) > 1000 {
		return old, refuse("修订要写明改了什么（note，1000 字内），标题最多 80 字")
	}
	topics, err := s.planTopics(ctx, scope, old.TopicID, old.TopicIDs)
	if err != nil {
		return old, err
	}
	if err := normalize(&body); err != nil {
		return old, err
	}
	if err := s.checkCitations(ctx, old.ProjectID, topics, append(bodyTexts(body), note)...); err != nil {
		return old, err
	}
	var more []string
	for _, o := range topics[1:] {
		more = append(more, o.ID)
	}
	nid := ids.New()
	ev := event.New(event.PlanRevised, event.ActorSupervisor, topics[0].ThreadID, event.PlanPayload{
		PlanID: nid, ProjectID: old.ProjectID, TopicID: old.TopicID, TopicIDs: more, PreviousID: old.ID, PredecessorID: old.PredecessorID,
		Version: old.Version + 1, Title: title, Body: body, Note: note,
	})
	if _, err := s.appendPlan(ctx, old.ID, ev); err != nil {
		return old, err
	}
	return s.st().Plan(ctx, nid)
}

// Submit hands a draft to the user: a card in the topic and in the main
// conversation.
func (s *Service) Submit(ctx context.Context, scope, id string) (store.Plan, error) {
	p, err := s.planFor(ctx, scope, id)
	if err != nil {
		return p, err
	}
	if p.Status != event.PlanDraft {
		return p, refuse("只有草稿可以提交（现在是%s）", planStateText(p.Status))
	}
	t, err := s.st().ProjectTopic(ctx, p.TopicID)
	if err != nil {
		return p, err
	}
	main, err := s.log.EnsureMainThread(ctx)
	if err != nil {
		return p, err
	}
	text := fmt.Sprintf("方案待确认：《%s》v%d（%d 个任务，%s）", p.Title, p.Version, len(p.Body.Tasks), deliveries[p.Body.Delivery])
	src := &event.MessageSource{PlanID: p.ID, ProjectID: p.ProjectID, TopicRef: t.ID, Version: p.Version}
	evs := []event.Event{
		event.New(event.PlanSubmitted, event.ActorSupervisor, t.ThreadID, event.PlanActionPayload{PlanID: p.ID}),
		event.New(event.MessageAssistant, event.ActorSupervisor, t.ThreadID, event.MessagePayload{MessageID: ids.New(), Kind: event.KindPlanReview, TopicID: t.ID, Content: text, Source: src}),
		event.New(event.MessageAssistant, event.ActorSupervisor, main, event.MessagePayload{MessageID: ids.New(), Kind: event.KindPlanReview, Content: text, Source: src}),
	}
	if _, err := s.appendPlan(ctx, p.ID, evs...); err != nil {
		return p, err
	}
	return s.st().Plan(ctx, p.ID)
}

// Approve records the user's approval and starts the plan's tasks. Only
// the user's HTTP action calls it; the lead has no tool for it.
func (s *Service) Approve(ctx context.Context, id, via string) (store.Plan, []autowork.TaskView, error) {
	p, err := s.st().Plan(ctx, id)
	if err != nil {
		return p, nil, refuse("没有这个方案")
	}
	if p.Status != event.PlanPending {
		return p, nil, refuse("这一版方案%s，不能通过", planStateText(p.Status))
	}
	if via != "main_chat" {
		via = "plan_page"
	}
	t, err := s.st().ProjectTopic(ctx, p.TopicID)
	if err != nil {
		return p, nil, err
	}
	who := "你"
	if via == "main_chat" {
		who = "你在主对话中"
	}
	evs := []event.Event{
		event.New(event.PlanApproved, event.ActorUser, t.ThreadID, event.PlanActionPayload{PlanID: p.ID, Via: via}),
		event.New(event.MessageAssistant, event.ActorSupervisor, t.ThreadID, event.MessagePayload{
			MessageID: ids.New(), Kind: event.KindPlanStatus, TopicID: t.ID, Content: fmt.Sprintf("方案《%s》v%d 已由%s确认通过。", p.Title, p.Version, who),
			Source: &event.MessageSource{PlanID: p.ID, ProjectID: p.ProjectID, TopicRef: t.ID, Version: p.Version},
		}),
	}
	if m, ok := s.memory(ctx, t, fmt.Sprintf("决定按方案《%s》做：%s；不做：%s", p.Title, clip(p.Body.Approach, 240), clip(p.Body.OutOfScope, 160))); ok {
		evs = append(evs, m)
	}
	if _, err := s.appendPlan(ctx, p.ID, evs...); err != nil {
		return p, nil, err
	}
	tasks, err := s.Start(ctx, "", p.ID)
	p, _ = s.st().Plan(ctx, p.ID)
	return p, tasks, err
}

// Reject turns a plan down; the topic goes back to discussion or ends.
func (s *Service) Reject(ctx context.Context, id, reason string, closeTopic bool) (store.Plan, error) {
	p, err := s.st().Plan(ctx, id)
	if err != nil {
		return p, refuse("没有这个方案")
	}
	if p.Status != event.PlanPending && p.Status != event.PlanDraft {
		return p, refuse("这一版方案%s，不能否决", planStateText(p.Status))
	}
	reason = strings.TrimSpace(reason)
	if utf8.RuneCountInString(reason) > 500 {
		return p, refuse("原因最多 500 字")
	}
	t, err := s.st().ProjectTopic(ctx, p.TopicID)
	if err != nil {
		return p, err
	}
	text := fmt.Sprintf("你否决了方案《%s》v%d。", p.Title, p.Version)
	if reason != "" {
		text += "原因：" + reason
	}
	evs := []event.Event{
		// A user message: the lead reads it in the topic and carries on. It
		// goes first, so it does not reopen a topic the rejection ends.
		event.New(event.MessageUser, event.ActorUser, t.ThreadID, event.MessagePayload{MessageID: ids.New(), TopicID: t.ID, Content: text}),
		event.New(event.PlanRejected, event.ActorUser, t.ThreadID, event.PlanActionPayload{PlanID: p.ID, Reason: reason, CloseTopic: closeTopic}),
	}
	if closeTopic {
		if m, ok := s.memory(ctx, t, fmt.Sprintf("话题「%s」未通过（否决了方案《%s》）：%s", t.Title, p.Title, firstNonEmpty(reason, "没有写原因"))); ok {
			evs = append(evs, m)
		}
	}
	if _, err := s.appendPlan(ctx, p.ID, evs...); err != nil {
		return p, err
	}
	return s.st().Plan(ctx, p.ID)
}

// Comment adds the user's comment on one paragraph of a plan.
func (s *Service) Comment(ctx context.Context, id, section string, index int, text string) (store.PlanComment, error) {
	p, err := s.st().Plan(ctx, id)
	if err != nil {
		return store.PlanComment{}, refuse("没有这个方案")
	}
	text = strings.TrimSpace(text)
	ok := false
	for _, sec := range Sections {
		ok = ok || sec == section
	}
	if !ok || index < 0 || index > 100 || text == "" || utf8.RuneCountInString(text) > 2000 {
		return store.PlanComment{}, refuse("评论要指向一个栏目，内容 1 到 2000 字")
	}
	cid := ids.New()
	t, _ := s.st().ProjectTopic(ctx, p.TopicID)
	if _, err := s.log.Append(ctx, event.New(event.PlanCommented, event.ActorUser, t.ThreadID, event.PlanCommentPayload{PlanID: p.ID, CommentID: cid, Section: section, Index: index, Text: text})); err != nil {
		return store.PlanComment{}, err
	}
	cs, err := s.st().PlanComments(ctx, p.ID)
	for _, c := range cs {
		if c.ID == cid {
			return c, nil
		}
	}
	return store.PlanComment{}, err
}

var sectionNames = map[string]string{"problem": "要解决什么", "approach": "做法", "out_of_scope": "不做什么", "acceptance": "验收标准", "risks": "风险和回滚", "tasks": "任务拆分", "delivery": "交付方式"}

// RequestChanges hands the user's comments (and an optional note) to the
// lead as a user message in the topic, which wakes it to revise.
func (s *Service) RequestChanges(ctx context.Context, id, note string) (store.Plan, error) {
	p, err := s.st().Plan(ctx, id)
	if err != nil {
		return p, refuse("没有这个方案")
	}
	if p.Status != event.PlanPending && p.Status != event.PlanDraft {
		return p, refuse("这一版方案%s，不能再改", planStateText(p.Status))
	}
	cs, err := s.st().PlanComments(ctx, p.ID)
	if err != nil {
		return p, err
	}
	note = strings.TrimSpace(note)
	if len(cs) == 0 && note == "" {
		return p, refuse("先写下要改的地方")
	}
	if utf8.RuneCountInString(note) > 2000 {
		return p, refuse("说明最多 2000 字")
	}
	var b strings.Builder
	fmt.Fprintf(&b, "请按这些意见修订方案《%s》v%d（%s），改完用 plan_revise 出新版本再提交：", p.Title, p.Version, p.ID)
	for _, c := range cs {
		fmt.Fprintf(&b, "\n- 【%s", sectionNames[c.Section])
		if c.Section == "acceptance" || c.Section == "tasks" {
			fmt.Fprintf(&b, " 第 %d 条", c.Index+1)
		}
		fmt.Fprintf(&b, "】%s", c.Text)
	}
	if note != "" {
		b.WriteString("\n- " + note)
	}
	t, err := s.st().ProjectTopic(ctx, p.TopicID)
	if err != nil {
		return p, err
	}
	if _, err := s.log.Append(ctx, event.New(event.MessageUser, event.ActorUser, t.ThreadID, event.MessagePayload{MessageID: ids.New(), TopicID: t.ID, Content: b.String()})); err != nil {
		return p, err
	}
	return p, nil
}

// Start turns an approved plan into helper tasks, in order, with the
// plan's dependencies mapped to task ids. The user's approval is the
// confirmation outside material needs, so the tasks start without
// another one. Calling it again returns the same tasks.
func (s *Service) Start(ctx context.Context, scope, id string) ([]autowork.TaskView, error) {
	p, err := s.planFor(ctx, scope, id)
	if err != nil {
		return nil, err
	}
	if p.Status != event.PlanApprovedSt && p.Status != event.PlanExecuting {
		return nil, refuse("方案《%s》v%d %s；只有老板通过的方案才能开始执行", p.Title, p.Version, planStateText(p.Status))
	}
	if p.ApprovedBy != event.ActorUser || p.ApprovedSeq <= 0 {
		return nil, refuse("方案没有老板的确认记录")
	}
	if s.st().BotChatEnabled() {
		if work, ok := s.work.(interface {
			StartApprovedPlan(context.Context, string) ([]autowork.TaskView, error)
		}); ok {
			return work.StartApprovedPlan(ctx, p.ID)
		}
		return nil, errNoWork
	}
	if s.work == nil {
		return nil, errNoWork
	}
	t, err := s.st().ProjectTopic(ctx, p.TopicID)
	if err != nil {
		return nil, err
	}
	var out []autowork.TaskView
	byIndex := make([]string, len(p.Body.Tasks))
	for i, task := range p.Body.Tasks {
		deps := []string{}
		for _, d := range task.DependsOn {
			deps = append(deps, byIndex[d])
		}
		acceptance := task.Acceptance
		if task.Kind == "review" || task.Kind == "dev" {
			acceptance += "\n\n方案的验收标准：\n- " + strings.Join(p.Body.Acceptance, "\n- ")
		}
		v, err := s.work.Execute(ctx, autowork.Request{
			ThreadID: t.ThreadID, TopicID: t.ID, ProjectID: p.ProjectID,
			SourceSeq: p.ApprovedSeq, Index: i,
			Title: task.Title, Goal: task.Goal + "\n\n（来自方案《" + p.Title + "》，交付方式：" + deliveries[p.Body.Delivery] + "）", Acceptance: clip(stripRefs(acceptance), 3900),
			Kind: task.Kind, PlanID: p.ID, DependsOn: deps, External: false,
		})
		if err != nil {
			return out, fmt.Errorf("任务 %d「%s」没能登记：%w", i, task.Title, err)
		}
		byIndex[i] = v.ID
		out = append(out, v)
	}
	if p.Status == event.PlanApprovedSt {
		evs := []event.Event{
			event.New(event.PlanStarted, event.ActorSupervisor, t.ThreadID, event.PlanActionPayload{PlanID: p.ID, TaskIDs: byIndex}),
			event.New(event.MessageAssistant, event.ActorSupervisor, t.ThreadID, event.MessagePayload{
				MessageID: ids.New(), Kind: event.KindPlanStatus, TopicID: t.ID, Content: fmt.Sprintf("方案《%s》开始执行：%d 个任务。", p.Title, len(out)),
				Source: &event.MessageSource{PlanID: p.ID, ProjectID: p.ProjectID, TopicRef: t.ID, Version: p.Version},
			}),
		}
		if _, err := s.log.Append(ctx, evs...); err != nil {
			return out, err
		}
	}
	return out, nil
}

// complete marks executing plans whose tasks all finished well as done,
// resolves the topic and says so in the main conversation.
func (s *Service) complete(ctx context.Context) {
	if s.work == nil {
		return
	}
	plans, err := s.st().Plans(ctx, store.PlanFilter{Status: event.PlanExecuting})
	if err != nil {
		return
	}
	for _, p := range plans {
		if len(p.TaskIDs) == 0 {
			continue
		}
		tasks, err := s.work.List(ctx, p.ProjectID, false)
		if err != nil {
			continue
		}
		state := map[string]string{}
		for _, v := range tasks {
			state[v.ID] = v.State
		}
		done := true
		for _, id := range p.TaskIDs {
			if st := state[id]; st != autowork.StateDone && st != autowork.StateMerged {
				done = false
			}
		}
		if !done {
			continue
		}
		t, err := s.st().ProjectTopic(ctx, p.TopicID)
		if err != nil {
			continue
		}
		main, err := s.log.EnsureMainThread(ctx)
		if err != nil {
			return
		}
		text := fmt.Sprintf("方案《%s》已完成：%d 个任务都通过了验收，话题「%s」已解决。", p.Title, len(p.TaskIDs), t.Title)
		src := &event.MessageSource{PlanID: p.ID, ProjectID: p.ProjectID, TopicRef: t.ID, Version: p.Version}
		evs := []event.Event{
			event.New(event.PlanCompleted, event.ActorSupervisor, t.ThreadID, event.PlanActionPayload{PlanID: p.ID}),
			event.New(event.MessageAssistant, event.ActorSupervisor, t.ThreadID, event.MessagePayload{MessageID: ids.New(), Kind: event.KindPlanStatus, TopicID: t.ID, Content: text, Source: src}),
			event.New(event.MessageAssistant, event.ActorSupervisor, main, event.MessagePayload{MessageID: ids.New(), Kind: event.KindTopicDone, Content: text, Source: src}),
		}
		if _, err := s.appendPlan(ctx, p.ID, evs...); err != nil {
			slog.Warn("plans: complete", "plan", p.ID, "err", err)
		}
	}
}

func planStateText(st string) string {
	switch st {
	case event.PlanDraft:
		return "还是草稿"
	case event.PlanPending:
		return "在等老板确认"
	case event.PlanApprovedSt:
		return "已通过"
	case event.PlanExecuting:
		return "在执行中"
	case event.PlanDone:
		return "已完成"
	case event.PlanRejectedSt:
		return "被否决了"
	case event.PlanSuperseded:
		return "被新版本取代了"
	}
	return st
}

// appendPlan mirrors the user's outstanding decision after the authoritative
// plan change, in the same transaction. Legacy mode writes only legacy events.
func (s *Service) appendPlan(ctx context.Context, id string, evs ...event.Event) ([]event.Event, error) {
	if !s.st().BotChatEnabled() {
		return s.log.Append(ctx, evs...)
	}
	return s.log.Write(ctx, func(w *store.Writer) error {
		for _, ev := range evs {
			if ev.Type == event.PlanApproved || ev.Type == event.PlanRejected || ev.Type == event.PlanCompleted || ev.Type == event.PlanSubmitted || ev.Type == event.PlanRevised {
				var status string
				if err := w.Tx().QueryRowContext(ctx, `SELECT status FROM plans WHERE id=?`, id).Scan(&status); err != nil {
					return err
				}
				switch ev.Type {
				case event.PlanApproved:
					if status != event.PlanPending {
						return refuse("这一版方案已不再等待确认")
					}
				case event.PlanRevised:
					if status != event.PlanDraft && status != event.PlanPending && status != event.PlanRejectedSt {
						return refuse("这一版方案已不能修订")
					}
				case event.PlanRejected:
					if status != event.PlanPending && status != event.PlanDraft {
						return refuse("这一版方案已不能否决")
					}
				case event.PlanSubmitted:
					if status != event.PlanDraft {
						return refuse("只有草稿可以提交")
					}
				case event.PlanCompleted:
					if status != event.PlanExecuting {
						return refuse("这一版方案已不再执行")
					}
				}
			}
			if _, err := w.Append(ev); err != nil {
				return err
			}
		}
		router := botchat.Router{}
		return router.SyncPlanTodo(ctx, w, id)
	})
}
