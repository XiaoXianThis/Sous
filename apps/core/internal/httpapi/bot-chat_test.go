package httpapi_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/XiaoXianThis/Sous/apps/core/internal/auth"
	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/config"
	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/eventlog"
	"github.com/XiaoXianThis/Sous/apps/core/internal/httpapi"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

func botEnv(t *testing.T, enabled bool) *env {
	t.Helper()
	return botEnvWith(t, ":memory:", enabled, nil)
}

func botEnvWith(t *testing.T, db string, enabled bool, setup func(*httpapi.Server, *eventlog.Log), routes ...httpapi.Routes) *env {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	cfg := &config.Hub{PublicURL: "http://localhost:8787", Dev: true, DataDir: t.TempDir()}
	log := eventlog.New(st, event.NewBus())
	main, err := log.EnsureMainThread(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"p-one", "p-two"} {
		if _, err := log.Append(ctx, event.New(event.ProjectPut, event.ActorUser, "", event.ProjectPayload{ProjectID: id, Name: "同名 项目"})); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.MessageByID(ctx, "old-msg"); err == store.ErrNotFound {
		if _, err := log.Append(ctx, event.New(event.MessageUser, event.ActorUser, main, event.MessagePayload{MessageID: "old-msg", Content: "old chat body"})); err != nil {
			t.Fatal(err)
		}
	} else if err != nil {
		t.Fatal(err)
	}
	if enabled {
		if err := log.EnableBotChat(ctx); err != nil {
			t.Fatal(err)
		}
	}
	a, err := auth.New(st, cfg)
	if err != nil {
		t.Fatal(err)
	}
	s := httpapi.New(cfg, log, a, routes...)
	if setup != nil {
		setup(s, log)
	}
	// Device authentication belongs to nodehub. Give the stream an
	// authenticated test connection here to exercise its narrower visibility.
	s.DeviceRoutes(func(h http.HandlerFunc) http.HandlerFunc { return a.Require(h).ServeHTTP })
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	jar, _ := cookiejar.New(nil)
	return &env{srv: srv, client: &http.Client{Jar: jar}, log: log, auth: a, main: main}
}

func mainBotConversation(t *testing.T, e *env, project string) store.Conversation {
	t.Helper()
	ctx := context.Background()
	b, err := e.log.Store.BotForProject(ctx, project)
	if err != nil {
		t.Fatal(err)
	}
	c, err := e.log.Store.BotMainConversation(ctx, b.ID)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestStopCollaborationRequiresWorkspaceCSRFAndClosesOnlySelected(t *testing.T) {
	e := botEnv(t, true)
	ctx := t.Context()
	a := mainBotConversation(t, e, "p-one").BotID
	b := mainBotConversation(t, e, "p-two").BotID
	var selected, other, closed store.Collaboration
	_, err := e.log.Write(ctx, func(w *store.Writer) error {
		for _, c := range []*store.Collaboration{&selected, &other, &closed} {
			var err error
			*c, err = w.CreateCollaboration(a, b, "fixture", time.Now())
			if err != nil {
				return err
			}
		}
		return w.CloseCollaboration(closed.ID, a, time.Now())
	})
	if err != nil {
		t.Fatal(err)
	}
	path := func(id string) string { return "/api/v1/bot/collaborations/" + id + "/stop" }
	if status := e.do(t, "POST", path(selected.ID), nil, nil); status != 401 {
		t.Fatalf("unauthenticated stop: %d", status)
	}
	e.login(t)
	req, err := http.NewRequestWithContext(ctx, "POST", e.srv.URL+path(selected.ID), nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := e.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 403 {
		t.Fatalf("stop without CSRF: %d", resp.StatusCode)
	}
	stop := func(id string) store.Collaboration {
		t.Helper()
		var out struct{ Collaboration store.Collaboration }
		if status := e.do(t, "POST", path(id), nil, &out); status != 200 {
			t.Fatalf("stop: %d", status)
		}
		return out.Collaboration
	}
	stopped := stop(selected.ID)
	if stopped.ID != selected.ID || !stopped.ReadOnly || stopped.EndedAt == nil || stopped.StopReason != "user_stopped" {
		t.Fatalf("wrong stop response: %+v", stopped)
	}
	if got := stop(selected.ID); got.EndedAt == nil || *got.EndedAt != *stopped.EndedAt || got.StopReason != stopped.StopReason {
		t.Fatalf("duplicate stop rewrote closure: %+v", got)
	}
	if got := stop(closed.ID); !got.ReadOnly || got.StopReason != "closed" {
		t.Fatalf("overwrote terminal state: %+v", got)
	}
	if got, err := e.log.Store.Collaboration(ctx, other.ID); err != nil || got.ReadOnly {
		t.Fatalf("closed unrelated collaboration: %+v %v", got, err)
	}
	if status := e.do(t, "POST", path("unknown"), nil, nil); status != 404 {
		t.Fatalf("unknown collaboration: %d", status)
	}
}

func TestBotChatFlagAndLegacyPaths(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(strconv.FormatBool(enabled), func(t *testing.T) {
			e := botEnv(t, enabled)
			if enabled && e.do(t, "GET", "/api/v1/bots", nil, nil) != 401 {
				t.Fatal("bot list was not authenticated")
			}
			e.login(t)
			wantList, wantLegacyRead, wantLegacyWrite := 404, 200, 202
			if enabled {
				wantList, wantLegacyRead, wantLegacyWrite = 200, 404, 409
			}
			if code := e.do(t, "GET", "/api/v1/bots", nil, nil); code != wantList {
				t.Fatalf("bots: %d", code)
			}
			path := "/api/v1/threads/" + e.main + "/messages"
			if code := e.do(t, "GET", path, nil, nil); code != wantLegacyRead {
				t.Fatalf("legacy read: %d", code)
			}
			if code := e.do(t, "POST", path, map[string]string{"content": "hello"}, nil); code != wantLegacyWrite {
				t.Fatalf("legacy write: %d", code)
			}
			if enabled {
				c := mainBotConversation(t, e, "")
				for _, prefix := range []string{"/api/v1/threads/", "/api/v1/device/threads/"} {
					if code := e.do(t, "GET", prefix+c.ThreadID+"/messages", nil, nil); code != 404 {
						t.Fatalf("backing thread visible: %d", code)
					}
				}
				if code := e.do(t, "GET", "/api/v1/conversations/"+c.ThreadID+"/messages", nil, nil); code != 404 {
					t.Fatalf("backing thread accepted as conversation id: %d", code)
				}
			}
		})
	}
}

func TestBotChatSendVisibilityPaginationAndRead(t *testing.T) {
	e := botEnv(t, true)
	e.login(t)
	sup, one, two := mainBotConversation(t, e, ""), mainBotConversation(t, e, "p-one"), mainBotConversation(t, e, "p-two")
	var list struct {
		Conversations []store.Conversation
		Next          string `json:"next_cursor"`
		LastSeq       int64  `json:"last_seq"`
	}
	if code := e.do(t, "GET", "/api/v1/conversations?limit=1", nil, &list); code != 200 || len(list.Conversations) != 1 || list.Conversations[0].ID != sup.ID || list.Next == "" || list.LastSeq == 0 {
		t.Fatalf("conversation list: %d %+v", code, list)
	}
	if code := e.do(t, "GET", "/api/v1/conversations?cursor="+url.QueryEscape(list.Next), nil, &list); code != 200 || len(list.Conversations) != 2 || list.Conversations[0].BotID == "sup" {
		t.Fatalf("conversation cursor: %d %+v", code, list)
	}
	path := func(c store.Conversation) string { return "/api/v1/conversations/" + c.ID + "/messages" }
	var res struct {
		Error struct {
			Code       string
			Candidates []botchat.MentionCandidate
		}
	}
	req := map[string]any{"client_message_id": "client-1", "body": "@同名 项目  原文\n "}
	if code := e.do(t, "POST", path(sup), req, &res); code != 409 || res.Error.Code != "ambiguous_mention" || len(res.Error.Candidates) != 2 {
		t.Fatalf("ambiguous mention: %d %+v", code, res)
	}
	if !slices.ContainsFunc(res.Error.Candidates, func(m botchat.MentionCandidate) bool { return m.BotID == one.BotID && m.ConversationID == one.ID }) {
		t.Fatalf("missing stable candidate: %+v", res.Error.Candidates)
	}
	req["to"] = "同名 项目"
	if code := e.do(t, "POST", path(sup), req, nil); code != 400 {
		t.Fatalf("display name used as to: %d", code)
	}
	req["to"] = "bot:" + one.BotID
	var posted, replay botchat.PostedMessage
	if code := e.do(t, "POST", path(sup), req, &posted); code != 202 || posted.ConversationID != one.ID || posted.Seq == 0 || posted.ReceiptState != "sending" || posted.Replayed {
		t.Fatalf("post to selected lead: %d %+v", code, posted)
	}
	if code := e.do(t, "POST", path(sup), req, &replay); code != 202 || !replay.Replayed || replay.MessageID != posted.MessageID || replay.Seq != posted.Seq {
		t.Fatalf("replay: %d %+v", code, replay)
	}
	if code := e.do(t, "GET", path(two)+"?around="+posted.MessageID, nil, nil); code != 404 {
		t.Fatalf("looked up an anchor in another conversation: %d", code)
	}
	if code := e.do(t, "POST", path(two), map[string]any{"client_message_id": "client-2", "body": "cross-ref", "refs": []string{posted.MessageID}}, nil); code != 404 {
		t.Fatalf("accepted cross-conversation ref: %d", code)
	}

	var page struct {
		Messages []struct {
			ID, Body string
			Seq      int64
			Receipts []event.BotReceipt
		}
		NextBefore string `json:"next_before"`
	}
	if code := e.do(t, "GET", path(one)+"?q=原文", nil, &page); code != 200 || len(page.Messages) != 1 || page.Messages[0].Body != req["body"] || len(page.Messages[0].Receipts) != 1 {
		t.Fatalf("target timeline: %d %+v", code, page)
	}
	messageSeq := page.Messages[0].Seq
	if code := e.do(t, "POST", "/api/v1/conversations/"+two.ID+"/read", map[string]any{"through_seq": messageSeq}, nil); code != 400 {
		t.Fatalf("accepted foreign read cursor: %d", code)
	}
	if code := e.do(t, "POST", "/api/v1/conversations/"+one.ID+"/read", map[string]any{"through_seq": messageSeq}, nil); code != 200 {
		t.Fatalf("rejected own cursor: %d", code)
	}
	if rows, err := e.log.Store.BotMessageRoutes(context.Background(), posted.MessageID); err != nil || len(rows) != 1 || rows[0].Receipt.State != "sending" {
		t.Fatalf("browser advanced bot's receipt: %+v %v", rows, err)
	}
	if code := e.do(t, "GET", path(sup)+"?limit=1", nil, &page); code != 200 || len(page.Messages) != 1 || page.Messages[0].ID != posted.MarkerID || page.NextBefore == "" {
		t.Fatalf("supervisor marker: %d %+v", code, page)
	}
	older := page.NextBefore
	if code := e.do(t, "GET", path(sup)+"?before="+url.QueryEscape(older), nil, &page); code != 200 || len(page.Messages) != 1 || page.Messages[0].ID != "old-msg" {
		t.Fatalf("legacy part pagination: %d %+v", code, page)
	}
	if code := e.do(t, "GET", path(two)+"?before="+url.QueryEscape(older), nil, nil); code != 400 {
		t.Fatalf("accepted a foreign pagination cursor: %d", code)
	}
	if code := e.do(t, "GET", "/api/v1/todos?limit=1", nil, nil); code != 200 {
		t.Fatalf("todos: %d", code)
	}
	if code := e.do(t, "GET", "/api/v1/bots/"+one.BotID+"/team", nil, nil); code != 200 {
		t.Fatalf("team: %d", code)
	}
}

func TestBotChatMessageSummaryIsTopLevelAndOptional(t *testing.T) {
	e := botEnv(t, true)
	e.login(t)
	sup := mainBotConversation(t, e, "")
	lead := mainBotConversation(t, e, "p-one")
	path := "/api/v1/conversations/" + sup.ID + "/messages"
	var original botchat.PostedMessage
	if code := e.do(t, "POST", path, botchat.UserMessage{ClientMessageID: "summary-root", Body: "原话"}, &original); code != 202 {
		t.Fatalf("post original: %d", code)
	}
	ctx := context.Background()
	router := botchat.Router{Log: e.log}
	var posted botchat.PostedMessage
	if _, err := e.log.Write(ctx, func(w *store.Writer) error {
		var err error
		posted, err = router.AppendHandoff(ctx, w, sup.ID, botchat.Actor{Kind: botchat.ActorBot, ID: sup.BotID}, botchat.HandoffArgs{
			MessageID: original.MessageID, To: "bot:" + lead.BotID, Note: "**重点**\n不放进摘要",
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var page struct{ Messages []map[string]any }
	if code := e.do(t, "GET", path, nil, &page); code != 200 {
		t.Fatalf("read messages: %d", code)
	}
	messages := make(map[string]map[string]any)
	for _, row := range page.Messages {
		if id, ok := row["id"].(string); ok {
			messages[id] = row
		}
	}
	marker, root := messages[posted.MarkerID], messages[original.MessageID]
	if marker["summary"] != "重点" || marker["presentation"] != "event" || marker["handoff"] == nil {
		t.Fatalf("marker fields not at the message top level: %#v", marker)
	}
	if _, ok := marker["flags"]; ok {
		t.Fatalf("private flags exposed: %#v", marker)
	}
	if _, ok := root["summary"]; root["body"] != "原话" || ok {
		t.Fatalf("missing original message or empty summary was serialized: %#v", root)
	}
	if _, ok := root["note_id"]; ok {
		t.Fatalf("note id on a message that was not moved: %#v", root)
	}
	var leadPage struct{ Messages []map[string]any }
	if code := e.do(t, "GET", "/api/v1/conversations/"+lead.ID+"/messages", nil, &leadPage); code != 200 {
		t.Fatalf("read lead messages: %d", code)
	}
	var moved, note map[string]any
	for _, row := range leadPage.Messages {
		switch row["id"] {
		case posted.MessageID:
			moved = row
		case posted.NoteID:
			note = row
		}
	}
	// The lead still gets the note as data; the moved row names it so the timeline shows it once.
	if posted.NoteID == "" || moved["note_id"] != posted.NoteID || note == nil || note["body"] != "**重点**\n不放进摘要" {
		t.Fatalf("handoff note link: moved=%#v note=%#v", moved, note)
	}
}

func TestBotChatTodosUseDomainActionsAndPaging(t *testing.T) {
	e := botEnv(t, true)
	e.login(t)
	ctx := context.Background()
	c := mainBotConversation(t, e, "")
	router := botchat.Router{Log: e.log}
	var first, second botchat.PostedMessage
	_, err := e.log.Write(ctx, func(w *store.Writer) error {
		ask := func(body string) (botchat.PostedMessage, error) {
			return router.AppendOutput(ctx, w, botchat.Output{ConversationID: c.ID, Actor: botchat.Actor{Kind: botchat.ActorBot, ID: c.BotID},
				To: "user", Kind: botchat.KindAsk, Body: body, Deadline: time.Now().Add(time.Hour).UnixMilli(), OnExpire: "close"})
		}
		var err error
		if first, err = ask("first question"); err != nil {
			return err
		}
		second, err = ask("second question")
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	var page struct {
		Todos  []botchat.Todo
		Counts map[string]int
		Next   string `json:"next_cursor"`
	}
	path := "/api/v1/todos?kind=ask&limit=1"
	if code := e.do(t, "GET", path, nil, &page); code != 200 || page.Counts["ask"] != 2 || page.Next == "" || len(page.Todos) != 1 ||
		page.Todos[0].Action.Type != "reply" || page.Todos[0].Action.ObjectID != page.Todos[0].MessageID || page.Todos[0].Deadline <= 0 {
		t.Fatalf("todo first page: %d %+v", code, page)
	}
	id := page.Todos[0].MessageID
	if code := e.do(t, "GET", path+"&cursor="+url.QueryEscape(page.Next), nil, &page); code != 200 || len(page.Todos) != 1 || page.Todos[0].MessageID == id {
		t.Fatalf("todo second page: %d %+v", code, page)
	}
	if code := e.do(t, "POST", "/api/v1/conversations/"+c.ID+"/messages", map[string]string{
		"client_message_id": "answer-a-question", "body": "answer", "reply_to_id": first.MessageID,
	}, nil); code != 202 {
		t.Fatalf("reply: %d", code)
	}
	if code := e.do(t, "GET", path, nil, &page); code != 200 || page.Counts["ask"] != 1 || len(page.Todos) != 1 || page.Todos[0].MessageID != second.MessageID {
		t.Fatalf("closed todo was still visible: %d %+v", code, page)
	}
}

func botSocket(t *testing.T, ctx context.Context, e *env, path string) *websocket.Conn {
	t.Helper()
	u, _ := url.Parse(e.srv.URL)
	h := http.Header{"Origin": {"http://localhost:8787"}}
	for _, c := range e.client.Jar.Cookies(u) {
		h.Add("Cookie", c.Name+"="+c.Value)
	}
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(e.srv.URL, "http")+path, &websocket.DialOptions{HTTPHeader: h})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.CloseNow() })
	return conn
}

func TestBotChatWebSocketWhitelist(t *testing.T) {
	e := botEnv(t, true)
	e.login(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c := mainBotConversation(t, e, "")
	var posted botchat.PostedMessage
	if code := e.do(t, "POST", "/api/v1/conversations/"+c.ID+"/messages", map[string]string{"client_message_id": "ws-one", "body": "ws private body"}, &posted); code != 202 {
		t.Fatalf("post: %d", code)
	}
	page := botSocket(t, ctx, e, "/ws?since=0")
	device := botSocket(t, ctx, e, "/api/v1/device/ws?since=0")
	delta := func(conv, text string) event.Event {
		return event.New(event.BotMessageDelta, event.ActorSupervisor, c.ThreadID, event.BotMessageDeltaPayload{ConversationID: conv, BotID: c.BotID, MessageID: "draft", Text: text})
	}
	// A subscription can finish its backlog concurrently. Emit several
	// times until the ephemeral draft is observed; no sleeps select order.
	go func() {
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				e.log.Emit(delta("missing", "not visible"))
				e.log.Emit(delta(c.ID, "live draft"))
			}
		}
	}()
	seen := false
	var last int64
	for {
		_, raw, err := page.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var ev event.Event
		if err := json.Unmarshal(raw, &ev); err != nil {
			t.Fatal(err)
		}
		if ev.Type.IsBot() && !ev.Type.BotPublic() || ev.Type == event.MessageUser || ev.Type == event.MessageAssistant ||
			strings.Contains(string(raw), "request_hash") || strings.Contains(string(raw), "not visible") || strings.Contains(string(raw), "ws private body") {
			t.Fatalf("private event: %s", raw)
		}
		if ev.Seq != 0 {
			if ev.Seq <= last {
				t.Fatalf("out-of-order replay: %d after %d", ev.Seq, last)
			}
			last = ev.Seq
		}
		if ev.Type == event.BotMessageCreated && ev.Seq == posted.Seq {
			seen = true
		}
		if ev.Type == event.BotMessageDelta {
			if !seen || ev.Seq != 0 {
				t.Fatalf("draft/replay: seen=%v event=%+v", seen, ev)
			}
			break
		}
	}
	// Publish a legitimate device event as a sentinel after the filtered
	// history, then assert no bot namespace or backing-thread event led it.
	out, err := e.log.Append(ctx, event.New(event.ThreadCreated, event.ActorUser, "unmanaged", event.ThreadCreatedPayload{Kind: "chat", Title: "sentinel"}))
	if err != nil {
		t.Fatal(err)
	}
	for {
		_, raw, err := device.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var ev event.Event
		if err := json.Unmarshal(raw, &ev); err != nil {
			t.Fatal(err)
		}
		if ev.Type.IsBot() || ev.ThreadID == c.ThreadID || ev.ThreadID == e.main {
			t.Fatalf("device received bot chat: %s", raw)
		}
		if ev.Seq == out[0].Seq {
			break
		}
	}
}

// A high bus notification may arrive while a lower committed event was not
// broadcast. Both must be sent, in database order.
func TestBotChatWebSocketScansCommittedGap(t *testing.T) {
	e := botEnv(t, true)
	e.login(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	last, err := e.log.Store.LastSeq(ctx)
	if err != nil {
		t.Fatal(err)
	}
	conn := botSocket(t, ctx, e, "/ws?since="+strconv.FormatInt(last, 10))
	appendThread := func(id string) event.Event {
		return event.New(event.ThreadCreated, event.ActorUser, id, event.ThreadCreatedPayload{Kind: "chat", Title: id})
	}
	next := func() event.Event {
		t.Helper()
		_, raw, err := conn.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var ev event.Event
		if err := json.Unmarshal(raw, &ev); err != nil {
			t.Fatal(err)
		}
		return ev
	}
	if _, err := e.log.Append(ctx, appendThread("ready")); err != nil {
		t.Fatal(err)
	}
	if ev := next(); ev.ThreadID != "ready" {
		t.Fatalf("did not subscribe: %+v", ev)
	}
	if _, _, err := e.log.Store.Write(ctx, func(w *store.Writer) error {
		_, err := w.Append(appendThread("not-broadcast"))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.log.Append(ctx, appendThread("wake")); err != nil {
		t.Fatal(err)
	}
	first, second := next(), next()
	if first.ThreadID != "not-broadcast" || second.ThreadID != "wake" || first.Seq >= second.Seq {
		t.Fatalf("lost or reordered committed event: %+v %+v", first, second)
	}
}
