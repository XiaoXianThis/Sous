package hub

import (
	"context"
	"encoding/json"
	"log/slog"

	"github.com/XiaoXianThis/Sous/apps/core/internal/autowork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
)

// leadChoice is the resident first-party lead (decision D6), the desktop
// default. "acp" stays for third-party or compatible ACP supervisors.
const leadChoice = "lead"

// migrateToLead moves a saved "acp" binding to the lead once, keeping the
// model the user applied: the lead is started only when the profile still
// matches the identity the user applied.
func (b *agentBindings) migrateToLead(ctx context.Context) error {
	applied := b.state.Identity
	next := bindingState{Selection: leadChoice, Generation: b.state.Generation + 1}
	if next.Generation == 0 {
		next.Generation = 1
	}
	acp, _, err := b.prepare("acp", b.catalog.Choices["acp"])
	if err == nil && applied != "" && acp.Identity == applied {
		if m, mux, err := b.prepare(leadChoice, b.catalog.Choices[leadChoice]); err == nil {
			next.Identity = m.Identity
			b.current, b.routes = m, mux
			b.identity.Store(&m.Identity)
		} else {
			slog.Warn("cannot assemble the lead from the applied model", "error", err)
		}
	}
	if next.Identity == "" {
		b.notice = "上次的主管配置不可用或已更改。重新应用后才会连接，本机工作区仍可使用。"
	}
	b.state = next
	encoded, _ := json.Marshal(next)
	if err := b.deps.Log.Store.SetSetting(ctx, bindingKey, string(encoded)); err != nil {
		slog.Warn("cannot persist the migrated supervisor binding", "error", err)
	}
	return nil
}

// wireAutoWork gives local helpers the bound lead's model and the default
// helper agent. It runs during assembly, before helpers start.
func (b *agentBindings) wireAutoWork() {
	s := b.deps.AutoWork
	if s == nil {
		return
	}
	s.Helper = func() string { return guestwork.HelperCodex }
	if b.catalog.AutoModel == nil {
		return
	}
	s.Model = func() (autowork.Model, bool) {
		id := b.autoIdentity()
		if id == "" {
			return autowork.Model{}, false
		}
		m, ok := b.catalog.AutoModel(id)
		if !ok || m.Provider == nil {
			return autowork.Model{}, false
		}
		m.Identity = id
		return m, true
	}
}
