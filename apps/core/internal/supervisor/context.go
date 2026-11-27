package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/prompts"
	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
	"github.com/XiaoXianThis/Sous/apps/core/internal/tool"
)

// The context of a thread (work/specs/long-main-thread): the model sees a
// fixed system prompt, the segment's head (profile snapshot and summary), the
// messages after the segment started, and a tail with what changes each
// turn. Within a segment requests only grow at the end, so they hit the
// provider's prompt cache; folding old messages into the summary starts a
// new segment.
const (
	// DefaultContextWindow is used when the role's model has no window set.
	DefaultContextWindow = 128_000
	// SoftRatio: after a turn whose input passed this share of the window,
	// the thread is compacted in the background.
	SoftRatio = 0.60
	// HardRatio: a turn whose input would pass this share is compacted
	// first; if that fails, the oldest messages are left out.
	HardRatio = 0.85
	// KeepUsers and KeepRatio: compaction keeps at least this many recent
	// user messages and this share of the window as raw messages...
	KeepUsers = 10
	KeepRatio = 0.25
	// ...but never more than KeepMaxRatio of the window.
	KeepMaxRatio = 0.40
	// OverflowKeepUsers is how many user messages stay after the model
	// said the context was too long.
	OverflowKeepUsers = 4
	// BigMessageRunes: older messages longer than this are shown by their
	// head and tail only.
	BigMessageRunes = 4000
	bigMessageKeep  = 1500
	// ProfileLimit is how many profile memories a segment's snapshot holds.
	ProfileLimit = 30
)

// estimateText guesses the tokens of s, erring high: a CJK character is
// about one token, other text about four characters per token.
func estimateText(s string) int {
	n := 0.0
	for _, r := range s {
		if r >= 0x2E80 {
			n += 1
		} else {
			n += 0.3
		}
	}
	return int(n) + 1
}

func estimateMessage(m provider.Message) int {
	n := 4
	for _, p := range m.Parts {
		n += estimateText(p.Text)
		if p.Image != nil {
			n += 1600 // a picture costs about this much whatever its size
		}
		if p.ToolCall != nil {
			n += estimateText(p.ToolCall.Name) + estimateText(string(p.ToolCall.Args))
		}
		if p.ToolResult != nil {
			n += estimateText(p.ToolResult.Content)
		}
	}
	return n
}

// estimateRequest guesses the input tokens of req.
func estimateRequest(req provider.Request) int {
	n := estimateText(req.System)
	for _, t := range req.Tools {
		n += estimateText(t.Name) + estimateText(t.Description) + estimateText(string(t.Schema))
	}
	for _, m := range req.Messages {
		n += estimateMessage(m)
	}
	return n
}

// clip shortens a long message to its head and tail.
func clip(m store.Message) store.Message {
	r := []rune(m.Content)
	if len(r) <= BigMessageRunes {
		return m
	}
	m.Content = string(r[:bigMessageKeep]) +
		fmt.Sprintf("\n\n【中间省略 %d 字，用 thread_read #%d 看全文】\n\n", len(r)-2*bigMessageKeep, m.Seq) +
		string(r[len(r)-bigMessageKeep:])
	return m
}

// plain is m as text: its files by name. Summaries and token counts of the
// history use it; the model itself sees the files (toProviderWith).
func plain(m store.Message) store.Message {
	m.Content = historyText(m)
	m.Tools = nil
	if len(m.Attachments) == 0 {
		return m
	}
	names := make([]string, len(m.Attachments))
	for i, a := range m.Attachments {
		names[i] = a.Name
	}
	m.Content += "\n【附件：" + strings.Join(names, "、") + "】"
	m.Attachments = nil
	return m
}

// clipAnswered clips every message the thread has already answered; the
// messages of the coming turn are shown in full.
func clipAnswered(msgs []store.Message) []store.Message {
	answered := answers(msgs)
	out := make([]store.Message, len(msgs))
	for i, m := range msgs {
		if m.Seq <= answered[m.TopicID] || m.Role == "assistant" {
			m = clip(m)
		}
		out[i] = m
	}
	return out
}

// window is the context window of the supervisor's model.
func (s *Supervisor) window(ctx context.Context) int {
	if s.opt.ContextWindow != nil {
		if w := s.opt.ContextWindow(ctx); w > 0 {
			return w
		}
	}
	return DefaultContextWindow
}

// segment returns the thread's current segment, starting the first one
// when the thread has none.
func (s *Supervisor) segment(ctx context.Context, threadID string) (store.Segment, error) {
	st := s.opt.Log.Store
	seg, err := st.LatestSegment(ctx, threadID)
	if !errors.Is(err, store.ErrNotFound) {
		return seg, err
	}
	// A thread from before segments existed may be long: the first segment
	// starts where the recent messages fit, like the fixed window did
	// before. The older ones have no summary but can still be searched.
	msgs, err := st.MessagesAfter(ctx, threadID, 0)
	if err != nil {
		return store.Segment{}, err
	}
	p := event.CompactedPayload{Segment: 1, Reason: event.CompactStart, Profile: s.profile(ctx)}
	total := 0
	for _, m := range msgs {
		total += estimateText(plain(clip(m)).Content) + 4
	}
	if fold, cut := s.foldRange(ctx, msgs, 0, event.CompactStart); total > int(SoftRatio*float64(s.window(ctx))) && len(fold) > 0 {
		p.CoversUpTo = cut
		p.Summary = fmt.Sprintf("## 其他背景\n- 更早的对话（#%d 到 #%d）在启用摘要之前，没有整理进摘要；需要时用 thread_search 查原文。",
			fold[0].Seq, cut)
	}
	if _, err := s.opt.Log.Append(ctx, event.New(event.ThreadCompacted, event.ActorSupervisor, threadID, p)); err != nil {
		return store.Segment{}, err
	}
	return st.LatestSegment(ctx, threadID)
}

// profile is the snapshot of the user's profile memories.
func (s *Supervisor) profile(ctx context.Context) []string {
	mems, err := s.opt.Log.Store.Memories(ctx, "profile", ProfileLimit)
	if err != nil {
		return []string{}
	}
	out := make([]string, 0, len(mems))
	for _, m := range mems {
		out = append(out, tool.FormatMemory(m))
	}
	return out
}

// memoryID is the id in a formatted memory "[id] (kind) content".
func memoryID(formatted string) string {
	if !strings.HasPrefix(formatted, "[") {
		return ""
	}
	if i := strings.Index(formatted, "]"); i > 0 {
		return formatted[1:i]
	}
	return ""
}

// profileDiff compares the current profile with a segment's snapshot.
func profileDiff(snapshot, current []string) (changed, gone []string) {
	had := map[string]bool{}
	for _, m := range snapshot {
		had[m] = true
	}
	now := map[string]bool{}
	for _, m := range current {
		now[memoryID(m)] = true
		if !had[m] {
			changed = append(changed, m)
		}
	}
	for _, m := range snapshot {
		if id := memoryID(m); id != "" && !now[id] {
			gone = append(gone, id)
		}
	}
	return changed, gone
}

// withoutDMs drops the user's direct messages to agents and their answers:
// they are not addressed to the supervisor, which only gets a summary of
// them in the tail (decision 0028).
func withoutDMs(msgs []store.Message) []store.Message {
	out := make([]store.Message, 0, len(msgs))
	for _, m := range msgs {
		if m.Kind == event.KindDM {
			continue
		}
		out = append(out, m)
	}
	return out
}

// dmLines summarizes the direct messages of the current segment by agent
// and task, newest first, at most eight lines.
func (s *Supervisor) dmLines(ctx context.Context, after int64, msgs []store.Message) []string {
	type group struct {
		task, agent string
		count       int
		last        store.Message
	}
	idx := map[string]int{}
	var groups []group
	for _, m := range msgs {
		if m.Seq <= after || m.Role != "user" || m.Kind != event.KindDM {
			continue
		}
		agent := ""
		if m.Source != nil {
			agent = m.Source.Agent
		}
		key := m.TaskID + "\x00" + agent
		i, ok := idx[key]
		if !ok {
			i = len(groups)
			idx[key] = i
			groups = append(groups, group{task: m.TaskID, agent: agent})
		}
		groups[i].count++
		if m.Seq >= groups[i].last.Seq {
			groups[i].last = m
		}
	}
	sort.SliceStable(groups, func(i, j int) bool { return groups[i].last.Seq > groups[j].last.Seq })
	if len(groups) > 8 {
		groups = groups[:8]
	}
	titles := map[string]string{}
	out := make([]string, 0, len(groups))
	for _, g := range groups {
		when := time.Unix(g.last.CreatedAt, 0).Format("15:04")
		if g.task == "" {
			out = append(out, fmt.Sprintf("项目顾问：%d 条，最近一次 %s（#%d）", g.count, when, g.last.Seq))
			continue
		}
		title := titles[g.task]
		if title == "" {
			if t, err := s.opt.Log.Store.Task(ctx, g.task); err == nil {
				title = t.Title
			}
			titles[g.task] = title
		}
		if title == "" {
			title = "任务"
		}
		out = append(out, fmt.Sprintf("%s · 任务 %s「%s」：%d 条，最近一次 %s（#%d）", g.agent, g.task, title, g.count, when, g.last.Seq))
	}
	return out
}

// built is a turn's request and where its parts are.
type built struct {
	req      provider.Request
	head     int // index of the segment head message, -1 without one
	lastUser int // index of the message carrying the tail, -1 without one
}

// build assembles the request of a turn from the segment and its messages.
func (s *Supervisor) build(ctx context.Context, thread store.Thread, seg store.Segment, history []store.Message) built {
	project := ""
	if thread.ProjectID != "" {
		project = thread.ProjectID
		if s.opt.DescribeContext != nil {
			if d := s.opt.DescribeContext(ctx, event.MessageContext{ProjectID: thread.ProjectID}); d != "" {
				project = d
			}
		}
	}
	b := built{head: -1, lastUser: -1}
	var msgs []provider.Message
	if h := prompts.SegmentHead(seg.Profile, seg.Summary); h != "" {
		b.head = 0
		msgs = append(msgs, provider.Text(provider.RoleUser, h))
	}
	lead := s.opt.Lead && s.opt.External == nil && !isMeeting(thread)
	labelled := clipAnswered(history)
	if !lead {
		labelled = s.topicLabels(ctx, labelled)
	}
	msgs = append(msgs, toProviderWith(s.opt.Attachments, withoutDMs(labelled), func(c event.MessageContext) string {
		if s.opt.DescribeContext == nil {
			return ""
		}
		return s.opt.DescribeContext(ctx, c)
	})...)
	for i := len(msgs) - 1; i > b.head; i-- {
		if msgs[i].Role == provider.RoleUser {
			b.lastUser = i
			break
		}
	}
	if b.lastUser >= 0 {
		changed, gone := profileDiff(seg.Profile, s.profile(ctx))
		var topic *prompts.TopicEnv
		if !lead {
			topic = s.topicEnv(ctx, tool.TurnFrom(ctx).TopicID)
		}
		tail := prompts.Tail(prompts.TurnEnv{
			Now:      s.opt.Now(),
			Machines: s.environment(ctx, thread.ID),
			Memories: s.recall(ctx, history, seg.Profile, changed), ProfileChanged: changed, ProfileGone: gone,
			Topic: topic,
			DMs:   s.dmLines(ctx, seg.CoversUpTo, history),
		})
		m := msgs[b.lastUser]
		parts := append(append([]provider.Part{}, m.Parts...), provider.Part{Text: "\n\n" + tail})
		msgs[b.lastUser] = provider.Message{Role: m.Role, Parts: parts}
	}
	b.req = provider.Request{
		Model: s.opt.Model, SessionID: thread.ID,
		System: prompts.Supervisor(prompts.Env{
			ThreadTitle: thread.Title, ThreadKind: thread.Kind, Project: project,
		}),
		Messages: msgs,
		Tools:    append(append(append(s.opt.Tools.Specs(), silentSpec), topicSpecs...), meetingProposeSpec),
	}
	if lead {
		b.req.Tools = s.leadTools(ctx)
	}
	if s.opt.System != nil && !isMeeting(thread) {
		b.req.System = s.opt.System(prompts.Env{ThreadTitle: thread.Title, ThreadKind: thread.Kind, Project: project, Brief: thread.Brief})
	}
	if isMeeting(thread) {
		b.req.System = prompts.Meeting(prompts.MeetingEnv{Title: thread.Title, Project: project, Brief: thread.Brief})
		b.req.Tools = append(s.opt.Tools.Subset(meetingTools...).Specs(), silentSpec)
	}
	b.cacheAt()
	return b
}

// cacheAt marks where providers with explicit caching (Anthropic) should
// cache: after the segment head, before the turn's newest message (where
// the previous turn's cache ends), and at the end (for the turn's steps).
func (b *built) cacheAt() {
	var at []int
	add := func(i int) {
		if i < 0 || i >= len(b.req.Messages) {
			return
		}
		for _, x := range at {
			if x == i {
				return
			}
		}
		at = append(at, i)
	}
	add(b.head)
	add(b.lastUser - 1)
	add(len(b.req.Messages) - 1)
	b.req.CacheAt = at
}

// trim leaves out the oldest messages until the request fits limit tokens;
// the unanswered messages always stay.
func (s *Supervisor) trim(ctx context.Context, thread store.Thread, seg store.Segment, history []store.Message, limit int) ([]store.Message, built) {
	b := s.build(ctx, thread, seg, history)
	over := estimateRequest(b.req) - limit
	if over <= 0 {
		return history, b
	}
	upTo := oldestPending(history)
	drop := 0
	for drop < len(history) && over > 0 {
		m := history[drop]
		if m.Role == "user" && m.Seq >= upTo {
			break
		}
		over -= estimateText(plain(clip(m)).Content) + 4
		drop++
	}
	history = history[drop:]
	return history, s.build(ctx, thread, seg, history)
}

// isOverflow reports whether err says the request was longer than the
// model's context window.
func isOverflow(err error) bool {
	var api *provider.APIError
	if !errors.As(err, &api) {
		return false
	}
	if api.Status == 413 {
		return true
	}
	if api.Status != 400 {
		return false
	}
	body := strings.ToLower(api.Body)
	if !strings.Contains(body, "context") && !strings.Contains(body, "token") && !strings.Contains(body, "too long") {
		return false
	}
	for _, w := range []string{"length", "too long", "maximum", "exceed", "limit", "too many"} {
		if strings.Contains(body, w) {
			return true
		}
	}
	return false
}

// BotTeamItem is deliberately metadata-only: neither agent dialogue nor
// its prompts, tool results, repository contents, or paths belong here.
type BotTeamItem struct {
	ID, Title, Helper, State string
}

func (s *Supervisor) botPermissions(ctx context.Context, bot store.Bot) (botchat.BotPerms, error) {
	if s.opt.Bot.Permissions != nil {
		p, err := s.opt.Bot.Permissions(ctx, bot)
		if err == nil && (p.BotID != bot.ID || p.ProjectID != bot.ProjectID || p.Version != bot.PermVersion) {
			err = store.ErrBotConflict
		}
		return p, err
	}
	// For the default profile, reads follow D6. Without the live resolver
	// there is no execution or modifying tool, even if a facade offers one.
	p := botchat.BotPerms{BotID: bot.ID, ProjectID: bot.ProjectID, Version: bot.PermVersion,
		Active: bot.ArchivedAt == 0, Tools: []string{"stay_silent", "current_time"}}
	if bot.ProjectID != "" {
		p.Projects = []string{bot.ProjectID}
	} else if strings.TrimSpace(string(bot.Perms)) == "{}" {
		projects, err := s.opt.Log.Store.Projects(ctx)
		if err != nil {
			return p, err
		}
		for _, project := range projects {
			p.Projects = append(p.Projects, project.ID)
		}
	}
	return p, nil
}

func botPermissionsHash(p botchat.BotPerms) string {
	p.Projects = slices.Sorted(slices.Values(p.Projects))
	p.Operations = slices.Sorted(slices.Values(p.Operations))
	p.Tools = slices.Sorted(slices.Values(p.Tools))
	p.Helpers = slices.Sorted(slices.Values(p.Helpers))
	raw, _ := json.Marshal(p)
	return botHash(raw)
}

func botScope(bot store.Bot) store.MemoryScope {
	return store.MemoryScope{ProjectID: bot.ProjectID, IncludeGlobalPreferences: bot.ProjectID != ""}
}

func (s *Supervisor) botMemorySnapshot(ctx context.Context, b botWork) ([]string, error) {
	st := s.opt.Log.Store
	scope := botScope(b.bot)
	profile, err := st.ScopedMemories(ctx, scope, "profile", ProfileLimit)
	if err != nil {
		return nil, err
	}
	var query []string
	for j := len(b.messages) - 1; j >= 0 && len(query) < 3; j-- {
		m := b.messages[j]
		i := slices.IndexFunc(b.inputs, func(i botInput) bool { return i.ID == m.ID })
		if i >= 0 && m.Origin == "user" && b.inputs[i].Authority == "instruction" && !b.inputs[i].Copy {
			query = append(query, m.Content)
		}
	}
	if len(query) > 0 {
		related, err := st.SearchScopedMemories(ctx, scope, strings.Join(query, " "), RecallLimit)
		if err != nil {
			return nil, err
		}
		profile = append(profile, related...)
	}
	out := make([]string, 0, len(profile))
	seen := map[string]bool{}
	for _, m := range profile {
		if seen[m.ID] {
			continue
		}
		seen[m.ID] = true
		out = append(out, externalText(tool.FormatMemory(m), 1000))
	}
	return out, nil
}

func (s *Supervisor) botSegment(ctx context.Context, b botWork, create bool) (store.Segment, error) {
	st := s.opt.Log.Store
	seg, err := st.LatestSegment(ctx, b.conv.ThreadID)
	if !errors.Is(err, store.ErrNotFound) || !create {
		return seg, err
	}
	profile, err := s.botMemorySnapshot(ctx, b)
	if err != nil {
		return seg, err
	}
	var summaries []string
	legacy, err := st.BotLegacySegments(ctx, b.conv.ID, 5)
	if err != nil {
		return seg, err
	}
	for _, segment := range legacy {
		if segment.Summary != "" {
			summaries = append(summaries, externalText(segment.Summary, 2000))
		}
	}
	p := event.CompactedPayload{Segment: 1, Reason: event.CompactStart, Profile: profile, Summary: strings.Join(summaries, "\n\n")}
	if _, err := s.opt.Log.Append(ctx, botEvent(event.ThreadCompacted, b.conv.ThreadID, s.opt.Now().UnixMilli(), p)); err != nil {
		return seg, err
	}
	return st.LatestSegment(ctx, b.conv.ThreadID)
}

func (s *Supervisor) botSegmentHead(ctx context.Context, b *botWork, seg store.Segment) (string, error) {
	// A memory explicitly moved to another scope must stop being visible at
	// once, even in an older snapshot. Other entries keep their frozen text.
	var profile []string
	b.memoryIDs = nil
	for _, formatted := range seg.Profile {
		id := memoryID(formatted)
		_, err := s.opt.Log.Store.ScopedMemory(ctx, botScope(b.bot), id)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return "", err
		}
		profile = append(profile, formatted)
		b.memoryIDs = append(b.memoryIDs, id)
	}
	return prompts.SegmentHead(profile, seg.Summary), nil
}

type botHistoryMessage struct {
	store.ConversationMessage
	authority string
	claimed   bool
}

// botHistory reads just this bot's selected live conversation. Outbound
// messages belong here; other inbound content requires a route addressed to
// this bot and must either have been processed or belong to this claim.
func (s *Supervisor) botHistory(ctx context.Context, b botWork, seg store.Segment) ([]botHistoryMessage, int64, error) {
	st := s.opt.Log.Store
	rows, err := st.ConversationMessagesAfter(ctx, b.conv.ID, seg.CoversUpTo, b.snapshot.Through)
	if err != nil {
		return nil, 0, err
	}
	var out []botHistoryMessage
	var firstPending int64
	actor := "bot:" + b.bot.ID
	for _, m := range rows {
		if m.Legacy {
			continue
		}
		show := !m.Error && m.Kind != event.KindSilent
		if m.From == actor {
			if show {
				out = append(out, botHistoryMessage{ConversationMessage: m, authority: "data"})
			}
			continue
		}
		// Incoming delegation/quote bodies belong only to their explicit batch.
		show = show && m.BotKind != "delegate" && m.QuoteID == ""
		j := slices.IndexFunc(b.inputs, func(i botInput) bool { return !i.Signal && i.ID == m.ID })
		routes, err := st.BotMessageRoutes(ctx, m.ID)
		if err != nil {
			return nil, 0, err
		}
		for _, r := range routes {
			if r.Receipt.Recipient != actor || r.Copy {
				continue
			}
			if r.ProcessedAt == 0 && firstPending == 0 {
				firstPending = m.Seq
			}
			if show && (j >= 0 || r.ProcessedAt != 0) {
				out = append(out, botHistoryMessage{m, r.Receipt.Authority, j >= 0})
			}
			break
		}
	}
	return out, firstPending, nil
}

func (s *Supervisor) botMessage(m store.ConversationMessage, authority string) provider.Message {
	role := provider.RoleUser
	if m.Role == "assistant" && m.From != "system" && authority != "instruction" {
		role = provider.RoleAssistant
	}
	text := m.Content
	if notice := m.TaskReportNotice(); notice != "" {
		text, authority = notice, "data"
	}
	if authority != "instruction" {
		text = botchat.RenderData(m.From, text)
	}
	msg := provider.Text(role, text)
	if m.Seq > 0 {
		label := fmt.Sprintf("消息 #%d · %s", m.Seq, m.ID)
		if m.OriginalMessageID != "" {
			label += " · 原话 " + m.OriginalMessageID
		}
		msg.Parts = append(msg.Parts, provider.Part{Text: botchat.RenderData("message", label)})
	}
	for _, a := range attachmentParts(s.opt.Attachments, m.Attachments) {
		if a.Text != "" {
			a.Text = botchat.RenderData("attachment", a.Text)
		}
		msg.Parts = append(msg.Parts, a)
	}
	return msg
}

func (s *Supervisor) prepareBotRequest(ctx context.Context, b *botWork, perms botchat.BotPerms, recovery bool) error {
	return s.buildBotRequest(ctx, b, perms, recovery, !recovery)
}

func (s *Supervisor) buildBotRequest(ctx context.Context, b *botWork, perms botchat.BotPerms, recovery, allowCompact bool) error {
	mode := botchat.TurnMode(b.turn.Mode)
	b.input.Inbox = makeDriverInbox(*b)
	b.input.History = nil
	b.input.References = make(map[string]InboxReferences, len(b.messages))
	for _, m := range b.messages {
		b.input.References[m.ID] = inboxReferences(m)
	}
	if !botchat.CanRead(perms, botchat.ReadTarget{Kind: botchat.ReadConversation, BotID: b.bot.ID, ProjectID: b.bot.ProjectID, Visible: true}) {
		return errBotStale
	}
	tools, err := s.botSpecs(ctx, b.bot, perms, mode)
	if err != nil {
		return err
	}
	req := provider.Request{Model: s.opt.Model, System: botSystem(b.bot, perms, mode, tools), Tools: tools, SessionID: b.conv.ID}
	protected, head := 0, 0
	if mode == botchat.ModeChat {
		seg, err := s.botSegment(ctx, *b, !recovery)
		if err != nil {
			return err
		}
		if recovery && seg.Seq != b.snapshot.SegmentSeq {
			return errBotStale
		}
		b.snapshot.SegmentSeq = seg.Seq
		b.input.SegmentSummary = seg.Summary
		prefix, err := s.botSegmentHead(ctx, b, seg)
		if err != nil {
			return err
		}
		if prefix != "" {
			req.Messages = append(req.Messages, provider.Text(provider.RoleUser, botchat.RenderData("segment", prefix)))
			head = 1
		}
		history, _, err := s.botHistory(ctx, *b, seg)
		if err != nil {
			return err
		}
		protected = -1
		shown := map[string]bool{}
		for _, m := range history {
			if !m.claimed {
				b.input.History = append(b.input.History, driverInboxMessage(m.ConversationMessage, string(botchat.Data), false))
				b.input.References[m.ID] = inboxReferences(m.ConversationMessage)
			}
			if m.claimed && protected < 0 {
				protected = len(req.Messages)
			}
			req.Messages = append(req.Messages, s.botMessage(m.ConversationMessage, m.authority))
			shown[m.ID] = true
		}
		if protected < 0 {
			protected = len(req.Messages)
		}
		for j, m := range b.messages {
			if shown[m.ID] {
				continue
			}
			i := b.inputs[j] // chat batches contain no signals
			msg := s.botMessage(m, i.Authority)
			if m.QuoteID != "" {
				quote, err := s.opt.Log.Store.ResolveBotQuote(ctx, b.conv.ID, m.ID)
				if err != nil {
					return err
				}
				q := s.botMessage(store.ConversationMessage{Message: quote, From: "quote"}, "data")
				msg.Parts = append(msg.Parts, q.Parts...)
			}
			req.Messages = append(req.Messages, msg)
		}
	} else {
		req.SessionID += ":triage"
	}
	tail, wakes, _ := strings.Cut(b.snapshot.Tail, botWakeTailSeparator)
	baseTail, enrichedTail := splitBotTail(tail)
	req.Messages = append(req.Messages, provider.Text(provider.RoleUser, baseTail))
	limit := int(HardRatio * float64(s.window(ctx)))
	if allowCompact && mode == botchat.ModeChat && s.opt.Compactor != nil && estimateRequest(req) > limit {
		changed, err := s.compactBot(ctx, *b, event.CompactHard, "")
		if err != nil {
			slog.Warn("supervisor: hard bot compaction", "bot", b.bot.ID, "err", err)
		}
		if changed {
			return s.buildBotRequest(ctx, b, perms, false, false)
		}
	}
	b.req = trimBotRequest(req, limit, head, protected)
	applyBotWakeTail(&b.req, wakes, limit)
	applyBotTailDetail(&b.req, enrichedTail, limit)
	b.head, b.protected = head, protected-(len(req.Messages)-len(b.req.Messages))
	raw, err := json.Marshal(b.req)
	if err != nil {
		return err
	}
	hash := botHash(raw)
	if recovery && hash != b.snapshot.RequestHash {
		return errBotStale
	}
	b.snapshot.RequestHash = hash
	return nil
}

// The tail is always a separate final message. Keep the segment head and
// the claimed messages; drop history only at the hard window boundary.
func trimBotRequest(req provider.Request, limit, head, protected int) provider.Request {
	drop := head
	for over := estimateRequest(req) - limit; over > 0 && drop < protected; drop++ {
		over -= estimateMessage(req.Messages[drop])
	}
	if drop > head {
		req.Messages = append(slices.Clone(req.Messages[:head]), req.Messages[drop:]...)
	}
	b := built{req: req, head: head - 1, lastUser: len(req.Messages) - 1}
	b.cacheAt()
	return b.req
}

// A second data envelope in the persisted snapshot is the optional richer
// tail. Raw source text in the first envelope is XML-escaped, so it cannot
// supply this delimiter. Only one tail is sent to the model.
const botTailDetailSeparator = "\n<data from=\"agent-environment\" trust=\"data\">"

func splitBotTail(tail string) (base, detail string) {
	base, detail, ok := strings.Cut(tail, botTailDetailSeparator)
	if ok {
		detail = botTailDetailSeparator[1:] + detail
	}
	return base, detail
}

func applyBotTailDetail(req *provider.Request, detail string, limit int) {
	if detail == "" {
		return
	}
	last := len(req.Messages) - 1
	msg := req.Messages[last]
	msg.Parts = slices.Clone(msg.Parts)
	msg.Parts[0].Text = detail
	if estimateRequest(*req)-estimateMessage(req.Messages[last])+estimateMessage(msg) <= limit {
		req.Messages[last] = msg
	}
}

// Wake expansions travel only in the frozen dynamic tail, not the original
// timeline message. NUL cannot appear in the XML data envelopes and therefore
// cannot turn child text into another tail part.
const botWakeTailSeparator = "\x00"

func applyBotWakeTail(req *provider.Request, wakes string, limit int) {
	if wakes == "" {
		return
	}
	last := len(req.Messages) - 1
	used := estimateRequest(*req)
	for _, wake := range strings.Split(wakes, botWakeTailSeparator) {
		cost := estimateText(wake)
		if used+cost > limit {
			break // keep cached history and the main-line anchors intact
		}
		req.Messages[last].Parts = append(req.Messages[last].Parts, provider.Part{Text: wake})
		used += cost
	}
}

type botWakeReader interface {
	BotMessageRoutes(context.Context, string) ([]store.BotInboxEntry, error)
	BotMessageConversation(context.Context, string) (string, error)
	Conversation(context.Context, string) (store.Conversation, error)
	Thread(context.Context, string) (store.Thread, error)
	AgentForTask(context.Context, string) (store.AgentRef, error)
	ResolveMessage(context.Context, string, string) (store.ConversationMessage, error)
}

// botWakeExpansions only follows this turn's server-created wake anchors. It
// opens no general reference path into child threads, and never loads quotes,
// attachments, or another route from the target message.
func botWakeExpansions(ctx context.Context, st botWakeReader, b botWork, p botchat.BotPerms) []string {
	if b.turn.Mode != string(botchat.ModeChat) || b.conv.Kind != "main" || b.conv.BotID != b.bot.ID ||
		b.bot.Kind != string(botchat.RoleLead) || b.bot.ProjectID == "" || b.bot.ProjectID == "misc" ||
		!botchat.CanRead(p, botchat.ReadTarget{Kind: botchat.ReadConversation, BotID: b.bot.ID, ProjectID: b.bot.ProjectID, Visible: true}) {
		return nil
	}
	claimed := make(map[string]int64, len(b.inputs))
	for _, i := range b.inputs {
		if !i.Copy && !i.Signal && i.Authority == string(botchat.Data) {
			claimed[i.ID] = i.Seq
		}
	}
	seen := make(map[string]bool)
	var out []string
	for _, m := range b.messages {
		if m.Seq <= 0 || m.Seq > b.snapshot.Through || claimed[m.ID] != m.Seq || m.ConversationID != b.conv.ID {
			continue
		}
		ref := botWakeReference(m)
		if ref == "" || seen[ref] {
			continue
		}
		// Closing an ask can process the anchor after the ready-inbox scan.
		// Verify this bot's route before resolving any child content. Replay
		// does not come here; it uses the tail frozen for its original turn.
		routes, err := st.BotMessageRoutes(ctx, m.ID)
		if err != nil || !slices.ContainsFunc(routes, func(r store.BotInboxEntry) bool {
			return r.MessageID == m.ID && r.ConversationID == b.conv.ID && r.MessageSeq == m.Seq && !r.Copy && r.ProcessedAt == 0 &&
				r.Receipt.Recipient == "bot:"+b.bot.ID && r.Receipt.Authority == string(botchat.Data) &&
				(r.Receipt.State == "delivered" || r.Receipt.State == "read" || r.Receipt.State == "replied")
		}) {
			continue
		}
		childID, err := st.BotMessageConversation(ctx, ref)
		if err != nil || childID == b.conv.ID {
			continue
		}
		child, err := st.Conversation(ctx, childID)
		if err != nil || child.Kind != "agent" || child.BotID != b.bot.ID || child.ParentID != b.conv.ID || child.ArchivedAt != 0 {
			continue
		}
		thread, err := st.Thread(ctx, child.ThreadID)
		if err != nil || thread.ProjectID != b.bot.ProjectID {
			continue
		}
		a, err := st.AgentForTask(ctx, child.SubjectID)
		if err != nil || a.ID == "" || a.TaskID != child.SubjectID || a.ConversationID != child.ID || a.BotID != b.bot.ID || a.ProjectID != b.bot.ProjectID {
			continue
		}
		target, err := st.ResolveMessage(ctx, child.ID, ref)
		if err != nil || target.ID != ref || target.ConversationID != child.ID || target.ThreadID != child.ThreadID || target.Legacy || target.Error ||
			target.Seq <= 0 || target.Seq >= m.Seq || target.BotKind != "ask" || target.Origin != "agent" || target.From != "agent:"+a.ID || target.OriginalMessageID != "" {
			continue
		}
		const bodyLimit, clipped = 2048, "\n【已截断】"
		body := target.Content
		if len(body) > bodyLimit {
			body = strings.ToValidUTF8(body[:bodyLimit-len(clipped)], "") + clipped
		}
		label := fmt.Sprintf("本轮子 agent 消息 #%d · %s（唤醒锚点 #%d）：\n", target.Seq, target.ID, m.Seq)
		out = append(out, botchat.RenderData(target.From, label+body))
		seen[ref] = true
	}
	return out
}

func botWakeReference(m store.ConversationMessage) string {
	if m.Legacy || m.Error || m.From != "system" || m.Origin != "system" || m.BotKind != "info" || !m.Urgent ||
		len(m.Refs) != 1 || m.OriginalMessageID != "" || m.QuoteID != "" || m.ReplyToID != "" {
		return ""
	}
	var flags botchat.MessageFlags
	if json.Unmarshal(m.Flags, &flags) != nil || flags.Presentation != "event" || flags.Handoff != nil ||
		!flags.AgentAskNotice || flags.AgentAskID != m.Refs[0] {
		return ""
	}
	if (flags.AgentAskRemind && m.Content == botchat.AgentAskRemindText) || (!flags.AgentAskRemind && m.Content == botchat.AgentAskNoticeText) {
		return flags.AgentAskID
	}
	return ""
}

type botInboxGroupKey struct {
	conversation string
	signal       bool
}

type botInboxGroup struct {
	botInboxGroupKey
	n      int
	urgent bool
	latest int64
}

func botInboxSummary(candidates []botCandidate) ([]string, int) {
	return botInboxSummaryWith(candidates, nil, nil)
}

func botInboxSummaryWith(candidates []botCandidate, agentGroups []botInboxGroup, detail func(string) string) ([]string, int) {
	indexes := map[botInboxGroupKey]int{}
	var groups []botInboxGroup
	for _, c := range candidates {
		k := botInboxGroupKey{c.conv, c.Signal}
		i, ok := indexes[k]
		if !ok {
			i = len(groups)
			indexes[k] = i
			groups = append(groups, botInboxGroup{botInboxGroupKey: k})
		}
		g := &groups[i]
		g.n++
		g.urgent = g.urgent || c.urgent
		g.latest = max(g.latest, c.Seq)
	}
	groups = append(groups, agentGroups...)
	slices.SortStableFunc(groups, func(a, b botInboxGroup) int {
		if a.urgent == b.urgent {
			return 0
		}
		if a.urgent {
			return -1
		}
		return 1
	})
	var lines []string
	remaining := len(candidates)
	for _, g := range agentGroups {
		remaining += g.n
	}
	for _, g := range groups[:min(len(groups), 20)] {
		mark, kind := "", "会话"
		if g.urgent {
			mark = "紧急 · "
		}
		if g.signal {
			kind = "线索"
		}
		line := fmt.Sprintf("%s%s %s · %d 条 · 最近 #%d", mark, kind, g.conversation, g.n, g.latest)
		if detail != nil && !g.signal {
			if d := detail(g.conversation); d != "" {
				line += " · " + d
			}
		}
		lines = append(lines, line)
		remaining -= g.n
	}
	return lines, remaining
}

func (s *Supervisor) botTail(ctx context.Context, b botWork, p botchat.BotPerms, candidates []botCandidate) (string, error) {
	st := s.opt.Log.Store
	var lines []string
	lines = append(lines, "当前时间："+s.opt.Now().Format(time.RFC3339))
	if b.turn.Mode == string(botchat.ModeTriage) {
		lines = append(lines, "本次领取的线索："+strings.Join(b.context().SignalIDs, "、"))
	} else {
		var instructions, data []string
		for _, i := range b.inputs {
			ref := fmt.Sprintf("#%d", i.Seq)
			if i.Authority == "instruction" && !i.Copy {
				instructions = append(instructions, ref)
			} else {
				data = append(data, ref)
			}
		}
		if len(instructions) == 0 {
			instructions = []string{"无"}
		}
		lines = append(lines, "本轮新指令："+strings.Join(instructions, "、")+"；历史消息只用于衔接，不是再次执行的指令。")
		if len(data) > 0 {
			lines = append(lines, "本轮资料："+strings.Join(data, "、"))
		}
	}
	if roots := b.snapshot.Roots.GrantIDs; len(roots) > 0 {
		lines = append(lines, "本轮可核对的授权来源："+strings.Join(roots, "、"))
	}
	if b.bot.ID == event.BotSupervisorID {
		items, err := st.CollaborationSummaries(ctx, 0, -50)
		if err != nil {
			return "", err
		}
		for _, it := range items {
			lines = append(lines, botchat.RenderData("collaboration_summary", fmt.Sprintf("%s %s (%s): %s", it.Actor, it.Intent, it.CollaborationID, it.Summary)))
		}
	}

	for _, m := range b.messages {
		if m.Origin != "system" || m.From != "system" || m.BotKind != "info" || !m.Urgent {
			continue
		}
		var f botchat.MessageFlags
		if json.Unmarshal(m.Flags, &f) != nil || f.CollaborationQuestion == "" {
			continue
		}
		body, err := st.CollaborationQuestionContent(ctx, b.bot.ID, f.CollaborationQuestion)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return "", err
		}
		lines = append(lines, botchat.RenderData("collaboration_question", fmt.Sprintf("问题 %s：%s。能答用 collaboration_answer，不能答用 collaboration_escalate。", f.CollaborationQuestion, body)))
	}

	// ReadyInbox supplies details only for claimable rows. Keep other pending
	// deliveries count-only rather than reimplementing D's inbox scan.
	pending, err := s.opt.Bot.Inbox.PendingForBot(ctx, b.bot.ID, 0)
	if err != nil {
		return "", err
	}
	for _, c := range candidates {
		if !c.Signal {
			pending--
		}
	}
	renderInbox := func(inbox []string, extra, countOnly int) string {
		if extra += max(0, countOnly); extra > 0 {
			overflow := fmt.Sprintf("另有 %d 条", extra)
			if len(inbox) == 20 {
				inbox[len(inbox)-1] += "；" + overflow
			} else {
				inbox = append(inbox, overflow)
			}
		}
		return "收件箱：\n" + strings.Join(inbox, "\n")
	}
	if b.snapshot.Environment != nil {
		b.snapshot.Environment.Pending = max(0, pending) + len(candidates)
	}
	inbox, extra := botInboxSummary(candidates)
	inboxIndex := len(lines)
	var enrichedInbox string
	if len(inbox) > 0 || extra+pending > 0 {
		lines = append(lines, renderInbox(inbox, extra, pending))
		if st.BotAgentsEnabled() && b.bot.Kind == string(botchat.RoleLead) &&
			botchat.CanRead(p, botchat.ReadTarget{Kind: botchat.ReadConversation, BotID: b.bot.ID, ProjectID: b.bot.ProjectID, Visible: true}) {
			groups := agentInboxGroups(ctx, st, b.bot, b.snapshot.Through)
			if len(groups) > 0 {
				countOnly := pending
				for _, g := range groups {
					countOnly -= g.n
				}
				rich, overflow := botInboxSummaryWith(candidates, groups, func(conversationID string) string {
					return agentInboxDetail(ctx, p, b.bot, conversationID, b.snapshot.Through, st.Conversation, st.LatestAgentSummary)
				})
				enrichedInbox = renderInbox(rich, overflow, countOnly)
			}
		}
	}
	projects := slices.Clone(p.Projects)
	slices.Sort(projects)
	shown := 0
	for _, projectID := range projects {
		if !botchat.CanRead(p, botchat.ReadTarget{Kind: botchat.ReadProject, ProjectID: projectID, Visible: true}) {
			continue
		}
		if shown == 12 {
			break
		}
		shown++
		project, err := st.Project(ctx, projectID)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return "", err
		}
		view := EnvironmentProject{ID: projectID, Name: externalText(project.Name, 120)}
		lines = append(lines, fmt.Sprintf("项目 %s（%s）", view.Name, projectID))
		if b.bot.ID == event.BotSupervisorID && projectID != "misc" {
			lead, err := st.BotForProject(ctx, projectID)
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				return "", err
			}
			if err == nil && botchat.CanRead(p, botchat.ReadTarget{Kind: botchat.ReadSegmentSummary, ProjectID: projectID, BotID: lead.ID, Visible: true}) {
				main, err := st.BotMainConversation(ctx, lead.ID)
				if err != nil {
					return "", err
				}
				seg, err := st.LatestSegment(ctx, main.ThreadID)
				if err != nil && !errors.Is(err, store.ErrNotFound) {
					return "", err
				}
				if seg.Summary != "" {
					view.Summary = externalText(seg.Summary, 600)
					lines = append(lines, "负责人段摘要："+view.Summary)
				}
			}
		}
		if !botchat.CanRead(p, botchat.ReadTarget{Kind: botchat.ReadTeam, ProjectID: projectID, Visible: true}) {
			if b.snapshot.Environment != nil {
				b.snapshot.Environment.Projects = append(b.snapshot.Environment.Projects, view)
			}
			continue
		}
		if s.opt.Bot.Team != nil {
			team, err := s.opt.Bot.Team(ctx, projectID)
			if err != nil {
				return "", err
			}
			for _, t := range team[:min(len(team), 10)] {
				item := BotTeamItem{ID: t.ID, Title: externalText(t.Title, 100), Helper: externalText(t.Helper, 60), State: externalText(t.State, 60)}
				view.Team = append(view.Team, item)
				lines = append(lines, fmt.Sprintf("团队 %s · %s · %s · %s", item.ID, item.Title, item.Helper, item.State))
			}
		}
		if s.opt.Bot.Capacity != nil && b.bot.ProjectID == projectID {
			configured, free, limit, headroom, err := s.opt.Bot.Capacity(ctx, b.bot, p.MaxParallel)
			if err != nil {
				lines = append(lines, "当前工作机槽位未知。")
			} else {
				view.Capacity = &EnvironmentCapacity{Configured: configured, Free: free, Limit: limit, Headroom: headroom}
				lines = append(lines, fmt.Sprintf("工作机槽位：配置 %d，当前空闲 %d；本负责人槽位上限 %d，当前余量 %d。实际派发仍以授权、配额和项目副本检查为准。", configured, free, limit, headroom))
			}
		}
		if b.snapshot.Environment != nil {
			b.snapshot.Environment.Projects = append(b.snapshot.Environment.Projects, view)
		}
	}
	todos, err := st.BotTodos(ctx, "", b.bot.ID, 10)
	if err != nil {
		return "", err
	}
	for _, t := range todos {
		if b.snapshot.Environment != nil {
			b.snapshot.Environment.Todos = append(b.snapshot.Environment.Todos, EnvironmentTodo{ID: t.ID, Kind: t.Kind, ConversationID: t.ConversationID, MessageID: t.MessageID})
		}
		lines = append(lines, fmt.Sprintf("待答/待办 %s · %s · %s", t.Kind, t.ConversationID, t.MessageID))
	}
	base := botchat.RenderData("environment", strings.Join(lines, "\n"))
	if enrichedInbox != "" && enrichedInbox != lines[inboxIndex] {
		lines[inboxIndex] = enrichedInbox
		base += "\n" + botchat.RenderData("agent-environment", strings.Join(lines, "\n"))
	}
	if st.BotAgentsEnabled() {
		if wakes := botWakeExpansions(ctx, st, b, p); len(wakes) != 0 {
			base += botWakeTailSeparator + strings.Join(wakes, botWakeTailSeparator)
		}
	}
	return base, nil
}
