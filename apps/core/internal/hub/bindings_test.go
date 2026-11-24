package hub

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/XiaoXianThis/Sous/apps/core/internal/config"
	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/eventlog"
	"github.com/XiaoXianThis/Sous/apps/core/internal/httpapi"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

func TestAgentBindingPreservesActiveUntilNewModulePassesProbeAndIdleBarrier(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	var starts, stops atomic.Int32
	failProbe, busy := true, true
	var active context.Context
	catalog := LocalAgents{Default: "acp", Choices: map[string]AgentFactory{
		"acp": func(AgentDeps) (AgentModule, error) {
			return AgentModule{Name: "acp", Start: func(c context.Context) { starts.Add(1); active = c }, Wait: func() {
				stops.Add(1)
				if active.Err() == nil {
					t.Error("outgoing context not revoked")
				}
			}, PauseIfIdle: func() bool { return !busy }, Resume: func() {}, Probe: func(context.Context) error {
				if failProbe {
					return errors.New("fixture probe rejection")
				}
				return nil
			}}, nil
		},
	}}
	deps := AgentDeps{Config: config.ForLocalWorkspace(t.TempDir()), Log: eventlog.New(st, event.NewBus())}
	b, err := newBindings(ctx, deps, catalog)
	if err != nil {
		t.Fatal(err)
	}
	b.start(ctx)
	defer b.stop()
	next := bindingRequest{Selection: "acp", Generation: 1, Reconnect: true}
	if _, err := b.selectAgent(ctx, next); !errors.Is(err, errBindingUnavailable) {
		t.Fatal(err)
	}
	failProbe = false
	if _, err := b.selectAgent(ctx, next); !errors.Is(err, errBindingBusy) {
		t.Fatal(err)
	}
	if before := b.status(ctx); before.Module != "acp" || before.Generation != 1 || stops.Load() != 0 || starts.Load() != 1 {
		t.Fatalf("changed after failure: %+v", before)
	}
	busy = false
	if got, err := b.selectAgent(ctx, next); err != nil || got.Module != "acp" || got.Generation != 2 || starts.Load() != 2 || stops.Load() != 1 {
		t.Fatalf("cutover: %+v %v", got, err)
	}
	if _, err := b.selectAgent(ctx, next); !errors.Is(err, errBindingStale) {
		t.Fatalf("stale binding: %v", err)
	}
	reopened, err := newBindings(ctx, deps, catalog)
	if err != nil || reopened.status(ctx).Generation != 2 || reopened.status(ctx).Module != "acp" {
		t.Fatalf("restart did not load binding: %v", err)
	}
	catalog.Choices["acp"] = func(AgentDeps) (AgentModule, error) { return AgentModule{}, errors.New("model configuration removed") }
	reopened, err = newBindings(ctx, deps, catalog)
	if err != nil {
		t.Fatal(err)
	}
	if got := reopened.status(ctx); got.Module != "" || got.Selection != "acp" || got.Notice == "" {
		t.Fatalf("not fail-closed: %+v", got)
	}
	if got, err := b.selectAgent(ctx, bindingRequest{Selection: "none", Generation: 2}); err != nil || got.State != "unbound" || got.Generation != 3 || stops.Load() != 2 {
		t.Fatalf("detach: %+v %v", got, err)
	}
}

func TestRetiredDesktopBindingDoesNotBlockWorkspace(t *testing.T) {
	ctx := context.Background()
	cfg := config.ForLocalWorkspace(t.TempDir())
	before, err := Open(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	threadID, err := before.Log.EnsureMainThread(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := before.Store.SetSetting(ctx, bindingKey, `{"selection":"legacy","generation":7}`); err != nil {
		t.Fatal(err)
	}
	if err := before.Close(); err != nil {
		t.Fatal(err)
	}
	catalog := LocalAgents{Default: "none", Choices: map[string]AgentFactory{
		"acp": func(AgentDeps) (AgentModule, error) {
			t.Fatal("upgrade must not prepare an ACP supervisor implicitly")
			return AgentModule{}, nil
		},
	}}
	h, err := OpenLocalWithAgents(cfg, catalog)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	if id, err := h.Store.MainThreadID(ctx); err != nil || id != threadID {
		t.Fatalf("workspace thread changed: %q, %v", id, err)
	}
	v := h.bindings.status(ctx)
	if v.Module != "" || v.State != "unbound" || v.Selection != "none" || v.Generation != 8 || v.Notice == "" {
		t.Fatalf("unexpected retired binding status: %+v", v)
	}
	if _, err := h.bindings.selectAgent(ctx, bindingRequest{Selection: "legacy", Generation: v.Generation}); !errors.Is(err, errBindingUnavailable) {
		t.Fatalf("retired selection accepted: %v", err)
	}
	h.bindings.start(ctx)
	defer h.bindings.stop()
	if _, err := h.bindings.selectAgent(ctx, bindingRequest{Selection: "none", Generation: v.Generation}); err != nil {
		t.Fatal(err)
	}
	if got, err := h.Store.Setting(ctx, bindingKey); err != nil || got != `{"selection":"none","generation":9}` {
		t.Fatalf("explicit selection was not saved: %s, %v", got, err)
	}
}

func TestBindingRoutesDoNotOutliveSelectedModule(t *testing.T) {
	cfg := config.ForLocalWorkspace(t.TempDir())
	h, err := OpenLocalWithAgents(cfg, LocalAgents{Default: "acp", Choices: map[string]AgentFactory{
		"acp": func(AgentDeps) (AgentModule, error) {
			return AgentModule{Name: "acp", Start: func(context.Context) {}, Wait: func() {}, PauseIfIdle: func() bool { return true }, Resume: func() {}, Routes: []httpapi.Routes{func(_ *http.ServeMux, protect func(string, http.HandlerFunc)) {
				protect("GET /api/v1/threads/{id}/binding-fixture", func(w http.ResponseWriter, r *http.Request) {
					if r.PathValue("id") != "hello" {
						t.Error("route parameters were lost")
					}
					w.WriteHeader(http.StatusNoContent)
				})
			}}}, nil
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h.bindings.start(ctx)
	defer h.bindings.stop()
	call := func(method, path string, want int) {
		t.Helper()
		w := httptest.NewRecorder()
		h.HTTP.ServeHTTP(w, httptest.NewRequest(method, cfg.PublicURL+path, nil))
		if w.Code != want {
			t.Fatalf("%s %s: %d (%s), want %d", method, path, w.Code, w.Body, want)
		}
	}
	call("PUT", "/api/v1/supervisor/binding", 401)
	call("GET", "/api/v1/threads/hello/binding-fixture", 401)
	if _, err := h.bindings.selectAgent(ctx, bindingRequest{Selection: "none", Generation: 1}); err != nil {
		t.Fatal(err)
	}
	call("GET", "/api/v1/threads/hello/binding-fixture", 404)
}
