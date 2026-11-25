package httpapi_test

import (
	"context"
	"net/url"
	"slices"
	"testing"

	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

func TestBotMemoriesScopeAndCursor(t *testing.T) {
	ctx := context.Background()
	e := botEnv(t, true)
	lead := mainBotConversation(t, e, "p-one")
	other := mainBotConversation(t, e, "p-two")
	path := "/api/v1/bots/" + lead.BotID + "/memories"
	if code := e.do(t, "GET", path, nil, nil); code != 401 {
		t.Fatalf("anonymous list: %d", code)
	}
	e.login(t)
	for _, m := range []struct{ id, kind, scope string }{
		{"a-local", "project", "p-one"}, {"b-local", "lesson", "p-one"}, {"c-other", "project", "p-two"},
		{"d-preference", "profile", ""}, {"e-global", "lesson", ""},
	} {
		ev := event.New(event.MemoryPut, event.ActorUser, "", event.MemoryPayload{MemoryID: m.id, Kind: m.kind, Content: m.id, Scope: &m.scope})
		ev.TS = 100
		if _, err := e.log.Append(ctx, ev); err != nil {
			t.Fatal(err)
		}
	}
	type page struct {
		Memories []store.Memory `json:"memories"`
		Next     string         `json:"next_cursor"`
	}
	var got []string
	var cursor string
	for range 3 {
		var p page
		q := "?limit=1"
		if cursor != "" {
			q += "&cursor=" + url.QueryEscape(cursor)
		}
		if code := e.do(t, "GET", path+q, nil, &p); code != 200 || len(p.Memories) != 1 {
			t.Fatalf("page: %d %+v", code, p)
		}
		got = append(got, p.Memories[0].ID)
		cursor = p.Next
		if len(got) == 1 && (cursor == "" || e.do(t, "GET", "/api/v1/bots/"+other.BotID+"/memories?cursor="+url.QueryEscape(cursor), nil, nil) != 400) {
			t.Fatal("cursor not bound to the bot")
		}
	}
	if cursor != "" || !slices.Equal(got, []string{"a-local", "b-local", "d-preference"}) {
		t.Fatalf("lead got %v; next %q", got, cursor)
	}
	var p page
	if code := e.do(t, "GET", "/api/v1/bots/sup/memories", nil, &p); code != 200 || len(p.Memories) != 2 || p.Memories[0].ID != "d-preference" || p.Memories[1].ID != "e-global" {
		t.Fatalf("supervisor scope: %d %+v", code, p)
	}
	off := botEnv(t, false)
	off.login(t)
	if code := off.do(t, "GET", "/api/v1/bots/sup/memories", nil, nil); code != 404 {
		t.Fatalf("flag off: %d", code)
	}
}

func TestBotTeamResultFileCount(t *testing.T) {
	ctx := context.Background()
	e := botEnv(t, true)
	e.login(t)
	lead := mainBotConversation(t, e, "p-one")
	other := mainBotConversation(t, e, "p-two")
	for i, row := range []struct {
		id, project, result string
		conversation        store.Conversation
	}{
		{"changed", "p-one", `{"changes":12}`, lead},
		{"unchanged", "p-one", `{"changes":0}`, lead},
		{"no-result", "p-one", ``, lead},
		{"other-project", "p-two", `{"changes":99}`, other},
	} {
		ev := event.New(event.TaskCreated, event.ActorSupervisor, row.conversation.ThreadID, event.TaskCreatedPayload{
			ProjectID: row.project, Title: row.id, Kind: event.TaskKindCode, Status: event.TaskPlanned,
		})
		ev.TaskID = row.id
		if _, err := e.log.Write(ctx, func(w *store.Writer) error {
			if _, err := w.Append(ev); err != nil {
				return err
			}
			_, err := w.Tx().Exec(`INSERT INTO auto_work(id,project_id,thread_id,topic_id,first_seq,goal,verify,epoch,model,state,created_at,bot_id,result)
				VALUES(?,?,?,'',?,'goal','','epoch','model','done',1,?,NULLIF(?,''))`, row.id, row.project, row.conversation.ThreadID, i+1, row.conversation.BotID, row.result)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	var team struct {
		Items []struct {
			ID        string
			FileCount *int `json:"file_count"`
		}
	}
	if code := e.do(t, "GET", "/api/v1/bots/"+lead.BotID+"/team?include_finished=1", nil, &team); code != 200 || len(team.Items) != 3 {
		t.Fatalf("team: %d %+v", code, team)
	}
	for i, want := range []struct {
		id    string
		files int
	}{{"changed", 12}, {"no-result", -1}, {"unchanged", 0}} {
		item := team.Items[i]
		if item.ID != want.id || want.files == -1 && item.FileCount != nil || want.files >= 0 && (item.FileCount == nil || *item.FileCount != want.files) {
			t.Fatalf("item %d: %+v, want %+v", i, item, want)
		}
	}
}

func TestBotNoteSendHistoryUsesActualDestination(t *testing.T) {
	e := botEnv(t, true)
	e.login(t)
	lead := mainBotConversation(t, e, "p-one")
	var note store.Note
	if code := e.do(t, "POST", "/api/v1/notes", map[string]string{"text": "bot send note"}, &note); code != 201 {
		t.Fatalf("create note: %d", code)
	}
	sup, err := e.log.Store.BotMainConversation(context.Background(), "sup")
	if err != nil {
		t.Fatal(err)
	}
	var posted botchat.PostedMessage
	body := map[string]any{"body": "sent note", "client_message_id": "note-send-1", "to": "bot:" + lead.BotID, "note_ids": []string{note.ID}}
	if code := e.do(t, "POST", "/api/v1/conversations/"+sup.ID+"/messages", body, &posted); code != 202 {
		t.Fatalf("send note: %d", code)
	}
	var list struct {
		Notes []struct {
			ID    string
			Sends []map[string]any
		}
	}
	if code := e.do(t, "GET", "/api/v1/notes?q=bot%20send", nil, &list); code != 200 || len(list.Notes) != 1 || list.Notes[0].ID != note.ID || len(list.Notes[0].Sends) != 1 {
		t.Fatalf("notes: %d %+v", code, list)
	}
	send := list.Notes[0].Sends[0]
	if len(send) != 3 || send["conversation_id"] != posted.ConversationID || send["conversation_id"] == sup.ID || send["message_id"] != posted.MessageID || send["at"] == nil {
		t.Fatalf("bad jump or leaked legacy routing IDs: %+v", send)
	}
}
