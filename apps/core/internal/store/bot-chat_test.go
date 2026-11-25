package store

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"testing"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
)

func botWrite(t *testing.T, s *Store, fn func(*Writer) error) []event.Event {
	t.Helper()
	evs, _, err := s.Write(context.Background(), fn)
	if err != nil {
		t.Fatal(err)
	}
	return evs
}

func botAppend(t *testing.T, s *Store, evs ...event.Event) []event.Event {
	t.Helper()
	return botWrite(t, s, func(w *Writer) error {
		for _, ev := range evs {
			if _, err := w.Append(ev); err != nil {
				return err
			}
		}
		return nil
	})
}

func botEvent(typ event.Type, actor, thread string, ts int64, p any) event.Event {
	ev := event.New(typ, actor, thread, p)
	ev.TS = ts
	return ev
}

func botProject(id string) event.Event {
	return botEvent(event.ProjectPut, event.ActorUser, "", 100, event.ProjectPayload{ProjectID: id, Name: "Project " + id})
}

func botThread(id, kind, project, parent string, ts int64) event.Event {
	return botEvent(event.ThreadCreated, event.ActorSystem, id, ts,
		event.ThreadCreatedPayload{Title: id, Kind: kind, ProjectID: project, ParentThreadID: parent})
}

func botMessage(thread, id, body string, ts int64) event.Event {
	return botEvent(event.MessageUser, event.ActorUser, thread, ts, event.MessagePayload{
		MessageID: id, Content: body, Attachments: []event.Attachment{{ID: "file", Name: "example.txt", Mime: "text/plain", Size: 1}},
	})
}

func botAssistant(thread, id, body string, ts int64) event.Event {
	return botEvent(event.MessageAssistant, event.ActorSupervisor, thread, ts, event.MessagePayload{MessageID: id, Content: body})
}

func appendAutoFixture(t *testing.T, s *Store, id, project, thread string, source int64) {
	t.Helper()
	ev := botEvent(event.TaskCreated, event.ActorSupervisor, thread, 101, event.TaskCreatedPayload{ProjectID: project, Title: id, Kind: event.TaskKindCode, Status: event.TaskPlanned})
	ev.TaskID = id
	botWrite(t, s, func(w *Writer) error {
		if _, err := w.Append(ev); err != nil {
			return err
		}
		_, err := w.tx.Exec(`INSERT INTO auto_work(id,project_id,thread_id,topic_id,first_seq,goal,verify,epoch,model,state,created_at) VALUES(?,?,?,'',?,'goal','verify','epoch','model','queued',101)`, id, project, thread, source)
		return err
	})
}

func botConv(t *testing.T, s *Store, project string) (Bot, Conversation) {
	t.Helper()
	b, err := s.BotForProject(context.Background(), project)
	if err != nil {
		t.Fatal(err)
	}
	c, err := s.BotMainConversation(context.Background(), b.ID)
	if err != nil {
		t.Fatal(err)
	}
	return b, c
}

func TestBotBackfillPartitionsHistoryMemoryAndWork(t *testing.T) {
	ctx := context.Background()
	s, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	botAppend(t, s, botProject("p"), botProject("q"), botProject("misc"), botProject("archived"),
		botEvent(event.ProjectArchived, event.ActorUser, "", 101, event.ProjectArchivedPayload{ProjectID: "archived", Archived: true}),
		botThread("old-main", "main", "", "", 102), botThread("old-chat", "chat", "", "", 104),
		botThread("p-second", "project", "p", "", 120), botThread("p-first", "project", "p", "", 110),
		botThread("p-meeting", event.KindMeeting, "", "p-second", 130), botThread("hidden", event.KindTriage, "", "", 140),
		botThread("old-misc", "project", "misc", "", 150), botThread("archived-chat", "project", "archived", "", 160),
		botThread("q-chat", "project", "q", "", 170), botThread("unowned-project", "project", "missing", "", 180))
	legacy := botAppend(t, s, botMessage("p-second", "p2", "other instructions", 201), botMessage("p-first", "p1", "  first exact body\n", 202),
		botMessage("old-main", "old", "global notes", 203), botMessage("p-meeting", "meet", "meeting notes", 204), botMessage("hidden", "hidden-msg", "triage text", 205),
		botMessage("q-chat", "secret-q", "private q text", 206), botMessage("unowned-project", "orphan", "unknown project data", 207))
	botAppend(t, s, botEvent(event.ThreadCompacted, event.ActorSystem, "p-first", 208, event.CompactedPayload{Segment: 1, CoversUpTo: legacy[1].Seq, Summary: "saved summary", Profile: []string{"never copy old profile"}}),
		botThread("topic-thread", event.KindTopic, "p", "", 209), botEvent(event.TopicOpened, event.ActorUser, "topic-thread", 210, event.TopicOpenedPayload{
			TopicID: "topic-1", ProjectID: "p", ThreadID: "topic-thread", Title: "Topic", Origin: "user",
		}), botMessage("topic-thread", "discussion-1", "existing discussion", 211),
		botEvent(event.PlanDrafted, event.ActorUser, "topic-thread", 212, event.PlanPayload{PlanID: "plan-1", TopicID: "topic-1", ProjectID: "p", Version: 1, Title: "Plan"}),
		botEvent(event.SignalReceived, event.ActorUser, "", 213, event.SignalPayload{SignalID: "signal-1", ProjectID: "p", Content: "signal", Fingerprint: "unique"}),
		botEvent(event.MemoryPut, event.ActorSupervisor, "p-first", 214, event.MemoryPayload{MemoryID: "local", Kind: "project", Content: "searchword local"}),
		botEvent(event.MemoryPut, event.ActorSupervisor, "old-main", 215, event.MemoryPayload{MemoryID: "preference", Kind: "profile", Content: "searchword preference"}),
		botEvent(event.MemoryPut, event.ActorSupervisor, "missing-thread", 216, event.MemoryPayload{MemoryID: "unknown", Kind: "note", Content: "searchword unknown"}))
	appendAutoFixture(t, s, "p-task", "p", "p-first", legacy[1].Seq)
	appendAutoFixture(t, s, "misc-task", "", "old-main", legacy[2].Seq)
	if s.BotChatEnabled() {
		t.Fatal("legacy writes enabled bot mode")
	}
	if bs, err := s.Bots(ctx, true); err != nil || len(bs) != 0 {
		t.Fatalf("legacy writes seeded bots: %+v %v", bs, err)
	}
	botWrite(t, s, (*Writer).EnableBotChat)
	p, c := botConv(t, s, "p")
	_, sup := botConv(t, s, "")
	if b, _ := s.BotForProject(ctx, "misc"); b.ID != "sup" || c.ThreadID == "p-first" || sup.ThreadID == "old-main" {
		t.Fatalf("wrong new backing threads or misc ownership: %+v %+v %+v", b, c, sup)
	}
	for _, test := range []struct {
		conv string
		want []string
	}{
		{c.ID, []string{"p-first:history", "p-second:history", "p-meeting:meeting"}},
		{sup.ID, []string{"old-main:history", "old-chat:history", "hidden:triage", "old-misc:history"}},
	} {
		parts, err := s.LegacyParts(ctx, test.conv)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for i, part := range parts {
			if part.Position != i {
				t.Errorf("part positions: %+v", parts)
			}
			got = append(got, part.ThreadID+":"+part.Kind)
		}
		if !slices.Equal(got, test.want) {
			t.Fatalf("parts=%v, want %v", got, test.want)
		}
	}
	if got, err := s.ConversationMessages(ctx, c.ID, nil, "first exact", 10); err != nil || len(got) != 1 || got[0].ID != "p1" || got[0].Content != "  first exact body\n" || len(got[0].Attachments) != 1 || !got[0].Legacy {
		t.Fatalf("old search/attachment: %+v %v", got, err)
	}
	if got, err := s.ConversationMessages(ctx, c.ID, &ConversationPosition{Part: 1, Seq: legacy[0].Seq}, "", 10); err != nil || len(got) != 1 || got[0].ID != "p1" {
		t.Fatalf("legacy pagination followed event order instead of part order: %+v %v", got, err)
	}
	for _, id := range []string{"secret-q", "orphan"} {
		if _, err := s.ResolveMessage(ctx, sup.ID, id); !errors.Is(err, ErrNotFound) {
			t.Errorf("supervisor gained unowned/project history %s: %v", id, err)
		}
	}
	if got, err := s.BotLegacySegments(ctx, c.ID, 10); err != nil || len(got) != 1 || got[0].Summary != "saved summary" || len(got[0].Profile) != 0 {
		t.Fatalf("legacy summaries: %+v %v", got, err)
	}
	topic, err := s.ConversationForSubject(ctx, "topic", "topic-1")
	if err != nil || topic.ThreadID != "topic-thread" || topic.ParentID != c.ID {
		t.Fatalf("topic wrapper: %+v %v", topic, err)
	}
	if got, err := s.ResolveMessage(ctx, topic.ID, "discussion-1"); err != nil || got.Content != "existing discussion" || !got.Legacy {
		t.Fatalf("topic original: %+v %v", got, err)
	}
	if _, err := s.ResolveMessage(ctx, c.ID, "discussion-1"); !errors.Is(err, ErrNotFound) {
		t.Fatal("topic original replayed on main line", err)
	}
	if got, err := s.Plan(ctx, "plan-1"); err != nil || got.ProjectID != "p" || got.TopicID != "topic-1" {
		t.Fatalf("plan changed: %+v %v", got, err)
	}
	if got, err := s.Signal(ctx, "signal-1"); err != nil || got.ProjectID != "p" {
		t.Fatalf("signal changed: %+v %v", got, err)
	}
	if got, err := s.SearchScopedMemories(ctx, MemoryScope{ProjectID: "p", IncludeGlobalPreferences: true}, "searchword", 10); err != nil || len(got) != 2 {
		t.Fatalf("scoped search: %+v %v", got, err)
	}
	if got, err := s.ScopedMemory(ctx, MemoryScope{}, "unknown"); err != nil || got.Scope != "" {
		t.Fatalf("unknown memory wasn't global: %+v %v", got, err)
	}
	if got, err := s.ScopedMemory(ctx, MemoryScope{ProjectID: "p"}, "local"); err != nil || got.Scope != "p" {
		t.Fatalf("project memory: %+v %v", got, err)
	}
	for task, owner := range map[string]string{"p-task": p.ID, "misc-task": "sup"} {
		if got, err := s.BotAutoWorkOwnership(ctx, task); err != nil || got.BotID != owner || got.DelegationID != "" || string(got.Policy) != "{}" {
			t.Fatalf("old work acquired authority: %+v %v", got, err)
		}
	}
	if b, c := botConv(t, s, "archived"); b.ArchivedAt == 0 || c.ArchivedAt == 0 {
		t.Fatalf("old archive wasn't retained: %+v %+v", b, c)
	}
	if evs := botWrite(t, s, (*Writer).EnableBotChat); len(evs) != 0 {
		t.Fatalf("repeated enable wrote %+v", evs)
	}
}

func TestBotLifecycleAndFlagRoundTrip(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "hub.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	botAppend(t, s, botThread("main", "main", "", "", 101), botThread("p-old", "project", "p", "", 102), botProject("p"),
		botMessage("main", "old", "first legacy", 103), botThread("t", event.KindTopic, "p", "", 104),
		botEvent(event.TopicOpened, event.ActorUser, "t", 105, event.TopicOpenedPayload{TopicID: "topic", ProjectID: "p", ThreadID: "t", Title: "Topic"}),
		botEvent(event.ThreadCompacted, event.ActorSystem, "t", 106, event.CompactedPayload{Segment: 1, Summary: "legacy segment"}))
	botWrite(t, s, (*Writer).EnableBotChat)
	p, main := botConv(t, s, "p")
	_, sup := botConv(t, s, "")
	botAppend(t, s, botProject("q"), botProject("p"), botEvent(event.ProjectArchived, event.ActorUser, "", 111, event.ProjectArchivedPayload{ProjectID: "p", Archived: true}))
	if b, c := botConv(t, s, "p"); b.ID != p.ID || c.ID != main.ID || c.ArchivedAt != 111 {
		t.Fatalf("archive replaced bot or conversation: %+v %+v", b, c)
	}
	botAppend(t, s, botEvent(event.ProjectArchived, event.ActorUser, "", 112, event.ProjectArchivedPayload{ProjectID: "p"}))
	if b, c := botConv(t, s, "p"); b.ID != p.ID || c.ID != main.ID || c.ArchivedAt != 0 {
		t.Fatalf("unarchive replaced bot or conversation: %+v %+v", b, c)
	}
	topic, err := s.ConversationForSubject(ctx, "topic", "topic")
	if err != nil {
		t.Fatal(err)
	}
	direct := func(w *Writer) error {
		_, _, err := w.AppendBotMessage(botMessage(topic.ThreadID, "new-bot-topic", "not an old loop input", 120), event.BotMessageRoutedPayload{
			ConversationID: topic.ID, MessageID: "new-bot-topic", From: "user", Origin: "user", Kind: "chat", Routes: []event.BotRoute{{Recipient: "bot:" + p.ID, Authority: "instruction"}},
		})
		return err
	}
	botWrite(t, s, direct)
	botAppend(t, s, botEvent(event.ThreadCompacted, event.ActorSystem, "t", 120, event.CompactedPayload{Segment: 1, Summary: "bot segment"}))
	if seg, err := s.LatestSegment(ctx, "t"); err != nil || seg.Segment != 1 || seg.Summary != "bot segment" {
		t.Fatalf("bot compaction crossed mode boundary: %+v %v", seg, err)
	}
	global := ""
	botAppend(t, s, botEvent(event.MemoryPut, event.ActorUser, "p-old", 121, event.MemoryPayload{MemoryID: "moved", Scope: &global, Kind: "note", Content: "explicitly global"}))
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if s.BotChatEnabled() {
		t.Fatal("database open silently enabled bot chat")
	}
	if seg, err := s.LatestSegment(ctx, "t"); err != nil || seg.Segment != 1 || seg.Summary != "legacy segment" {
		t.Fatalf("legacy segment was overwritten by bot compaction: %+v %v", seg, err)
	}
	if _, _, err := s.Write(ctx, direct); !errors.Is(err, ErrBotChatDisabled) {
		t.Fatalf("off mode accepted a new bot input: %v", err)
	}
	botAppend(t, s, botMessage("main", "old-after", "new legacy text", 130), botProject("off-project"),
		botMessage("t", "old-topic-after", "legacy topic input", 131),
		botEvent(event.MemoryPut, event.ActorUser, "p-old", 132, event.MemoryPayload{MemoryID: "moved", Kind: "note", Content: "legacy edit"}),
		botEvent(event.ProjectDeleted, event.ActorUser, "", 133, event.ProjectPayload{ProjectID: "q"}))
	if _, err := s.BotForProject(ctx, "off-project"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("legacy project write projected bot events: %v", err)
	}
	if msgs, err := s.MessagesAfter(ctx, "t", 0); err != nil || len(msgs) != 1 || msgs[0].ID != "old-topic-after" {
		t.Fatalf("legacy loop would consume the bot input: %+v %v", msgs, err)
	}
	if threads, err := s.AllThreads(ctx); err != nil || slices.ContainsFunc(threads, func(th Thread) bool { return th.Kind == event.KindBotMain }) {
		t.Fatalf("bot backing threads visible to legacy worker: %+v %v", threads, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	botWrite(t, s, (*Writer).EnableBotChat)
	b, c := botConv(t, s, "p")
	if b.ID != p.ID || c.ID != main.ID {
		t.Fatal("reopen changed stable identity")
	}
	botConv(t, s, "off-project")
	if b, _ := botConv(t, s, "q"); b.ArchivedAt == 0 {
		t.Fatal("off-mode project deletion didn't archive the prior bot")
	}
	if m, err := s.ResolveMessage(ctx, sup.ID, "old-after"); err != nil || m.Content != "new legacy text" || !m.Legacy {
		t.Fatalf("legacy catch-up: %+v %v", m, err)
	}
	if m, err := s.ResolveMessage(ctx, topic.ID, "new-bot-topic"); err != nil || m.Legacy || m.From != "user" {
		t.Fatalf("bot message changed on reopen: %+v %v", m, err)
	}
	if pending, err := s.BotInbox(ctx, "bot:"+p.ID, 0, 10); err != nil || len(pending) != 1 || pending[0].MessageID != "new-bot-topic" {
		t.Fatalf("reopen routed old messages or duplicated a new one: %+v %v", pending, err)
	}
	if m, err := s.ScopedMemory(ctx, MemoryScope{}, "moved"); err != nil || m.Content != "legacy edit" {
		t.Fatalf("explicit move was overwritten by backfill: %+v %v", m, err)
	}
}

func TestBotTriggerBookmarkDoesNotCreateLegacyInput(t *testing.T) {
	ctx := context.Background()
	s, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	botAppend(t, s, botThread("old", "main", "", "", 100), botEvent(event.SchedulePut, event.ActorUser, "old", 101, event.SchedulePayload{
		ScheduleID: "schedule", Cron: "0 9 * * *", ThreadID: "old", Enabled: true,
	}))
	botWrite(t, s, (*Writer).EnableBotChat)
	botAppend(t, s, botEvent(event.TriggerFired, event.ActorSystem, "old", 200, event.TriggerPayload{
		Key: "schedule:schedule", ScheduleID: "schedule", At: 200,
	}))
	if at, err := s.TriggerFiredAt(ctx, "schedule:schedule"); err != nil || at != 200 {
		t.Fatalf("missing trigger bookmark: %d %v", at, err)
	}
	if job, err := s.Schedule(ctx, "schedule"); err != nil || job.LastRun != 200 {
		t.Fatalf("missing schedule watermark: %+v %v", job, err)
	}
	if old, err := s.MessagesAfter(ctx, "old", 0); err != nil || len(old) != 0 {
		t.Fatalf("bookmark fed legacy work: %+v %v", old, err)
	}
	botAppend(t, s, botEvent(event.TriggerFired, event.ActorSystem, "old", 201, event.TriggerPayload{
		Key: "legacy", MessageID: "legacy-input", Content: "legacy text",
	}))
	if old, err := s.MessagesAfter(ctx, "old", 0); err != nil || len(old) != 1 || old[0].ID != "legacy-input" {
		t.Fatalf("legacy timer input changed: %+v %v", old, err)
	}
}

func TestBotEnableFailureIsAtomic(t *testing.T) {
	s, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	botAppend(t, s, botProject("p"))
	_, _, err = s.Write(context.Background(), func(w *Writer) error {
		if err := w.EnableBotChat(); err != nil {
			return err
		}
		return errors.New("fixture failed after backfill")
	})
	if err == nil || s.BotChatEnabled() {
		t.Fatal("failed transaction enabled bot mode")
	}
	if bs, err := s.Bots(context.Background(), true); err != nil || len(bs) != 0 {
		t.Fatalf("failed transaction left bots: %+v %v", bs, err)
	}
	botWrite(t, s, (*Writer).EnableBotChat)
}

func TestBotMessageAliasAndReferencesAreScopedAndAtomic(t *testing.T) {
	ctx := context.Background()
	s, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	botAppend(t, s, botProject("p"), botProject("q"))
	botWrite(t, s, (*Writer).EnableBotChat)
	p, lead := botConv(t, s, "p")
	_, sup := botConv(t, s, "")
	_, q := botConv(t, s, "q")
	send := func(s *Store, conv Conversation, base event.Event, r event.BotMessageRoutedPayload) (int64, error) {
		var seq int64
		_, _, err := s.Write(ctx, func(w *Writer) error {
			r.ConversationID = conv.ID
			var public int64
			var err error
			seq, public, err = w.AppendBotMessage(base, r)
			if err == nil && public <= seq {
				t.Fatal("public seq did not follow base seq")
			}
			return err
		})
		return seq, err
	}
	originalBody := "  keep whitespace\n第二行\n"
	rootSeq, err := send(s, sup, botMessage(sup.ThreadID, "root", originalBody, 201), event.BotMessageRoutedPayload{
		MessageID: "root", From: "user", Origin: "user", Kind: "chat", ClientKey: "retry", RequestHash: "hash",
		Routes: []event.BotRoute{{Recipient: "bot:sup", Authority: "instruction"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	botWrite(t, s, func(w *Writer) error {
		m, hash, err := w.BotMessageByClientKey("user", "retry")
		if err != nil || m.ID != "root" || hash != "hash" {
			t.Fatalf("bad committed key lookup: %+v %q %v", m, hash, err)
		}
		return nil
	})
	alias := event.BotMessageRoutedPayload{MessageID: "alias", From: "user", Origin: "user", Kind: "chat", HandoffBy: "sup", OriginalMessageID: "root",
		Routes: []event.BotRoute{{Recipient: "bot:" + p.ID, Authority: "instruction"}}}
	aliasSeq, err := send(s, lead, botAssistant(lead.ThreadID, "alias", "", 202), alias)
	if err != nil {
		t.Fatal(err)
	}
	m, err := s.ResolveMessage(ctx, lead.ID, "alias")
	if err != nil || m.ID != "alias" || m.Content != originalBody || m.Seq != aliasSeq || m.Seq == rootSeq || m.CreatedAt != 202 || len(m.Attachments) != 1 {
		t.Fatalf("bad alias: %+v %v", m, err)
	}
	if hit, err := s.ConversationMessages(ctx, lead.ID, nil, "keep whitespace", 5); err != nil || len(hit) != 1 || hit[0].ID != "alias" {
		t.Fatalf("alias search did not resolve root: %+v %v", hit, err)
	}
	if m, err := s.BotHandoff(ctx, lead.ID, "root"); err != nil || m.ID != "alias" {
		t.Fatalf("existing handoff not found: %+v %v", m, err)
	}
	var raw, atts string
	if err := s.db.QueryRow(`SELECT content,attachments FROM messages WHERE id='alias'`).Scan(&raw, &atts); err != nil || raw != "" || atts != "" {
		t.Fatalf("alias copied raw data: %q %q %v", raw, atts, err)
	}
	for _, id := range []string{"root", "alias"} {
		if _, err := s.ResolveMessage(ctx, q.ID, id); !errors.Is(err, ErrNotFound) {
			t.Fatalf("cross-project message visible: %v", err)
		}
	}
	alias.MessageID = "duplicate"
	if _, err := send(s, lead, botAssistant(lead.ThreadID, "duplicate", "", 203), alias); err == nil {
		t.Fatal("duplicate handoff accepted")
	}
	alias.MessageID, alias.OriginalMessageID = "nested", "alias"
	if _, err := send(s, lead, botAssistant(lead.ThreadID, "nested", "", 204), alias); !errors.Is(err, ErrBotConflict) {
		t.Fatalf("handoff of alias accepted: %v", err)
	}
	if _, err := send(s, q, botMessage(q.ThreadID, "bad-ref", "ref", 205), event.BotMessageRoutedPayload{
		MessageID: "bad-ref", From: "user", Origin: "user", Kind: "chat", Refs: []string{"alias"},
	}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-project ref accepted: %v", err)
	}
	if a, err := s.ConversationMessages(ctx, q.ID, nil, "", 10); err != nil || len(a) != 0 {
		t.Fatalf("failed ref persisted its base message: %+v %v", a, err)
	}
	if _, err := send(s, lead, botAssistant(lead.ThreadID, "quoted", "brief", 206), event.BotMessageRoutedPayload{
		MessageID: "quoted", From: "bot:" + p.ID, Origin: "bot", Kind: "delegate", QuoteID: "root", Refs: []string{"alias"},
	}); err != nil {
		t.Fatal(err)
	}
	if m, err := s.ResolveBotQuote(ctx, lead.ID, "quoted"); err != nil || m.ID != "root" || m.Content != originalBody || len(m.Attachments) != 1 {
		t.Fatalf("bad delegated quote: %+v %v", m, err)
	}
	if _, err := s.ResolveBotQuote(ctx, q.ID, "quoted"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-project quote leaked: %v", err)
	}
	for _, bad := range []string{"duplicate", "nested"} {
		if _, err := s.ResolveMessage(ctx, lead.ID, bad); !errors.Is(err, ErrNotFound) {
			t.Fatalf("failed alias persisted: %s %v", bad, err)
		}
	}
}

func TestBotOwnershipSeparatesNewJobsAndPersistedTurns(t *testing.T) {
	ctx := context.Background()
	s, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	botAppend(t, s, botProject("p"))
	botWrite(t, s, (*Writer).EnableBotChat)
	p, c := botConv(t, s, "p")
	var input int64
	botWrite(t, s, func(w *Writer) error {
		var err error
		input, _, err = w.AppendBotMessage(botMessage(c.ThreadID, "root-p", "do the task", 201), event.BotMessageRoutedPayload{
			ConversationID: c.ID, MessageID: "root-p", From: "user", Origin: "user", Kind: "chat", Routes: []event.BotRoute{{Recipient: "bot:" + p.ID, Authority: "instruction"}},
		})
		return err
	})
	appendAutoFixture(t, s, "new-task", "p", c.ThreadID, input)
	d := event.BotDelegationPayload{DelegationID: "delegation", MessageID: "delegate", Issuer: "bot:" + p.ID, Assignee: "helper:codex", BotID: p.ID, ProjectID: "p", SourceKind: "user_grant", SourceSeq: input, Scope: json.RawMessage(`{"paths":["src"]}`), ExpiresAt: 1000, Revision: 1, State: "active"}
	botWrite(t, s, func(w *Writer) error {
		if _, _, err := w.AppendBotMessage(botAssistant(c.ThreadID, "delegate", "brief", 202), event.BotMessageRoutedPayload{
			ConversationID: c.ID, MessageID: "delegate", From: d.Issuer, Origin: "bot", Kind: "delegate", QuoteID: "root-p",
		}); err != nil {
			return err
		}
		if _, err := w.Append(botEvent(event.BotDelegationPut, event.ActorSystem, c.ThreadID, 203, d)); err != nil {
			return err
		}
		_, err := w.Append(botEvent(event.BotAutoWorkAssigned, event.ActorSystem, c.ThreadID, 203, event.BotAutoWorkAssignedPayload{
			TaskID: "new-task", BotID: p.ID, DelegationID: d.DelegationID, Policy: json.RawMessage(`{"auto_merge":false}`),
		}))
		return err
	})
	if own, err := s.BotAutoWorkOwnership(ctx, "new-task"); err != nil || own.BotID != p.ID || own.DelegationID != d.DelegationID || string(own.Policy) != `{"auto_merge":false}` {
		t.Fatalf("task assignment: %+v %v", own, err)
	}
	if grant, err := s.BotDelegation(ctx, d.DelegationID); err != nil || grant.SourceSeq != input || grant.Assignee != "helper:codex" {
		t.Fatalf("stored authorization: %+v %v", grant, err)
	}
	turn := event.BotTurnStartedPayload{ConversationID: c.ID, BotID: p.ID, TurnNo: 1, Mode: "chat", InputSeq: input, PermVersion: p.PermVersion, BindingVersion: "b1", Inputs: json.RawMessage(`["root-p"]`)}
	step := event.BotTurnStepPayload{ConversationID: c.ID, TurnNo: 1, Ordinal: 0, Tool: "delegate", ArgsHash: "sha256", State: "intended"}
	botAppend(t, s, botEvent(event.BotTurnStarted, event.ActorSystem, c.ThreadID, 204, turn), botEvent(event.BotTurnStep, event.ActorSystem, c.ThreadID, 204, step))
	if got, err := s.ActiveBotTurn(ctx, p.ID); err != nil || got.InputSeq != input || string(got.Inputs) != `["root-p"]` {
		t.Fatalf("cannot recover turn: %+v %v", got, err)
	}
	step.State, step.Result = "committed", "known result"
	botAppend(t, s, botEvent(event.BotTurnStep, event.ActorSystem, c.ThreadID, 205, step))
	drift := step
	drift.ArgsHash = "different"
	if _, _, err := s.Write(ctx, func(w *Writer) error {
		_, err := w.Append(botEvent(event.BotTurnStep, event.ActorSystem, c.ThreadID, 206, drift))
		return err
	}); !errors.Is(err, ErrBotConflict) {
		t.Fatalf("step drift was accepted: %v", err)
	}
	if got, err := s.BotTurnStep(ctx, c.ID, 1, 0); err != nil || got.Result != step.Result {
		t.Fatalf("step overwritten: %+v %v", got, err)
	}
	botAppend(t, s, botEvent(event.BotTurnFinished, event.ActorSystem, c.ThreadID, 207, event.BotTurnStatePayload{BotID: p.ID, ConversationID: c.ID, TurnNo: 1, State: "done"}))
	if _, err := s.ActiveBotTurn(ctx, p.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("finished turn left active: %v", err)
	}
}
