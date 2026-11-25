package hub

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/autowork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/httpapi"
	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
	"github.com/XiaoXianThis/Sous/apps/core/internal/sysmap"
	"github.com/XiaoXianThis/Sous/apps/core/internal/task"
)

const bindingKey = "workspace.supervisor_binding"

var (
	errBindingBusy        = errors.New("主管仍有工作正在处理，请等待本轮完成后重试")
	errBindingStale       = errors.New("主管已在另一处切换，请刷新后重试")
	errBindingUnavailable = errors.New("所选主管不可用，现有绑定未改变")
	errBindingDisabled    = errors.New("当前没有配置这一模型能力")
)

// LocalAgents is trusted assembly configuration. Browser clients can select a
// key, not supply factories, launch commands, file paths or provider secrets.
// The empty binding is always available as "none".
type LocalAgents struct {
	// BotChat and BotAgents opt the desktop catalog in at startup, not via a request.
	// BotAgents additionally needs an attested runner and a qualified profile.
	BotChat   bool
	BotAgents bool
	Default   string
	Choices   map[string]AgentFactory
	Models    LocalModelProfiles
	AutoWork  *autowork.Config
	// AutoModel resolves the helpers' model for the bound lead, by the
	// lead's identity; false when the profile no longer matches it.
	AutoModel func(identity string) (autowork.Model, bool)
	// AgentModels resolves trusted Sous execution slots outside the DB writer.
	AgentModels func(identity string, helper string) (DesktopAgentModel, bool)

	// AgentProfiles is reserved for trusted embedded runner fixtures. The
	// native catalog uses guestwork.SessionProfile, not process self-report.
	AgentProfiles func(string, string, string) (guestwork.SessionCapabilities, bool)
	// AgentProbeTimeout is an optional per-probe startup budget for those fixtures.
	AgentProbeTimeout time.Duration
}

type bindingState struct {
	Selection  string `json:"selection"`
	Generation uint64 `json:"generation"`
	Identity   string `json:"identity,omitempty"`
}

type bindingRequest struct {
	Selection  string `json:"selection"`
	Generation uint64 `json:"generation"`
	Reconnect  bool   `json:"reconnect,omitempty"`
}

type bindingStatus struct {
	Module     string   `json:"module"`
	State      string   `json:"state"`
	Selection  string   `json:"selection,omitempty"`
	Generation uint64   `json:"generation,omitempty"`
	Choices    []string `json:"choices,omitempty"`
	Notice     string   `json:"notice,omitempty"`
}

// The serial lock permits one probe at a time without blocking the current
// module. The gate fences the actual cutover against role streams and routes.
// The outgoing supervisor has its own idle barrier for event-driven workers.
type agentBindings struct {
	serial   sync.Mutex
	gate     sync.RWMutex
	deps     AgentDeps
	catalog  LocalAgents
	choices  []string
	state    bindingState
	notice   string
	identity atomic.Pointer[string]
	current  AgentModule
	routes   *http.ServeMux
	root     context.Context
	cancel   context.CancelFunc
}

func newBindings(ctx context.Context, deps AgentDeps, catalog LocalAgents) (*agentBindings, error) {
	if !deps.Config.LocalWorkspace || !deps.Config.MCP.Disabled || !deps.Config.Web.Disabled {
		return nil, errors.New("interactive supervisor switching requires an isolated local workspace")
	}
	b := &agentBindings{deps: deps, catalog: catalog, choices: []string{"none"}, state: bindingState{Selection: catalog.Default, Generation: 1}}
	for _, id := range []string{leadChoice, "acp"} {
		if catalog.Choices[id] != nil {
			b.choices = append(b.choices, id)
		}
	}
	b.wireAutoWork()
	if len(catalog.Choices) != len(b.choices)-1 || !b.valid(catalog.Default) || (catalog.Models != nil && !b.valid("acp")) {
		return nil, errors.New("invalid interactive supervisor catalog")
	}
	saved, err := deps.Log.Store.Setting(ctx, bindingKey)
	hasSaved := err == nil
	if hasSaved {
		if err := json.Unmarshal([]byte(saved), &b.state); err != nil || b.state.Generation == 0 {
			return nil, errors.New("invalid saved supervisor binding")
		}
		if b.state.Selection == "legacy" {
			// Never activate a replacement model implicitly. Keep showing the
			// notice across restarts until a user explicitly saves a choice.
			generation := b.state.Generation + 1
			if generation == 0 {
				generation = 1
			}
			b.state = bindingState{Selection: "none", Generation: generation}
			b.notice = "兼容主管已停用。工作区数据不受影响；如需 AI 回复，请配置并启用 Sous ACP 主管。"
		}
		if !b.valid(b.state.Selection) {
			return nil, errors.New("invalid saved supervisor binding")
		}
	} else if !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	migrate := hasSaved && b.state.Selection == "acp" && b.valid(leadChoice)
	selection := b.state.Selection
	if migrate {
		selection = leadChoice
	}
	if deps.beforeBind != nil {
		if err := deps.beforeBind(ctx, selection); err != nil {
			return nil, err
		}
	}
	if migrate {
		return b, b.migrateToLead(ctx)
	}
	if !hasSaved && b.state.Selection == leadChoice {
		// A fresh desktop can open without a configured model.
		if m, mux, err := b.prepare(leadChoice, b.catalog.Choices[leadChoice]); err == nil {
			b.state.Identity = m.Identity
			b.current, b.routes = m, mux
			b.identity.Store(&m.Identity)
		}
		return b, nil
	}
	if !hasSaved && catalog.Models != nil && b.state.Selection == "acp" {
		// Selecting ACP by default must not grant network access, even when
		// there happens to be a profile on disk. Apply it explicitly first.
		return b, nil
	}
	m, mux, err := b.prepare(b.state.Selection, b.catalog.Choices[b.state.Selection])
	if err != nil || b.state.Identity != m.Identity {
		// A saved but missing/invalid profile must not break startup or fall
		// back to a potentially online model. The user can repair or detach.
		b.notice = "上次的主管配置不可用或已更改。重新应用后才会连接，本机工作区仍可使用。"
	} else {
		b.current, b.routes = m, mux
		b.identity.Store(&m.Identity)
	}
	return b, nil
}

func (b *agentBindings) valid(id string) bool { return id == "none" || b.catalog.Choices[id] != nil }

func (b *agentBindings) prepare(id string, factory AgentFactory) (AgentModule, *http.ServeMux, error) {
	var m AgentModule
	if id != "none" {
		if factory == nil {
			return AgentModule{}, nil, errBindingUnavailable
		}
		var err error
		m, err = factory(b.deps)
		if err != nil {
			return AgentModule{}, nil, err
		}
		if id == leadChoice && m.BotChat != b.deps.Log.Store.BotChatEnabled() {
			return AgentModule{}, nil, errBindingUnavailable
		}
		if m.Name != id || m.Start == nil || m.Wait == nil || m.PauseIfIdle == nil || m.Resume == nil {
			return AgentModule{}, nil, errors.New("module does not implement switch lifecycle")
		}
	}
	mux := http.NewServeMux()
	for _, routes := range m.Routes {
		routes(mux, func(pattern string, h http.HandlerFunc) {
			mux.Handle(pattern, b.deps.Auth.Require(httpapi.GuardLegacyChat(b.deps.Log.Store, h)))
		})
	}
	return m, mux, nil
}

func (b *agentBindings) start(ctx context.Context) {
	b.gate.Lock()
	defer b.gate.Unlock()
	b.root = ctx
	b.startCurrent()
}

func (b *agentBindings) startCurrent() {
	// Exactly one loop matches the storage mode, also after model changes.
	if b.current.Start != nil && b.current.BotChat == b.deps.Log.Store.BotChatEnabled() {
		ctx, stop := context.WithCancel(b.root)
		b.cancel = stop
		b.current.Start(ctx)
	} else {
		sysmap.RegisterProbe("supervisor", sysmap.ProbeFunc(func(context.Context) sysmap.Status {
			return sysmap.Status{State: sysmap.Idle, Summary: "未连接主管"}
		}))
	}
}

func (b *agentBindings) stop() {
	b.serial.Lock()
	defer b.serial.Unlock()
	b.gate.Lock()
	defer b.gate.Unlock()
	b.stopCurrent()
}

func (b *agentBindings) stopCurrent() {
	if b.cancel != nil {
		b.cancel()
		b.current.Wait()
		b.cancel = nil
	}
}

func (b *agentBindings) status(ctx context.Context) bindingStatus {
	b.gate.RLock()
	defer b.gate.RUnlock()
	return b.statusLocked(ctx)
}

func (b *agentBindings) statusLocked(ctx context.Context) bindingStatus {
	v := b.current.status(ctx)
	v.Generation, v.Selection, v.Choices, v.Notice = b.state.Generation, b.state.Selection, b.choices, b.notice
	if b.deps.Log.Store.BotChatEnabled() {
		v.Choices = slices.DeleteFunc(slices.Clone(v.Choices), func(choice string) bool { return choice == "acp" })
	}
	if (v.Selection == "acp" || v.Selection == leadChoice) && v.Module == "" && b.state.Identity == "" && b.notice == "" {
		v.State = "unconfigured"
	}
	return v
}

func (b *agentBindings) selectAgent(ctx context.Context, request bindingRequest) (bindingStatus, error) {
	next := bindingState{Selection: request.Selection, Generation: request.Generation}
	if !b.valid(next.Selection) || next.Generation == 0 || next.Selection == "acp" && b.deps.Log.Store.BotChatEnabled() {
		return bindingStatus{}, errBindingUnavailable
	}
	if !b.serial.TryLock() {
		return bindingStatus{}, errBindingBusy
	}
	defer b.serial.Unlock()
	before := b.status(ctx)
	if before.Generation != next.Generation {
		return bindingStatus{}, errBindingStale
	}
	if before.Selection == next.Selection && before.Notice == "" && (next.Selection == "none" || (before.Module == next.Selection && !request.Reconnect)) {
		return before, nil
	}
	return b.applyAgent(ctx, next, b.catalog.Choices[next.Selection], nil, store.PoolBinding{})
}

// applyAgent requires serial. A prepared model file is committed only after
// the same probe and idle barrier used for a normal supervisor switch.
func (b *agentBindings) applyAgent(ctx context.Context, next bindingState, factory AgentFactory, save func() (func(bool), error), slot store.PoolBinding) (bindingStatus, error) {
	// A model saved from the desktop form binds the lead: the prepared
	// model is probed through its own factory, and the lead is assembled
	// from the saved profile once it is committed.
	toLead := save != nil && next.Selection == "acp" && b.valid(leadChoice)
	m, mux, err := b.prepare(next.Selection, factory)
	if err != nil {
		return bindingStatus{}, errBindingUnavailable
	}
	// The model form probes the prepared model itself (PreparedLocalModel.
	// Probe); the ACP module's own probe would start its child process.
	if m.Probe != nil && !toLead {
		probe, cancel := context.WithTimeout(ctx, 15*time.Second)
		err := m.Probe(probe)
		cancel()
		if err != nil {
			return bindingStatus{}, errBindingUnavailable
		}
	}
	if !b.gate.TryLock() {
		return bindingStatus{}, errBindingBusy
	}
	defer b.gate.Unlock()
	if b.root == nil || b.root.Err() != nil || ctx.Err() != nil {
		return bindingStatus{}, errBindingUnavailable
	}
	if next.Generation == ^uint64(0) {
		return bindingStatus{}, errBindingUnavailable
	}
	if b.current.PauseIfIdle != nil && !b.current.PauseIfIdle() {
		return bindingStatus{}, errBindingBusy
	}
	resume := func() {
		if b.current.Resume != nil {
			b.current.Resume()
		}
	}
	var finish func(bool)
	if save != nil {
		finish, err = save()
		if err != nil {
			resume()
			return bindingStatus{}, errBindingUnavailable
		}
	}
	if toLead {
		if m, mux, err = b.prepare(leadChoice, b.catalog.Choices[leadChoice]); err != nil {
			finish(false)
			resume()
			slog.Warn("cannot assemble the lead from the saved model", "error", err)
			return bindingStatus{}, errBindingUnavailable
		}
		next.Selection = leadChoice
	}
	next.Generation++
	next.Identity = m.Identity
	encoded, _ := json.Marshal(next)
	if err := b.commitBinding(ctx, string(encoded), slot); err != nil {
		if finish != nil {
			finish(false)
		}
		resume()
		slog.Warn("cannot persist supervisor binding", "error", err)
		return bindingStatus{}, errBindingUnavailable
	}
	// No outgoing workers or role/route calls can start in this window.
	b.stopCurrent()
	b.current, b.routes, b.state, b.notice = m, mux, next, ""
	b.identity.Store(&m.Identity)
	if finish != nil {
		finish(true)
	}
	b.startCurrent()
	return b.statusLocked(ctx), nil
}

func (b *agentBindings) Routes(_ *http.ServeMux, protect func(string, http.HandlerFunc)) {
	protect("PUT /api/v1/supervisor/binding", func(w http.ResponseWriter, r *http.Request) {
		if !b.deps.Auth.RequireWorkspaceSettings(w, r) {
			return
		}
		var change bindingRequest
		d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
		d.DisallowUnknownFields()
		var extra json.RawMessage
		if d.Decode(&change) != nil || !errors.Is(d.Decode(&extra), io.EOF) || !b.valid(change.Selection) || change.Generation == 0 {
			bindingErrorReply(w, 400, "invalid", "请选择本机可用的主管及当前绑定版本")
			return
		}
		v, err := b.selectAgent(r.Context(), change)
		if err != nil {
			writeBindingConflict(w, err)
			return
		}
		bindingReply(w, 200, v)
	})
	b.modelRoutes(protect)
}

func writeBindingConflict(w http.ResponseWriter, err error) {
	code := "binding_unavailable"
	if errors.Is(err, errBindingBusy) {
		code = "binding_busy"
	}
	if errors.Is(err, errBindingStale) {
		code = "binding_stale"
	}
	bindingErrorReply(w, http.StatusConflict, code, err.Error())
}

func bindingErrorReply(w http.ResponseWriter, status int, code, message string) {
	bindingReply(w, status, map[string]any{"error": map[string]string{"code": code, "message": message}})
}

func bindingReply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (b *agentBindings) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b.gate.RLock()
	defer b.gate.RUnlock()
	if b.routes != nil && b.root != nil && b.root.Err() == nil {
		if _, pattern := b.routes.Handler(r); pattern != "" {
			b.routes.ServeHTTP(w, r)
			return
		}
	}
	bindingReply(w, 404, map[string]any{"error": map[string]string{"code": "not_found", "message": "no such endpoint"}})
}

func (b *agentBindings) module() AgentModule {
	return AgentModule{Start: b.start, Wait: b.stop, Active: func(thread string) bool {
		b.gate.RLock()
		defer b.gate.RUnlock()
		return b.current.Active != nil && b.current.Active(thread)
	}, RoleRefs: func(ctx context.Context) map[string]string {
		b.gate.RLock()
		defer b.gate.RUnlock()
		return b.current.roleRefs(ctx)
	}, Reviewer: b.role("reviewer"), Approver: b.role("approver"), Inspector: b.role("inspector")}
}

func (b *agentBindings) role(name string) task.Model {
	return task.Model{Name: name, Provider: bindingRole{b, name}}
}

type bindingRole struct {
	b    *agentBindings
	name string
}

func (p bindingRole) Name() string { return p.name }
func (p bindingRole) model() task.Model {
	switch p.name {
	case "reviewer":
		return p.b.current.Reviewer
	case "approver":
		return p.b.current.Approver
	default:
		return p.b.current.Inspector
	}
}
func (p bindingRole) Configured(ctx context.Context) bool {
	p.b.gate.RLock()
	defer p.b.gate.RUnlock()
	return provider.Usable(ctx, p.model().Provider)
}
func (p bindingRole) Stream(ctx context.Context, req provider.Request, emit func(provider.Delta)) (provider.Response, error) {
	p.b.gate.RLock()
	defer p.b.gate.RUnlock()
	m := p.model()
	if !provider.Usable(ctx, m.Provider) {
		return provider.Response{}, errBindingDisabled
	}
	req.Model = m.Name
	return m.Provider.Stream(ctx, req, emit)
}

func (b *agentBindings) autoIdentity() string {
	if ptr := b.identity.Load(); ptr != nil {
		return *ptr
	}
	return ""
}
