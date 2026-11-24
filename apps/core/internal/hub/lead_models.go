package hub

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"
)

// modelProbeTimeout bounds the connection test of a model being saved. It
// is generous so a local model still loading into memory can answer.
const modelProbeTimeout = 70 * time.Second

// LocalModelCatalog is optionally implemented by LocalModelProfiles. It
// backs the first-run model picker: provider presets, the provider's model
// list and model servers running on this machine.
type LocalModelCatalog interface {
	ModelPresets() []ModelPreset
	// ListModels returns the provider's model ids and, when the address had
	// to be corrected (for example a missing /v1), the working base URL.
	ListModels(context.Context, ModelListInput) (models []string, baseURL string, err error)
	LocalModelServers(context.Context) []LocalModelServer
}

type ModelPreset struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Protocol    string   `json:"protocol"`
	BaseURL     string   `json:"base_url"`
	KeyURL      string   `json:"key_url,omitempty"`
	NeedsKey    bool     `json:"needs_key"`
	Local       bool     `json:"local,omitempty"`
	Recommended []string `json:"recommended"`
	Efforts     []string `json:"efforts"`
}

type ModelListInput struct {
	Protocol         string `json:"protocol"`
	BaseURL          string `json:"base_url"`
	APIKey           string `json:"api_key,omitempty"`
	Preset           string `json:"preset,omitempty"`
	AllowInsecureLAN bool   `json:"allow_insecure_lan,omitempty"`
}

type LocalModelServer struct {
	ID      string   `json:"id"`
	Name    string   `json:"name"`
	BaseURL string   `json:"base_url"`
	Models  []string `json:"models"`
}

// ModelError is an error with a stable code for the WebUI (auth, not_found,
// base_url, timeout, no_tools, network, rate_limit, unknown).
type ModelError interface {
	error
	ModelErrorCode() string
}

func modelErrorCode(err error, fallback string) string {
	var me ModelError
	if errors.As(err, &me) && me.ModelErrorCode() != "" {
		return me.ModelErrorCode()
	}
	return fallback
}

func (b *agentBindings) catalogRoutes(protect func(string, http.HandlerFunc), c LocalModelCatalog) {
	protect("GET /api/v1/models/presets", func(w http.ResponseWriter, r *http.Request) {
		bindingReply(w, http.StatusOK, map[string]any{"presets": c.ModelPresets()})
	})
	protect("GET /api/v1/models/local", func(w http.ResponseWriter, r *http.Request) {
		servers := c.LocalModelServers(r.Context())
		if servers == nil {
			servers = []LocalModelServer{}
		}
		bindingReply(w, http.StatusOK, map[string]any{"servers": servers})
	})
	// Listing sends a key (possibly the saved one) to the given address, so
	// it has the same origin and recent-login checks as saving the model.
	protect("POST /api/v1/models/list", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Origin") != b.deps.Config.PublicURL {
			bindingErrorReply(w, http.StatusForbidden, "origin", "请从本机工作台读取模型列表")
			return
		}
		if !b.deps.Auth.RequireWorkspaceSettings(w, r) {
			return
		}
		var in ModelListInput
		d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10))
		d.DisallowUnknownFields()
		var extra json.RawMessage
		if d.Decode(&in) != nil || !errors.Is(d.Decode(&extra), io.EOF) || in.Protocol == "" || in.BaseURL == "" {
			bindingErrorReply(w, http.StatusBadRequest, "invalid", "请填写接口类型和地址")
			return
		}
		models, base, err := c.ListModels(r.Context(), in)
		if err != nil {
			status := http.StatusBadGateway
			if code := modelErrorCode(err, ""); code == "" || code == "invalid" {
				status = http.StatusBadRequest
			}
			bindingErrorReply(w, status, modelErrorCode(err, "invalid"), err.Error())
			return
		}
		if models == nil {
			models = []string{}
		}
		out := map[string]any{"models": models}
		if base != "" {
			out["base_url"] = base
		}
		bindingReply(w, http.StatusOK, out)
	})
}
