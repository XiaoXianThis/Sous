package hub

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/XiaoXianThis/Sous/apps/core/internal/autowork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

// LocalModelProfiles belongs to the trusted desktop assembly. The WebUI can
// supply model settings, never a path, environment variable name or command.
type LocalModelProfiles interface {
	View() LocalModelView
	Prepare(LocalModelInput) (PreparedLocalModel, error)
}

// DesktopAgentModel is constructed from the locally managed provider slot, not
// from an agent's prompt, model name, token, or web request.
type DesktopAgentModel struct {
	SlotID       string
	SlotRevision int64
	Model        autowork.Model
}

func (m DesktopAgentModel) PoolBinding() store.PoolBinding {
	if m.SlotID == "" || m.SlotRevision <= 0 {
		return store.PoolBinding{}
	}
	return store.PoolBinding{Source: store.PoolProvider, SourceRef: "sous:" + m.SlotID, BindingRevision: m.SlotRevision}
}

type LocalModelView struct {
	Configured bool   `json:"configured"`
	Mode       string `json:"mode,omitempty"` // legacy clients: endpoint class, not workspace mode
	Kind       string `json:"kind,omitempty"`
	Model      string `json:"model,omitempty"`
	BaseURL    string `json:"base_url,omitempty"`
	Effort     string `json:"effort,omitempty"`
	KeySet     bool   `json:"key_set"`
	Notice     string `json:"notice,omitempty"`
	// HelperModel is the helpers' own model id; empty means the lead's.
	HelperModel string `json:"helper_model,omitempty"`
	AllowLAN    bool   `json:"allow_insecure_lan,omitempty"`
}

type LocalModelInput struct {
	Generation uint64  `json:"generation"`
	Mode       string  `json:"mode,omitempty"` // optional for legacy clients
	Kind       string  `json:"kind"`
	Model      string  `json:"model"`
	BaseURL    string  `json:"base_url"`
	Effort     string  `json:"effort,omitempty"`
	APIKey     *string `json:"api_key,omitempty"`
	// HelperModel optionally gives helpers a different model of the same
	// provider. AllowInsecureLAN confirms plaintext HTTP to a private IP.
	HelperModel      string `json:"helper_model,omitempty"`
	AllowInsecureLAN bool   `json:"allow_insecure_lan,omitempty"`
}

type PreparedLocalModel struct {
	View    LocalModelView
	Factory AgentFactory
	// AgentSlot is set only for a managed desktop credential, never for an
	// environment key. It changes with the same commit as the binding.
	AgentSlot store.PoolBinding
	// Save is called only once a probe succeeds and the outgoing agent is idle.
	// Finish publishes cleanup on success and rolls the file back on failure.
	Save func() (finish func(success bool), err error)
	// Probe, when set, runs a real model request (connection, tool call and
	// streaming) before the binding changes. Its errors may carry a code
	// (see ModelError).
	Probe func(context.Context) error
}

func (b *agentBindings) modelRoutes(protect func(string, http.HandlerFunc)) {
	if b.catalog.Models == nil {
		return
	}
	if c, ok := b.catalog.Models.(LocalModelCatalog); ok {
		b.catalogRoutes(protect, c)
	}
	protect("GET /api/v1/supervisor/model", func(w http.ResponseWriter, r *http.Request) {
		// If a save is committing, the profile and binding must be read after it.
		b.gate.RLock()
		defer b.gate.RUnlock()
		bindingReply(w, http.StatusOK, b.catalog.Models.View())
	})
	protect("PUT /api/v1/supervisor/model", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Origin") != b.deps.Config.PublicURL {
			bindingErrorReply(w, http.StatusForbidden, "origin", "请从本机工作台修改主管模型")
			return
		}
		if !b.deps.Auth.RequireWorkspaceSettings(w, r) {
			return
		}
		var in LocalModelInput
		d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10))
		d.DisallowUnknownFields()
		var extra json.RawMessage
		if d.Decode(&in) != nil || !errors.Is(d.Decode(&extra), io.EOF) || in.Generation == 0 {
			bindingErrorReply(w, http.StatusBadRequest, "invalid", "请填写模型配置及当前绑定版本")
			return
		}
		if !b.serial.TryLock() {
			writeBindingConflict(w, errBindingBusy)
			return
		}
		defer b.serial.Unlock()
		if b.status(r.Context()).Generation != in.Generation {
			writeBindingConflict(w, errBindingStale)
			return
		}
		p, err := b.catalog.Models.Prepare(in)
		if err != nil {
			bindingErrorReply(w, http.StatusBadRequest, modelErrorCode(err, "invalid"), err.Error())
			return
		}
		if p.Probe != nil {
			// The connection test runs before the idle barrier and may take
			// a while for a local model that is still loading.
			probe, cancel := context.WithTimeout(r.Context(), modelProbeTimeout)
			err := p.Probe(probe)
			cancel()
			if err != nil {
				bindingErrorReply(w, http.StatusBadGateway, modelErrorCode(err, "unknown"), err.Error())
				return
			}
		}
		v, err := b.applyAgent(r.Context(), bindingState{Selection: "acp", Generation: in.Generation}, p.Factory, p.Save, p.AgentSlot)
		if err != nil {
			writeBindingConflict(w, err)
			return
		}
		bindingReply(w, http.StatusOK, map[string]any{"model": p.View, "supervisor": v})
	})
}
