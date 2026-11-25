package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/cloudlink"
	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/plans"
)

// cloudLink connects the desktop workspace to a Sous cloud account
// (decision 0035). It is assembled only with the desktop agent catalog.
// The device token stays in <data_dir>/cloud-link.json (0600) and, once the
// "Sous 云" model is applied, in the model key store; no route returns it.
type cloudLink struct {
	h    *Hub
	link *cloudlink.Link
}

func newCloudLink(h *Hub) (*cloudLink, error) {
	c := &cloudLink{h: h}
	link, err := cloudlink.Open(filepath.Join(h.Cfg.DataDir, cloudlink.FileName), signalImporter{h: h})
	if err != nil {
		return nil, err
	}
	c.link = link
	return c, nil
}

func (c *cloudLink) run(ctx context.Context) { c.link.Run(ctx) }

// settingsWrite guards routes that change where the workspace's model
// requests go or which account it uses: same origin plus the workspace
// settings check used by the model form.
func (c *cloudLink) settingsWrite(w http.ResponseWriter, r *http.Request) bool {
	if r.Header.Get("Origin") != c.h.Cfg.PublicURL {
		bindingErrorReply(w, http.StatusForbidden, "origin", "请从本机工作台操作 Sous 云")
		return false
	}
	return c.h.Auth.RequireWorkspaceSettings(w, r)
}

func decodeSmall(w http.ResponseWriter, r *http.Request, v any) bool {
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10))
	d.DisallowUnknownFields()
	var extra json.RawMessage
	if d.Decode(v) != nil || !errors.Is(d.Decode(&extra), io.EOF) {
		bindingErrorReply(w, http.StatusBadRequest, "invalid", "请求格式不正确")
		return false
	}
	return true
}

func cloudError(w http.ResponseWriter, err error) {
	status := http.StatusBadGateway
	code := "cloud"
	var se *cloudlink.ServerError
	switch {
	case errors.Is(err, cloudlink.ErrNotLinked):
		status, code = http.StatusConflict, "not_linked"
	case errors.As(err, &se):
		code = se.Code
		if se.Status == http.StatusUnauthorized {
			code = "cloud_unauthorized"
		}
	}
	bindingErrorReply(w, status, code, err.Error())
}

func (c *cloudLink) routes(_ *http.ServeMux, protect func(string, http.HandlerFunc)) {
	protect("GET /api/v1/cloud", func(w http.ResponseWriter, r *http.Request) {
		st := c.link.Status()
		out := map[string]any{"link": st}
		if st.Linked {
			ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
			defer cancel()
			if a, err := c.link.Me(ctx); err == nil {
				out["account"] = a
			} else {
				out["account_error"] = err.Error()
			}
			if c.h.bindings != nil && c.h.bindings.catalog.Models != nil {
				v := c.h.bindings.catalog.Models.View()
				out["model_active"] = v.Configured && v.BaseURL == st.Server+"/v1"
			}
		}
		bindingReply(w, http.StatusOK, out)
	})
	protect("POST /api/v1/cloud/login", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Server string `json:"server"`
		}
		if !c.settingsWrite(w, r) || !decodeSmall(w, r, &in) {
			return
		}
		if st := c.link.Status(); st.Linked {
			bindingErrorReply(w, http.StatusConflict, "linked", "已登录 Sous 云，请先退出")
			return
		}
		if in.Server == "" {
			in.Server = cloudlink.DefaultServer
		}
		if _, err := cloudlink.NormalizeServer(in.Server); err != nil {
			bindingErrorReply(w, http.StatusBadRequest, "server", err.Error())
			return
		}
		p, err := c.link.StartLogin(r.Context(), in.Server, deviceName())
		if err != nil {
			cloudError(w, err)
			return
		}
		bindingReply(w, http.StatusOK, map[string]any{"pending": p})
	})
	protect("DELETE /api/v1/cloud/login", func(w http.ResponseWriter, r *http.Request) {
		c.link.CancelLogin()
		bindingReply(w, http.StatusOK, map[string]bool{"ok": true})
	})
	protect("POST /api/v1/cloud/logout", func(w http.ResponseWriter, r *http.Request) {
		if !c.settingsWrite(w, r) {
			return
		}
		if err := c.link.Logout(r.Context()); err != nil {
			cloudError(w, err)
			return
		}
		bindingReply(w, http.StatusOK, map[string]bool{"ok": true})
	})
	protect("POST /api/v1/cloud/model", c.applyModel)
	protect("POST /api/v1/cloud/inboxes", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			ProjectID string `json:"project_id"`
		}
		if !decodeSmall(w, r, &in) {
			return
		}
		if in.ProjectID == "" {
			bindingErrorReply(w, http.StatusBadRequest, "invalid", "请选择项目")
			return
		}
		if _, err := c.h.Store.Project(r.Context(), in.ProjectID); err != nil {
			bindingErrorReply(w, http.StatusNotFound, "not_found", "没有这个项目")
			return
		}
		inbox, err := c.link.CreateInbox(r.Context(), in.ProjectID)
		if err != nil {
			cloudError(w, err)
			return
		}
		bindingReply(w, http.StatusCreated, map[string]any{"inbox": inbox})
	})
	protect("DELETE /api/v1/cloud/inboxes/{id}", func(w http.ResponseWriter, r *http.Request) {
		if err := c.link.DeleteInbox(r.Context(), r.PathValue("id")); err != nil {
			cloudError(w, err)
			return
		}
		bindingReply(w, http.StatusOK, map[string]bool{"ok": true})
	})
	protect("POST /api/v1/cloud/sync", func(w http.ResponseWriter, r *http.Request) {
		n, err := c.link.Sync(r.Context())
		if err != nil && !errors.Is(err, cloudlink.ErrUnavailable) {
			cloudError(w, err)
			return
		}
		out := map[string]any{"imported": n}
		if err != nil {
			out["notice"] = "本机暂时无法接收线索，已暂存在 Sous 云，稍后自动重试"
		}
		bindingReply(w, http.StatusOK, out)
	})
}

// applyModel points the local model profile at the cloud gateway with the
// device token as its key, through the same prepare, probe and switch
// steps as PUT /api/v1/supervisor/model. The page never sees the token.
func (c *cloudLink) applyModel(w http.ResponseWriter, r *http.Request) {
	b := c.h.bindings
	if b == nil || b.catalog.Models == nil {
		bindingErrorReply(w, http.StatusNotFound, "not_found", "这个工作区不能在页面上设置模型")
		return
	}
	var in struct {
		Generation uint64 `json:"generation"`
		Model      string `json:"model,omitempty"`
	}
	if !c.settingsWrite(w, r) || !decodeSmall(w, r, &in) {
		return
	}
	if in.Generation == 0 {
		bindingErrorReply(w, http.StatusBadRequest, "invalid", "缺少当前绑定版本")
		return
	}
	server, token, ok := c.link.Credentials()
	if !ok {
		cloudError(w, cloudlink.ErrNotLinked)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	acct, err := c.link.Me(ctx)
	cancel()
	if err != nil {
		cloudError(w, err)
		return
	}
	model := ""
	for _, m := range acct.Models {
		if m == in.Model || (in.Model == "" && model == "") {
			model = m
		}
	}
	if model == "" {
		bindingErrorReply(w, http.StatusBadGateway, "no_model", "Sous 云暂未开放模型服务")
		return
	}
	input := cloudModelInput(in.Generation, server, model, token)
	if !b.serial.TryLock() {
		writeBindingConflict(w, errBindingBusy)
		return
	}
	defer b.serial.Unlock()
	if b.status(r.Context()).Generation != in.Generation {
		writeBindingConflict(w, errBindingStale)
		return
	}
	p, err := b.catalog.Models.Prepare(input)
	if err != nil {
		bindingErrorReply(w, http.StatusBadRequest, modelErrorCode(err, "invalid"), err.Error())
		return
	}
	if p.Probe != nil {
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
}

// cloudModelInput is the model form for the gateway: OpenAI Chat
// Completions at <server>/v1, keyed by the device token.
func cloudModelInput(generation uint64, server, model, token string) LocalModelInput {
	return LocalModelInput{Generation: generation, Mode: "remote", Kind: "openai-chat", Model: model, BaseURL: server + "/v1", APIKey: &token}
}

func deviceName() string {
	host, _ := os.Hostname()
	host = strings.TrimSuffix(host, ".local")
	if host == "" {
		return "Sous 桌面"
	}
	if len(host) > 40 {
		host = host[:40]
	}
	return "Sous 桌面 · " + host
}

// signalImporter files cloud inbox items straight into the project's inbox
// through the plans service (the same path as POST /api/v1/signals). The
// text is outside data: triage treats every signal that way.
type signalImporter struct{ h *Hub }

func (s signalImporter) ImportSignal(ctx context.Context, sig cloudlink.Signal) error {
	if s.h.Plans == nil {
		return cloudlink.ErrUnavailable
	}
	project := sig.ProjectID
	if project == "misc" {
		project = "" // not tied to a project: the lead asks where it belongs
	}
	source := sig.Source
	if source == "" {
		source = "cloud"
	}
	_, _, err := s.h.Plans.AddSignal(ctx, plans.SignalInput{ProjectID: project, Source: source, Author: sig.Author, URL: sig.URL, Content: sig.Text}, event.ActorSystem)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return cloudlink.ErrUnavailable
		}
		return fmt.Errorf("%w: %v", cloudlink.ErrRejected, err)
	}
	return nil
}

// importResult maps the signal API's answer: missing API → retry later,
// other client errors → drop, server errors → retry later.
func importResult(status int, body []byte) error {
	switch {
	case status >= 200 && status < 300:
		return nil
	case status == http.StatusNotFound && bytes.Contains(body, []byte("no such endpoint")), status == http.StatusMethodNotAllowed, status == http.StatusNotImplemented:
		return cloudlink.ErrUnavailable
	case status >= 400 && status < 500 && status != http.StatusTooManyRequests && status != http.StatusUnauthorized && status != http.StatusConflict:
		return fmt.Errorf("%w: HTTP %d %s", cloudlink.ErrRejected, status, bytes.TrimSpace(body))
	}
	return fmt.Errorf("signal API: HTTP %d", status)
}

type memoryResponse struct {
	header http.Header
	status int
	body   bytes.Buffer
	wrote  bool
}

func (m *memoryResponse) Header() http.Header { return m.header }
func (m *memoryResponse) Write(b []byte) (int, error) {
	m.wrote = true
	return m.body.Write(b)
}
func (m *memoryResponse) WriteHeader(code int) {
	if !m.wrote {
		m.status, m.wrote = code, true
	}
}
