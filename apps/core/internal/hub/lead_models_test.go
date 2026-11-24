package hub

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/XiaoXianThis/Sous/apps/core/internal/config"
)

type fakeCatalog struct{}

func (fakeCatalog) View() LocalModelView { return LocalModelView{} }
func (fakeCatalog) Prepare(LocalModelInput) (PreparedLocalModel, error) {
	return PreparedLocalModel{}, errors.New("unused")
}
func (fakeCatalog) ModelPresets() []ModelPreset { return []ModelPreset{{ID: "x"}} }
func (fakeCatalog) ListModels(context.Context, ModelListInput) ([]string, string, error) {
	return []string{"m"}, "", nil
}
func (fakeCatalog) LocalModelServers(context.Context) []LocalModelServer { return nil }

type codedErr struct{}

func (codedErr) Error() string          { return "x" }
func (codedErr) ModelErrorCode() string { return "auth" }

func TestModelCatalogRoutesRequireSession(t *testing.T) {
	cfg := config.ForLocalWorkspace(t.TempDir())
	h, err := OpenLocalWithAgents(cfg, LocalAgents{Default: "none", Choices: map[string]AgentFactory{"acp": func(AgentDeps) (AgentModule, error) { return AgentModule{}, nil }}, Models: fakeCatalog{}})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	for _, c := range []struct{ method, path string }{
		{"GET", "/api/v1/models/presets"}, {"GET", "/api/v1/models/local"}, {"POST", "/api/v1/models/list"},
	} {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(c.method, cfg.PublicURL+c.path, strings.NewReader(`{}`))
		r.Header.Set("Origin", cfg.PublicURL)
		h.HTTP.ServeHTTP(w, r)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("%s %s: %d (%s), want 401", c.method, c.path, w.Code, w.Body)
		}
	}
	if got := modelErrorCode(fmt.Errorf("wrapped: %w", codedErr{}), "unknown"); got != "auth" {
		t.Fatalf("code %q", got)
	}
	if got := modelErrorCode(errors.New("plain"), "invalid"); got != "invalid" {
		t.Fatalf("fallback %q", got)
	}
}
