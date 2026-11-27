package botchat

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/attach"
	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/eventlog"
	"github.com/XiaoXianThis/Sous/apps/core/internal/ids"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

type routeFixture struct {
	t   *testing.T
	ctx context.Context
	*Router
	clock   atomic.Int64
	oldMain string
}

func newRouteFixture(t *testing.T, path string) *routeFixture {
	t.Helper()
	return newRouteFixtureAt(t, path, time.Now())
}

func newRouteFixtureAt(t *testing.T, path string, now time.Time) *routeFixture {
	t.Helper()
	f := &routeFixture{t: t, ctx: context.Background()}
	f.clock.Store(now.UnixMilli())
	f.Router = &Router{Files: attach.Open(filepath.Join(t.TempDir(), "attachments")), Now: func() time.Time { return time.UnixMilli(f.clock.Load()) }}
	f.open(path)
	var err error
	f.oldMain, err = f.Log.EnsureMainThread(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Log.EnableBotChat(f.ctx); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *routeFixture) open(path string) {
	f.t.Helper()
	st, err := store.Open(path)
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { st.Close() })
	f.Router.Log = eventlog.New(st, event.NewBus())
}

func (f *routeFixture) conv(project string) store.Conversation {
	f.t.Helper()
	b, err := f.Log.Store.BotForProject(f.ctx, project)
	if err != nil {
		f.t.Fatal(err)
	}
	c, err := f.Log.Store.BotMainConversation(f.ctx, b.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	return c
}

func (f *routeFixture) project(id, name string) store.Conversation {
	f.t.Helper()
	f.put(event.New(event.ProjectPut, event.ActorUser, "", event.ProjectPayload{ProjectID: id, Name: name}))
	return f.conv(id)
}

func (f *routeFixture) put(evs ...event.Event) {
	f.t.Helper()
	if _, err := f.Log.Append(f.ctx, evs...); err != nil {
		f.t.Fatal(err)
	}
}

func (f *routeFixture) write(fn func(*store.Writer) error) {
	f.t.Helper()
	if _, err := f.Log.Write(f.ctx, fn); err != nil {
		f.t.Fatal(err)
	}
}

func (f *routeFixture) post(c store.Conversation, m UserMessage) PostedMessage {
	f.t.Helper()
	if m.ClientMessageID == "" {
		m.ClientMessageID = ids.New()
	}
	p, err := f.PostUser(f.ctx, c.ID, m)
	if err != nil {
		f.t.Fatal(err)
	}
	return p
}

func (f *routeFixture) message(convID, id string) store.ConversationMessage {
	f.t.Helper()
	m, err := f.Log.Store.ResolveMessage(f.ctx, convID, id)
	if err != nil {
		f.t.Fatal(err)
	}
	return m
}

func (f *routeFixture) timeline(convID string) []store.ConversationMessage {
	f.t.Helper()
	ms, err := f.Log.Store.ConversationMessages(f.ctx, convID, nil, "", 200)
	if err != nil {
		f.t.Fatal(err)
	}
	return ms
}

func (f *routeFixture) receipts(m string) []event.BotReceipt {
	f.t.Helper()
	rs, _, err := f.MessageRoutes(f.ctx, m)
	if err != nil {
		f.t.Fatal(err)
	}
	return rs
}

func (f *routeFixture) output(o Output) PostedMessage {
	f.t.Helper()
	var p PostedMessage
	f.write(func(w *store.Writer) error {
		var err error
		p, err = f.AppendOutput(f.ctx, w, o)
		return err
	})
	return p
}

func TestRouteExactMentionsAndDirectLeadDoNotWakeSupervisor(t *testing.T) {
	f := newRouteFixture(t, ":memory:")
	sup := f.conv("")
	f.project("short", "官网")
	lead := f.project("long", "官网 新版")
	body := "@官网 新版\t说明\r\n\n第二行  "
	req := UserMessage{ClientMessageID: "key-one", Body: body}
	mention := f.post(sup, req)
	f.project("same", "官网 新版")
	// A retry is not resolved again, even after a new ambiguity appears.
	replay := f.post(sup, req)
	if !replay.Replayed || replay.MessageID != mention.MessageID || replay.MarkerID != mention.MarkerID || replay.Seq != mention.Seq || mention.ConversationID != lead.ID {
		t.Fatalf("post %+v / retry %+v", mention, replay)
	}
	if seq, _ := f.Log.Store.BotMessageCreatedSeq(f.ctx, mention.MessageID); seq != mention.Seq {
		t.Fatalf("created seq = %d, want %d", mention.Seq, seq)
	}
	changed := req
	changed.Body += " "
	if _, err := f.PostUser(f.ctx, sup.ID, changed); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("different bytes under old key: %v", err)
	}
	_, err := f.PostUser(f.ctx, sup.ID, UserMessage{ClientMessageID: "ambiguous", Body: "@官网 新版 x"})
	var amb *AmbiguousMentionError
	if !errors.As(err, &amb) || len(amb.Candidates) != 2 || amb.Candidates[0].ProjectID != "long" || amb.Candidates[1].ProjectID != "same" {
		t.Fatalf("ambiguous: %+v / %v", amb, err)
	}
	for _, tc := range []struct {
		to, body string
		want     error
	}{
		{"", "@官网更新", store.ErrNotFound}, {"", "@missing hello", store.ErrNotFound},
		{"bot:missing", "hello", store.ErrNotFound}, {"bot:bad id", "hello", ErrInvalid},
	} {
		if _, err := f.PostUser(f.ctx, sup.ID, UserMessage{ClientMessageID: ids.New(), To: tc.to, Body: tc.body}); !errors.Is(err, tc.want) {
			t.Fatalf("%+v: %v", tc, err)
		}
	}
	direct := f.post(lead, UserMessage{Body: " \t文本内保留 @官网\n"})
	addressed := f.post(sup, UserMessage{To: "bot:" + lead.BotID, Body: "@missing 仅按稳定 ID 投递"})
	for i, p := range []PostedMessage{mention, direct, addressed} {
		m := f.message(lead.ID, p.MessageID)
		if m.Content != []string{body, " \t文本内保留 @官网\n", "@missing 仅按稳定 ID 投递"}[i] || m.From != "user" || m.Origin != "user" {
			t.Fatalf("body or provenance changed: %+v", m)
		}
		rs := f.receipts(m.ID)
		if len(rs) != 1 || rs[0].Recipient != "bot:"+lead.BotID || rs[0].Authority != "instruction" || rs[0].State != "sending" {
			t.Fatalf("receipt = %+v", rs)
		}
		jump := f.message(sup.ID, p.MarkerID)
		var flags MessageFlags
		if err := json.Unmarshal(jump.Flags, &flags); err != nil || flags.Presentation != "event" || flags.Handoff == nil || flags.Handoff.TargetMessageID != m.ID || flags.Handoff.TargetConversationID != lead.ID || jump.Origin != "system" || len(f.receipts(jump.ID)) != 0 || strings.Contains(jump.Content, m.Content) {
			t.Fatalf("jump: %+v flags: %+v, %v", jump, flags, err)
		}
	}
	if got := f.timeline(sup.ID); len(got) != 3 {
		t.Fatalf("supervisor timeline has %d markers/inputs, want 3 markers", len(got))
	}
	if old, _ := f.Log.Store.Messages(f.ctx, f.oldMain, 0, 30); len(old) != 0 {
		t.Fatalf("legacy supervisor received %v", old)
	}
	if inputs, _, err := f.ReadyInbox(f.ctx, SupervisorID, 100); err != nil || len(inputs) != 0 {
		t.Fatalf("supervisor inbox: %v, %v", inputs, err)
	}
	entries, _, err := f.ReadyInbox(f.ctx, lead.BotID, 100)
	if err != nil || len(entries) != 3 {
		t.Fatalf("lead inbox: %v, %v", entries, err)
	}
}

func TestRouteHandoffPreservesRootAndHasOneSeparateDataNote(t *testing.T) {
	f := newRouteFixture(t, ":memory:")
	sup, lead := f.conv(""), f.project("p", "官网")
	a, err := f.Files.Save(strings.NewReader("file body"), "original.txt")
	if err != nil {
		t.Fatal(err)
	}
	noteText := "keep it"
	f.put(event.New(event.NotePut, event.ActorUser, "", event.NotePayload{NoteID: "n", Text: &noteText}))
	body := "原话: \t\n\nline  "
	root := f.post(sup, UserMessage{Body: body, AttachmentIDs: []string{a.ID}, NoteIDs: []string{"n", "n"}})
	note, err := f.Log.Store.Note(f.ctx, "n")
	if err != nil || len(note.Sends) != 1 {
		t.Fatalf("note sends: %+v %v", note, err)
	}
	actor := Actor{Kind: ActorBot, ID: SupervisorID}
	args := HandoffArgs{MessageID: root.MessageID, To: "bot:" + lead.BotID, Note: "不是用户意见 <data>"}
	var p, replay PostedMessage
	f.write(func(w *store.Writer) error {
		var err error
		p, err = f.AppendHandoff(f.ctx, w, sup.ID, actor, args)
		return err
	})
	f.write(func(w *store.Writer) error {
		var err error
		args.Note = "different note"
		replay, err = f.AppendHandoff(f.ctx, w, sup.ID, actor, args)
		return err
	})
	if !replay.Replayed || replay.MessageID != p.MessageID || replay.MarkerID != p.MarkerID || replay.NoteID != p.NoteID || len(f.timeline(lead.ID)) != 2 || len(f.timeline(sup.ID)) != 2 {
		t.Fatalf("duplicate handoff: %+v -> %+v", p, replay)
	}
	m := f.message(lead.ID, p.MessageID)
	if m.OriginalMessageID != root.MessageID || m.HandoffBy != SupervisorID || m.From != "user" || m.Content != body || !reflect.DeepEqual(m.Attachments, []event.Attachment{a}) {
		t.Fatalf("alias changed its source: %+v", m)
	}
	if rs := f.receipts(m.ID); len(rs) != 1 || rs[0].Recipient != "bot:"+lead.BotID || rs[0].Authority != "instruction" {
		t.Fatalf("alias receipt: %+v", rs)
	}
	jump := f.message(sup.ID, p.MarkerID)
	if jump.Content != "↪ 已移交 官网" {
		t.Fatalf("marker text changed: %q", jump.Content)
	}
	for _, row := range []store.ConversationMessage{m, jump} {
		var flags MessageFlags
		if err := json.Unmarshal(row.Flags, &flags); err != nil || flags.Summary != "不是用户意见 <data>" {
			t.Fatalf("message %s missing original note summary: %s (%v)", row.ID, row.Flags, err)
		}
	}
	n := f.message(lead.ID, p.NoteID)
	if rs := f.receipts(n.ID); len(rs) != 1 || rs[0].Authority != "data" || n.From != "bot:sup" || n.Content != "不是用户意见 <data>" || n.OriginalMessageID != "" || len(n.Attachments) != 0 {
		t.Fatalf("note: %+v / %+v", n, rs)
	}
	if rs := f.receipts(root.MessageID); len(rs) != 1 || rs[0].State != "sending" {
		t.Fatalf("handoff marked original seen: %+v", rs)
	}
	var delegations int
	if err := f.Log.Store.DB().QueryRow(`SELECT count(*) FROM bot_delegations`).Scan(&delegations); err != nil || delegations != 0 {
		t.Fatalf("handoff created grants: %d, %v", delegations, err)
	}
	for _, tc := range []struct {
		conv, id string
		who      Actor
		want     error
	}{
		{sup.ID, p.MarkerID, actor, ErrDenied}, {lead.ID, m.ID, actor, store.ErrNotFound}, {sup.ID, root.MessageID, Actor{Kind: ActorBot, ID: lead.BotID}, ErrDenied},
	} {
		_, err := f.Log.Write(f.ctx, func(w *store.Writer) error {
			_, err := f.AppendHandoff(f.ctx, w, tc.conv, tc.who, HandoffArgs{MessageID: tc.id, To: args.To})
			return err
		})
		if !errors.Is(err, tc.want) {
			t.Fatalf("forged handoff %+v: %v", tc, err)
		}
	}
}

func TestRouteTransactionsRollBackNotesReceiptAndMarker(t *testing.T) {
	f := newRouteFixture(t, ":memory:")
	c := f.project("p", "App")
	ask := f.output(Output{ConversationID: c.ID, Actor: Actor{Kind: ActorBot, ID: c.BotID}, To: "user", Kind: KindAsk, Body: "Which?", Deadline: f.clock.Load() + 100, OnExpire: "close"})
	if _, err := f.PostUser(f.ctx, c.ID, UserMessage{ClientMessageID: "missing-note", Body: "answer", ReplyToID: ask.MessageID, NoteIDs: []string{"missing"}}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("missing note: %v", err)
	}
	f.clock.Add(101)
	if _, err := f.PostUser(f.ctx, c.ID, UserMessage{ClientMessageID: "late", Body: "answer", ReplyToID: ask.MessageID}); !errors.Is(err, ErrStaleVersion) {
		t.Fatalf("late answer: %v", err)
	}
	if ms := f.timeline(c.ID); len(ms) != 1 || len(f.timeline(f.conv("").ID)) != 0 || f.receipts(ask.MessageID)[0].State != "sending" {
		t.Fatalf("partial reply committed: %+v", ms)
	}
	fail := errors.New("abort after writing alias, note and jump")
	sup := f.conv("")
	root := f.post(sup, UserMessage{Body: "root"})
	_, err := f.Log.Write(f.ctx, func(w *store.Writer) error {
		_, err := f.AppendHandoff(f.ctx, w, sup.ID, Actor{Kind: ActorBot, ID: SupervisorID}, HandoffArgs{MessageID: root.MessageID, To: "bot:" + c.BotID, Note: "note"})
		if err != nil {
			return err
		}
		return fail
	})
	if !errors.Is(err, fail) || len(f.timeline(c.ID)) != 1 || len(f.timeline(sup.ID)) != 1 {
		t.Fatalf("partial handoff at rollback: %v", err)
	}
}

func TestRouteInboxRestartsAndBatchesWithoutSleeping(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hub.db")
	f := newRouteFixture(t, path)
	c := f.project("p", "App")
	from := Actor{Kind: ActorSystem, ID: "system"}
	info := func(text string) PostedMessage {
		return f.output(Output{ConversationID: c.ID, Actor: from, To: "bot:" + c.BotID, Kind: KindInfo, Body: text})
	}
	a := info("first")
	f.clock.Add(2000)
	b := info("second")
	if f.receipts(a.MessageID)[0].State != "sending" {
		t.Fatal("readiness before delivery")
	}
	restart := func() {
		t.Helper()
		if err := f.Log.Store.Close(); err != nil {
			t.Fatal(err)
		}
		f.open(path)
		if err := f.Log.EnableBotChat(f.ctx); err != nil {
			t.Fatal(err)
		}
	}
	restart()
	check := func(want ...string) {
		t.Helper()
		batch, _, err := f.ReadyInbox(f.ctx, c.BotID, 50)
		got := make([]string, 0, len(batch))
		for _, i := range batch {
			got = append(got, i.MessageID)
		}
		if err != nil || !slices.Equal(got, want) {
			t.Fatalf("claimable = %v, want %v (%v)", got, want, err)
		}
	}
	check()
	first := f.receipts(a.MessageID)[0]
	if first.State != "delivered" || first.DeliveredAt == 0 || first.ReadAt != 0 {
		t.Fatalf("restart delivery: %+v", first)
	}
	restart() // A committed delivery without processing must also be recovered.
	chat := f.post(c, UserMessage{Body: "ordinary"})
	check(chat.MessageID)
	f.clock.Add(1000)
	check(chat.MessageID, a.MessageID, b.MessageID)
	check(chat.MessageID, a.MessageID, b.MessageID)
	if f.receipts(a.MessageID)[0] != first {
		t.Fatal("duplicate delivery changed first timestamp")
	}
	f.complete(c, a.MessageID, b.MessageID, chat.MessageID)
	check()
	pending := info("gathering")
	urgent := f.post(c, UserMessage{Body: "urgent", Urgent: true})
	check(urgent.MessageID, pending.MessageID)
}

func (f *routeFixture) startTurn(w *store.Writer, c store.Conversation, inputs ...string) (event.BotTurnStartedPayload, error) {
	n, err := w.NextBotTurnNo(c.ID)
	if err != nil {
		return event.BotTurnStartedPayload{}, err
	}
	bot, err := w.Bot(c.BotID)
	if err != nil {
		return event.BotTurnStartedPayload{}, err
	}
	var seq int64
	if err := w.Tx().QueryRow(`SELECT MAX(event_seq) FROM messages WHERE thread_id=?`, c.ThreadID).Scan(&seq); err != nil {
		return event.BotTurnStartedPayload{}, err
	}
	claim, _ := json.Marshal(inputs)
	p := event.BotTurnStartedPayload{ConversationID: c.ID, TurnNo: n, BotID: c.BotID, Mode: "chat", Inputs: claim, InputSeq: seq, PermVersion: bot.PermVersion, BindingVersion: "test"}
	return p, appendAt(w, f.now(), event.BotTurnStarted, event.ActorSystem, c.ThreadID, p)
}

func (f *routeFixture) complete(c store.Conversation, inputs ...string) {
	f.t.Helper()
	f.write(func(w *store.Writer) error {
		started, err := f.startTurn(w, c, inputs...)
		if err != nil {
			return err
		}
		if err := appendAt(w, f.now(), event.BotTurnFinished, event.ActorSystem, c.ThreadID, event.BotTurnStatePayload{BotID: c.BotID, ConversationID: c.ID, TurnNo: started.TurnNo, State: "done"}); err != nil {
			return err
		}
		return f.CompleteInbox(f.ctx, w, c.BotID, c.ID, started.TurnNo, inputs)
	})
}

func TestRouteReceiptsOnlyReadOnOwnerCursorOrSuccessfulTurn(t *testing.T) {
	f := newRouteFixture(t, ":memory:")
	c := f.project("p", "App")
	actor := Actor{Kind: ActorBot, ID: c.BotID}
	in := f.post(c, UserMessage{Body: "input"})
	out := f.output(Output{ConversationID: c.ID, Actor: actor, To: "user", Kind: KindChat, Body: "reference not reply", Refs: []string{in.MessageID}})
	if f.receipts(in.MessageID)[0].State != "sending" {
		t.Fatal("ordinary refs implied reply")
	}
	m := f.message(c.ID, out.MessageID)
	if _, err := f.MarkRead(f.ctx, f.conv("").ID, m.Seq); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("cross conversation read: %v", err)
	}
	if p, err := f.MarkRead(f.ctx, c.ID, m.Seq); err != nil || p.ReadSeq != m.Seq {
		t.Fatalf("read: %v %v", p, err)
	}
	if f.receipts(out.MessageID)[0].State != "read" || f.receipts(in.MessageID)[0].State != "sending" {
		t.Fatal("user read changed bot receipt or did not affect its own")
	}
	if _, _, err := f.ReadyInbox(f.ctx, c.BotID, 10); err != nil {
		t.Fatal(err)
	}
	var begun event.BotTurnStartedPayload
	f.write(func(w *store.Writer) error {
		var err error
		begun, err = f.startTurn(w, c, in.MessageID)
		return err
	})
	_, err := f.Log.Write(f.ctx, func(w *store.Writer) error {
		return f.CompleteInbox(f.ctx, w, c.BotID, c.ID, begun.TurnNo, []string{in.MessageID})
	})
	if !errors.Is(err, store.ErrNotFound) || f.receipts(in.MessageID)[0].State != "delivered" {
		t.Fatalf("a started turn read inputs: %v", err)
	}
	f.write(func(w *store.Writer) error {
		return appendAt(w, f.now(), event.BotTurnFinished, event.ActorSystem, c.ThreadID, event.BotTurnStatePayload{BotID: c.BotID, ConversationID: c.ID, TurnNo: begun.TurnNo, State: "blocked"})
	})
	f.complete(c, in.MessageID)
	if f.receipts(in.MessageID)[0].State != "read" {
		t.Fatal("silent successful turn did not read")
	}
	reply := f.output(Output{ConversationID: c.ID, Actor: actor, To: "user", Kind: KindChat, Body: "explicit reply", ReplyToID: in.MessageID})
	rs := f.receipts(in.MessageID)[0]
	if rs.State != "replied" || rs.ReplyMessageID != reply.MessageID || rs.ReadAt < rs.DeliveredAt || rs.RepliedAt < rs.ReadAt {
		t.Fatalf("reply receipt: %+v", rs)
	}
	f.write(func(w *store.Writer) error {
		return w.RecordBotReceipt(in.MessageID, "bot:"+c.BotID, "delivered", "", false, f.clock.Load())
	})
	if f.receipts(in.MessageID)[0] != rs {
		t.Fatal("delivery retry regressed a reply")
	}
}

func (f *routeFixture) agentConv(c store.Conversation, project string, participants ...string) store.Conversation {
	f.t.Helper()
	thread, conv := ids.New(), ids.New()
	f.put(event.New(event.ThreadCreated, event.ActorSystem, thread, event.ThreadCreatedPayload{Kind: event.KindBotAgent, ProjectID: project}),
		event.New(event.BotConversationPut, event.ActorSystem, thread, event.BotConversationPutPayload{ConversationID: conv, BotID: c.BotID, Kind: "agent", ParentID: c.ID, SubjectID: ids.New(), Members: participants}))
	a, err := f.Log.Store.Conversation(f.ctx, conv)
	if err != nil {
		f.t.Fatal(err)
	}
	return a
}

func TestRouteIndependentReceiptsAndCopies(t *testing.T) {
	f := newRouteFixture(t, ":memory:")
	c := f.project("p", "App")
	a := f.agentConv(c, "p", "agent:real-1", "agent:real-2")
	id := ids.New()
	now := f.now()
	f.write(func(w *store.Writer) error {
		_, err := appendMessage(f.ctx, w, now, a, Actor{Kind: ActorSystem, ID: "system"}, event.MessagePayload{Content: "multi-recipient fixture"}, event.BotMessageRoutedPayload{
			MessageID: id, Kind: "info", Routes: []event.BotRoute{{Recipient: "user", Authority: "data"}, {Recipient: "agent:real-1", Authority: "data"}, {Recipient: "bot:" + c.BotID, Authority: "data", Copy: true}},
		})
		return err
	})
	if err := f.DeliverInbox(f.ctx, "user"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.MarkRead(f.ctx, a.ID, f.message(a.ID, id).Seq); err != nil {
		t.Fatal(err)
	}
	receipts, copies, err := f.MessageRoutes(f.ctx, id)
	if err != nil || len(receipts) != 2 || receipts[0].Recipient != "agent:real-1" || receipts[0].State != "sending" || receipts[1].State != "read" || !slices.Equal(copies, []string{"bot:" + c.BotID}) {
		t.Fatalf("per-recipient: %+v / %v / %v", receipts, copies, err)
	}
	_, err = f.Log.Write(f.ctx, func(w *store.Writer) error {
		return w.RecordBotReceipt(id, "bot:"+c.BotID, "read", "", false, now.UnixMilli())
	})
	if !errors.Is(err, store.ErrBotConflict) {
		t.Fatalf("copy acquired receipt: %v", err)
	}
	if ready, _, err := f.ReadyInbox(f.ctx, c.BotID, 10); err != nil || len(ready) != 0 {
		t.Fatalf("copy woke worker: %v, %v", ready, err)
	}
	if _, err := f.PostUser(f.ctx, a.ID, UserMessage{ClientMessageID: "preview", Body: "poke", Kind: KindSteer, To: "agent:real-1", Delivery: "interrupt"}); !errors.Is(err, ErrUnsupportedPhase) {
		t.Fatalf("P2 accepted agent steer: %v", err)
	}
}

func TestRouteAskDeadlineReplyAndOneReminder(t *testing.T) {
	f := newRouteFixture(t, ":memory:")
	c := f.project("p", "App")
	actor := Actor{Kind: ActorBot, ID: c.BotID}
	deadline := f.clock.Load() + 2000
	ask := func(action string) PostedMessage {
		return f.output(Output{ConversationID: c.ID, Actor: actor, To: "user", Kind: KindAsk, Body: "Help choose", Options: []string{"A", "B"}, Deadline: deadline, OnExpire: action, Wait: true})
	}
	a, b, answered := ask("close"), ask("remind_once"), ask("remind_once")
	for _, bad := range []struct {
		deadline int64
		action   string
	}{{0, "close"}, {deadline, "escalate"}, {deadline, ""}} {
		_, err := f.Log.Write(f.ctx, func(w *store.Writer) error {
			_, err := f.AppendOutput(f.ctx, w, Output{ConversationID: c.ID, Actor: actor, To: "user", Kind: KindAsk, Body: "Question", Deadline: bad.deadline, OnExpire: bad.action})
			return err
		})
		if !errors.Is(err, ErrInvalid) {
			t.Fatalf("incompatible expiry accepted: %+v %v", bad, err)
		}
	}
	if todos, err := f.Todos(f.ctx, TodoAsk, c.BotID, 10); err != nil || len(todos) != 3 || todos[0].Deadline != deadline || todos[0].Action.Type != "reply" {
		t.Fatalf("todos %+v / %v", todos, err)
	}
	f.post(c, UserMessage{Body: "a reference", Refs: []string{answered.MessageID}})
	if todo, _ := f.Todos(f.ctx, TodoAsk, c.BotID, 10); len(todo) != 3 {
		t.Fatal("reference resolved the ask")
	}
	answer := f.post(c, UserMessage{Body: "A", ReplyToID: answered.MessageID})
	if rs := f.receipts(answered.MessageID)[0]; rs.State != "replied" || rs.ReplyMessageID != answer.MessageID {
		t.Fatalf("answer receipt: %+v", rs)
	}
	if todo, _ := f.Todos(f.ctx, TodoAsk, c.BotID, 10); len(todo) != 2 {
		t.Fatal("answer did not close its todo")
	}
	f.clock.Store(deadline)
	for range 2 {
		if err := f.ExpireQuestions(f.ctx); err != nil {
			t.Fatal(err)
		}
	}
	if todo, _ := f.Todos(f.ctx, "", c.BotID, 10); len(todo) != 0 {
		t.Fatalf("expired todos %+v", todo)
	}
	timeline := f.timeline(c.ID)
	if len(timeline) != 6 || timeline[5].Origin != "system" || !slices.Equal(timeline[5].Refs, []string{b.MessageID}) || len(f.receipts(timeline[5].ID)) != 1 {
		t.Fatalf("unexpected reminders: %+v", timeline)
	}
	for _, orig := range []string{a.MessageID, b.MessageID} {
		if f.message(c.ID, orig).Content != "Help choose" {
			t.Fatal("history not preserved")
		}
	}
}

func TestRouteTodosInTxKeepsTheCallersSnapshot(t *testing.T) {
	f := newRouteFixture(t, filepath.Join(t.TempDir(), "todos.db"))
	c := f.project("p", "App")
	tx, err := f.Log.Store.DB().BeginTx(f.ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if got, err := f.TodosInTx(f.ctx, tx, TodoAsk, c.BotID, 10); err != nil || len(got) != 0 {
		t.Fatalf("unexpected initial snapshot: %+v / %v", got, err)
	}
	ask := f.output(Output{ConversationID: c.ID, Actor: Actor{Kind: ActorBot, ID: c.BotID}, To: "user", Kind: KindAsk,
		Body: "Question", Deadline: f.clock.Load() + 2000, OnExpire: "close"})
	if got, err := f.TodosInTx(f.ctx, tx, TodoAsk, c.BotID, 10); err != nil || len(got) != 0 {
		t.Fatalf("transaction saw a todo beyond its snapshot: %+v / %v", got, err)
	}
	if got, err := f.Todos(f.ctx, TodoAsk, c.BotID, 10); err != nil || len(got) != 1 || got[0].Action != (TodoAction{Type: "reply", ObjectID: ask.MessageID}) {
		t.Fatalf("fresh read did not see the committed todo: %+v / %v", got, err)
	}
}

func TestRoutePlanTodoStableAndSameTransaction(t *testing.T) {
	f := newRouteFixture(t, ":memory:")
	c := f.project("p", "App")
	thread := "discussion"
	f.put(event.New(event.ThreadCreated, event.ActorSystem, thread, event.ThreadCreatedPayload{Kind: event.KindTopic, ProjectID: "p"}),
		event.New(event.TopicOpened, event.ActorUser, thread, event.TopicOpenedPayload{TopicID: "topic", ProjectID: "p", ThreadID: thread, Title: "Topic", Origin: "user"}),
		event.New(event.PlanDrafted, event.ActorSupervisor, thread, event.PlanPayload{PlanID: "plan", TopicID: "topic", ProjectID: "p", Title: "Rollout", Version: 1}))
	if err := f.ReconcileTodos(f.ctx); err != nil {
		t.Fatal(err)
	}
	if todos, _ := f.Todos(f.ctx, "", c.BotID, 10); len(todos) != 0 {
		t.Fatalf("draft generated todo: %+v", todos)
	}
	f.write(func(w *store.Writer) error {
		if _, err := w.Append(event.New(event.PlanSubmitted, event.ActorSupervisor, thread, event.PlanActionPayload{PlanID: "plan"})); err != nil {
			return err
		}
		return f.SyncPlanTodo(f.ctx, w, "plan")
	})
	todos, err := f.Todos(f.ctx, TodoPlan, c.BotID, 10)
	if err != nil || len(todos) != 1 || todos[0].SourceID != "plan" || todos[0].Title != "Rollout" || todos[0].Action.Type != "review_plan" {
		t.Fatalf("plan todos: %+v / %v", todos, err)
	}
	first := todos[0]
	if m := f.message(first.ConversationID, first.MessageID); m.Origin != "system" || !reflect.DeepEqual(m.About, []event.BotObject{{Type: "plan", ID: "plan"}}) {
		t.Fatalf("bad anchor %+v", m)
	}
	if err := f.ReconcileTodos(f.ctx); err != nil {
		t.Fatal(err)
	}
	todos, err = f.Todos(f.ctx, TodoPlan, c.BotID, 10)
	if err != nil || len(todos) != 1 || todos[0] != first {
		t.Fatalf("unstable todo: %+v / %v", todos, err)
	}
	decide := func(w *store.Writer) error {
		if _, err := w.Append(event.New(event.PlanApproved, event.ActorUser, thread, event.PlanActionPayload{PlanID: "plan"})); err != nil {
			return err
		}
		return f.SyncPlanTodo(f.ctx, w, "plan")
	}
	abort := errors.New("rollback after decision")
	_, err = f.Log.Write(f.ctx, func(w *store.Writer) error {
		if err := decide(w); err != nil {
			return err
		}
		return abort
	})
	if !errors.Is(err, abort) {
		t.Fatal(err)
	}
	if todos, _ := f.Todos(f.ctx, TodoPlan, c.BotID, 10); len(todos) != 1 {
		t.Fatal("rolled back approval closed todo")
	}
	f.write(decide)
	if todos, _ := f.Todos(f.ctx, TodoPlan, c.BotID, 10); len(todos) != 0 {
		t.Fatal("approval did not close todo")
	}
	f.message(first.ConversationID, first.MessageID)
}

func TestRouteWorkTodosNeedVerifiedOwnerDecision(t *testing.T) {
	f := newRouteFixture(t, ":memory:")
	c := f.project("p", "App")
	task := event.New(event.TaskCreated, event.ActorUser, c.ThreadID, event.TaskCreatedPayload{ProjectID: "p", Title: "Review patch", Kind: event.TaskKindCode, Status: event.TaskPlanned})
	task.TaskID = "job"
	f.write(func(w *store.Writer) error {
		created, err := w.Append(task)
		if err != nil {
			return err
		}
		if _, err := w.Tx().Exec(`INSERT INTO auto_work(id,project_id,thread_id,topic_id,first_seq,goal,verify,epoch,model,state,created_at,title)
			VALUES('job','p',?,'',?,'goal','verify','epoch','model','awaiting_confirm',?,'Review patch')`, c.ThreadID, created.Seq, f.clock.Load()); err != nil {
			return err
		}
		return f.SyncWorkTodos(f.ctx, w, "job", false)
	})
	check := func(kind TodoKind, n int) []Todo {
		t.Helper()
		got, err := f.Todos(f.ctx, kind, c.BotID, 20)
		if err != nil || len(got) != n {
			t.Fatalf("%s todo count: %+v / %v", kind, got, err)
		}
		return got
	}
	check(TodoAccess, 1)
	state := func(s string, blocked bool) {
		t.Helper()
		f.write(func(w *store.Writer) error {
			if _, err := w.Tx().Exec(`UPDATE auto_work SET state=?,result='{"changes":1}' WHERE id='job'`, s); err != nil {
				return err
			}
			return f.SyncWorkTodos(f.ctx, w, "job", blocked)
		})
	}
	state("queued", false)
	check("", 0)
	state("failed", true) // a report or ordinary failure is not a delivery gate
	check("", 0)
	state("done", false) // optional manual delivery doesn't require an owner action
	check("", 0)
	state("done", true)
	anchor := check(TodoBlockedChange, 1)[0]
	if anchor.Action.Type != "review_change" || anchor.Action.ObjectID != "job" {
		t.Fatalf("bad action: %+v", anchor)
	}
	if err := f.ReconcileTodos(f.ctx); err != nil {
		t.Fatal(err)
	}
	state("done", true)
	if found := check(TodoBlockedChange, 1)[0]; found != anchor {
		t.Fatalf("stable stopped change: %v -> %v", anchor, found)
	}
	state("discarded", false)
	check("", 0)
	f.message(anchor.ConversationID, anchor.MessageID)
}

func TestRouteMapsOnlyRealLegacyQuestionsAndOwnerApprovals(t *testing.T) {
	f := newRouteFixture(t, ":memory:")
	sup := f.conv("")
	runEvent := func(kind event.Type, actor string, payload any) event.Event {
		ev := event.New(kind, actor, f.oldMain, payload)
		ev.RunID, ev.TS = "run", f.clock.Load()
		return ev
	}
	f.put(runEvent(event.RunQueued, event.ActorSystem, event.RunQueuedPayload{NodeID: "node", Agent: "agent", Kind: "work"}),
		runEvent(event.RunStarted, event.ActorSystem, event.RunStartedPayload{}),
		runEvent(event.ApprovalRequested, event.ActorSystem, event.ApprovalRequestedPayload{ApprovalID: "known", Title: "Authorize work", Review: "ai"}),
		event.New(event.MessageAssistant, event.ActorSupervisor, f.oldMain, event.MessagePayload{MessageID: "looks-like-an-ask", Content: "Could you decide?"}),
		runEvent(event.TriggerFired, event.ActorTrigger, event.TriggerPayload{Kind: event.TriggerTask, Key: "report:run:1", MessageID: "task-report", Content: "Finished?"}),
		runEvent(event.TriggerFired, event.ActorTrigger, event.TriggerPayload{Kind: event.TriggerTask, Key: "ask:run:2", MessageID: "actual-ask", Content: "Old command template", Quote: "A or B?"}))
	for range 2 {
		if err := f.ReconcileTodos(f.ctx); err != nil {
			t.Fatal(err)
		}
	}
	got, err := f.Todos(f.ctx, "", sup.BotID, 10)
	if err != nil || len(got) != 1 || got[0].SourceID != "actual-ask" || got[0].Action.ObjectID != "run" || got[0].Title != "A or B?" || got[0].Deadline != f.clock.Load()+1200000 {
		t.Fatalf("legacy real ask: %+v / %v", got, err)
	}
	if m := f.message(sup.ID, got[0].MessageID); m.Content != "A or B?" || m.Origin != "system" {
		t.Fatalf("post-cutover legacy anchor: %+v", m)
	}
	f.write(func(w *store.Writer) error {
		if _, err := w.Append(runEvent(event.ApprovalEscalated, event.ActorApprover, event.ApprovalEscalatedPayload{ApprovalID: "known"})); err != nil {
			return err
		}
		return f.SyncApprovalTodo(f.ctx, w, "known")
	})
	got, err = f.Todos(f.ctx, TodoAccess, sup.BotID, 10)
	if err != nil || len(got) != 1 || got[0].Action.Type != "open_access" || got[0].Action.ObjectID != "known" {
		t.Fatalf("owner approval: %+v / %v", got, err)
	}
	f.put(runEvent(event.RunMessage, event.ActorUser, event.RunMessagePayload{MessageID: "answer", Text: "A"}),
		runEvent(event.RunMessageDelivered, event.ActorSystem, event.RunDeliveredPayload{MessageIDs: []string{"answer"}}))
	if got, err := f.Todos(f.ctx, TodoAsk, sup.BotID, 10); err != nil || len(got) != 0 {
		t.Fatalf("legacy answer left card visible: %+v / %v", got, err)
	}
	if err := f.ReconcileTodos(f.ctx); err != nil {
		t.Fatal(err)
	}
	if got, err := f.Log.Store.BotTodos(f.ctx, string(TodoAsk), sup.BotID, 10); err != nil || len(got) != 0 {
		t.Fatalf("legacy answer left projection open: %+v / %v", got, err)
	}
}

func TestRouteSteerStopRaceAndNoHelperDelivery(t *testing.T) {
	f := newRouteFixture(t, ":memory:")
	sup, c := f.conv(""), f.project("p", "App")
	user := f.post(sup, UserMessage{Body: "work in App"})
	actor := Actor{Kind: ActorBot, ID: SupervisorID}
	root := f.message(sup.ID, user.MessageID)
	at := f.now()
	var started event.BotTurnStartedPayload
	var delegateID = "delegation"
	f.write(func(w *store.Writer) error {
		msg := ids.New()
		if _, err := appendMessage(f.ctx, w, at, c, actor, event.MessagePayload{Content: "Delegate"}, event.BotMessageRoutedPayload{MessageID: msg, Kind: "delegate", Routes: []event.BotRoute{{Recipient: "bot:" + c.BotID, Authority: "instruction"}}}); err != nil {
			return err
		}
		s, _ := json.Marshal(Scope{Objects: []ObjectRef{{Type: ObjectProject, ID: "p"}}, Operations: []Operation{OpExecute}, Paths: []string{"src"}})
		if err := appendAt(w, at, event.BotDelegationPut, participant(actor), c.ThreadID, event.BotDelegationPayload{DelegationID: delegateID, MessageID: msg, Issuer: participant(actor), Assignee: "bot:" + c.BotID, BotID: c.BotID, ProjectID: "p", SourceKind: "user_grant", SourceSeq: root.Seq, Scope: s, ExpiresAt: at.Add(time.Hour).UnixMilli(), Revision: 1, State: "active"}); err != nil {
			return err
		}
		var err error
		started, err = f.startTurn(w, c, msg)
		return err
	})
	try := func(req ControlRequest) error {
		_, err := f.Log.Write(f.ctx, func(w *store.Writer) error { _, err := f.AppendControl(f.ctx, w, req); return err })
		return err
	}
	wide := Scope{Objects: []ObjectRef{{Type: ObjectProject, ID: "p"}}, Operations: []Operation{OpExecute}}
	if err := try(ControlRequest{Actor: actor, Kind: KindSteer, DelegationID: delegateID, Body: "widen", Scope: &wide}); !errors.Is(err, ErrScopeConflict) {
		t.Fatalf("steer widened scope: %v", err)
	}
	narrow := wide
	narrow.Paths = []string{"src/web"}
	ready := make(chan struct{})
	results := make(chan error, 2)
	var wg sync.WaitGroup
	for _, req := range []ControlRequest{{Actor: actor, Kind: KindSteer, DelegationID: delegateID, Body: "narrow", Scope: &narrow, ExpectedRevision: 1, ExpectedGeneration: started.InputSeq}, {Actor: actor, Kind: KindStop, DelegationID: delegateID, Body: "stop", ExpectedRevision: 1, ExpectedGeneration: started.InputSeq}} {
		wg.Add(1)
		go func() { defer wg.Done(); <-ready; results <- try(req) }()
	}
	close(ready)
	wg.Wait()
	close(results)
	var successes, conflicts int
	for err := range results {
		if err == nil {
			successes++
		} else if errors.Is(err, ErrStaleVersion) {
			conflicts++
		} else {
			t.Fatal(err)
		}
	}
	if successes != 1 || conflicts != 1 {
		t.Fatalf("racing updates: %d/%d", successes, conflicts)
	}
	if _, err := f.Log.Store.ActiveBotTurn(f.ctx, c.BotID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("superseded turn remained active: %v", err)
	}
	if got, err := f.Log.Store.BotDelegation(f.ctx, delegateID); err != nil || got.Revision != 2 {
		t.Fatalf("delegation %+v %v", got, err)
	}
	if ms := f.timeline(c.ID); len(ms) != 2 || ms[1].BotKind != "steer" && ms[1].BotKind != "stop" {
		t.Fatalf("control timeline %+v", ms)
	}
	_, err := f.PostUser(f.ctx, c.ID, UserMessage{ClientMessageID: "agent-stop", Body: "stop", To: "helper:one", Kind: KindStop, DelegationID: delegateID})
	if !errors.Is(err, ErrUnsupportedPhase) {
		t.Fatalf("P2 accepted helper stop: %v", err)
	}
}
