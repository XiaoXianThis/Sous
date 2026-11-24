package supervisor

import (
	"context"
	"log/slog"
	"slices"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/ids"
	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

// The resident lead (decision D6, Options.Lead) reuses the turn loop with
// three differences: a turn takes every unanswered message of the thread,
// whatever topic it is in, and answers it once; there are no topic or
// meeting tools; and a turn with nothing to say is silent.

// mergeTopics folds the waiting topics into one. The reply goes to the
// topic of the newest human message (else the newest input), so it shows
// next to what the user wrote last.
func mergeTopics(waiting []pendingTopic, msgs []store.Message) pendingTopic {
	out := waiting[0]
	out.MsgIDs = nil
	pending := map[string]bool{}
	for _, w := range waiting {
		out.Oldest = min(out.Oldest, w.Oldest)
		out.Newest = max(out.Newest, w.Newest)
		out.MsgIDs = append(out.MsgIDs, w.MsgIDs...)
		pending[w.ID] = true
	}
	answered := answers(msgs)
	var human, any int64
	for _, m := range msgs {
		if m.Role != "user" || m.Kind == event.KindDM || m.Seq <= answered[m.TopicID] || !pending[m.TopicID] {
			continue
		}
		if m.Seq > any {
			any = m.Seq
			if human == 0 {
				out.ID = m.TopicID
			}
		}
		if m.Kind != event.KindTrigger && m.Seq > human {
			human = m.Seq
			out.ID = m.TopicID
		}
	}
	return out
}

// humanPending reports whether the user wrote something no reply covers.
func humanPending(msgs []store.Message) bool {
	answered := answers(msgs)
	for _, m := range msgs {
		if m.Role == "user" && m.Kind != event.KindTrigger && m.Kind != event.KindDM && m.Seq > answered[m.TopicID] {
			return true
		}
	}
	return false
}

// historyFor is the history a turn sees: the lead sees the whole thread,
// the supervisor the history of one topic (forTopic).
func (s *Supervisor) historyFor(msgs []store.Message, topic string) []store.Message {
	if s.opt.Lead && s.opt.External == nil {
		return withoutDMs(msgs)
	}
	return forTopic(msgs, topic)
}

// cover gives every other topic a lead turn answered a silent reply of its
// own, so none of them waits for another turn. The replies name the same
// message as the turn's reply, so they count as one turn (autoStreak).
func (s *Supervisor) cover(tr *turnState) {
	topics := make([]string, 0, len(tr.merged))
	for topic := range tr.merged {
		if topic != tr.topic {
			topics = append(topics, topic)
		}
	}
	slices.Sort(topics)
	if len(topics) == 0 {
		return
	}
	newest := map[string]int64{}
	if msgs, err := s.opt.Log.Store.MessagesAfter(s.ctx, tr.thread, 0); err == nil {
		for _, m := range msgs {
			if m.Role == "user" && m.Seq <= tr.upTo {
				newest[m.TopicID] = max(newest[m.TopicID], m.Seq)
			}
		}
	}
	for _, topic := range topics {
		replyTo := tr.upTo
		if topic == "" {
			// A reply without a topic answers the topic of the message it
			// names: name the newest message from before topics.
			if replyTo = newest[""]; replyTo == 0 {
				continue
			}
		}
		ev := event.New(event.MessageAssistant, event.ActorSupervisor, tr.thread, event.MessagePayload{
			MessageID: ids.New(), Kind: event.KindSilent, ReplyTo: replyTo, TopicID: topic, Content: "和同一时间的其他消息一起处理了",
		})
		if _, err := s.opt.Log.Append(s.ctx, ev); err != nil {
			slog.Error("supervisor: cover merged topic", "thread", tr.thread, "topic", topic, "err", err)
		}
	}
}

type turnStateKey struct{}

func withTurnState(ctx context.Context, tr *turnState) context.Context {
	return context.WithValue(ctx, turnStateKey{}, tr)
}

func turnStateFrom(ctx context.Context) *turnState {
	tr, _ := ctx.Value(turnStateKey{}).(*turnState)
	return tr
}

// leadTools are the tools a lead turn offers the model: the registry's and
// stay_silent, without the ones a turn with no human input may not use.
func (s *Supervisor) leadTools(ctx context.Context) []provider.ToolSpec {
	internal, triage := false, false
	if tr := turnStateFrom(ctx); tr != nil {
		internal, triage = tr.internal, tr.triage
	}
	var out []provider.ToolSpec
	for _, spec := range s.opt.Tools.Specs() {
		if internal && slices.Contains(s.opt.HideOnInternal, spec.Name) {
			continue
		}
		if triage != slices.Contains(s.opt.TriageTools, spec.Name) {
			continue // a triage turn has only the triage tools, no other turn has them
		}
		out = append(out, spec)
	}
	return append(out, silentSpec)
}

// know adds the tasks the turn's input is about (task news) to the
// receipts, so the lead may speak of them without repeating their ids.
func (v *claimVerifier) know(ctx context.Context, msgs []store.Message, pick pendingTopic) {
	for _, m := range msgs {
		if m.Role == "user" && m.TaskID != "" && m.Seq >= pick.Oldest {
			receipt := taskReceipt{}
			if state, ok := v.taskState(ctx, m.TaskID); ok {
				receipt.Status = state
			}
			v.receipts[m.TaskID] = receipt
		}
	}
}

func (v *claimVerifier) taskState(ctx context.Context, id string) (string, bool) {
	if v.s.opt.TaskState == nil {
		return "", false
	}
	return v.s.opt.TaskState(ctx, id)
}

// current is a known task's state now.
func (v *claimVerifier) current(ctx context.Context, id string) string {
	if state, ok := v.taskState(ctx, id); ok {
		return state
	}
	if t, err := v.s.opt.Log.Store.Task(ctx, id); err == nil {
		return t.Status
	}
	return v.receipts[id].Status
}

// dispatched reports whether the turn holds a task that was handed out.
func (v *claimVerifier) dispatched(ctx context.Context) bool {
	if !v.lead {
		return false
	}
	for id := range v.receipts {
		if leadStarted(v.current(ctx, id)) {
			return true
		}
	}
	return false
}

// anyDone reports whether a task the turn holds has finished well.
func (v *claimVerifier) anyDone(ctx context.Context) bool {
	for id := range v.receipts {
		if leadDone(v.current(ctx, id)) {
			return true
		}
	}
	return false
}

func leadStarted(state string) bool {
	switch state {
	case "queued", "waiting_deps", "running", "planned", "done", "merged", "review", "waiting_approval":
		return true
	}
	return false
}

func leadDone(state string) bool { return state == "done" || state == "merged" }

func leadStateText(state string) string {
	names := map[string]string{
		"awaiting_confirm": "等你确认后开始", "waiting_deps": "等依赖的任务", "queued": "排队中", "running": "进行中",
		"done": "已完成", "failed": "失败", "blocked": "受阻", "interrupted": "被中断", "cancelled": "已取消",
		"merged": "已合并", "discarded": "已丢弃",
	}
	if n := names[state]; n != "" {
		return n
	}
	return "状态未能确认"
}

// silentOnlyCall reports whether calls only ask to stay silent.
func silentOnlyCall(calls []provider.ToolCall) bool {
	_, ok := silentOnly(calls)
	return ok
}
