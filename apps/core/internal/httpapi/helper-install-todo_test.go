package httpapi

import (
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/XiaoXianThis/Sous/apps/core/internal/auth"
	"github.com/XiaoXianThis/Sous/apps/core/internal/config"
	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/eventlog"
	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

func TestHelperInstallTodoHTTPOnDesktopWithoutP3(t *testing.T) {
	ctx := t.Context()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	bus := event.NewBus()
	log := eventlog.New(st, bus)
	if _, err := log.EnsureMainThread(ctx); err != nil {
		t.Fatal(err)
	}
	if err := log.EnableBotChat(ctx); err != nil {
		t.Fatal(err)
	}
	stream, unsub := bus.Subscribe(16)
	defer unsub()
	if _, err := log.Write(ctx, func(w *store.Writer) error {
		return w.SetHelperInstallTodo("codex", store.HelperInstallNotice{Host: "registry.npmjs.org"})
	}); err != nil {
		t.Fatal(err)
	}
	s := &Server{cfg: &config.Hub{LocalWorkspace: true, LocalDesktopAuth: true}, log: log}
	seen := false
	tunnel := auth.WithTunnel(ctx, auth.Tunnel{})
	for len(stream) != 0 {
		ev := <-stream
		if ev.Type != event.BotTodoChanged {
			continue
		}
		visible, err := s.botStreamVisible(ctx, ev, false)
		remote, tunnelErr := s.botStreamVisible(tunnel, ev, false)
		if err != nil || tunnelErr != nil || !visible || remote {
			t.Fatalf("install event visibility = %v/%v, errors %v/%v", visible, remote, err, tunnelErr)
		}
		seen = true
	}
	if !seen {
		t.Fatal("no todo change event")
	}
	for _, remote := range []bool{false, true} {
		r := httptest.NewRequest("GET", "/api/v1/todos", nil).WithContext(ctx)
		if remote {
			r = r.WithContext(tunnel)
		}
		rec := httptest.NewRecorder()
		s.listBotTodos(rec, r)
		var out struct {
			Todos  []botTodoView  `json:"todos"`
			Counts map[string]int `json:"counts"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || rec.Code != 200 {
			t.Fatalf("list todos: %d, %v", rec.Code, err)
		}
		if remote {
			if len(out.Todos) != 0 || out.Counts["blocked"] != 0 {
				t.Fatalf("local install notice visible on tunnel: %+v", out)
			}
			continue
		}
		if len(out.Todos) != 1 || out.Counts["blocked"] != 1 {
			t.Fatalf("missing install notice: %+v", out)
		}
		todo := out.Todos[0]
		if todo.Title != guestwork.ProxyFakeIPTitle || todo.Detail != guestwork.ProxyFakeIPDetail("registry.npmjs.org") || todo.Action == nil ||
			todo.Action.Kind != "retry_install" || todo.Action.Label != "重试" || todo.Action.Type != "open_helper_settings" {
			t.Fatalf("bad install notice: %+v", todo)
		}
	}
}
