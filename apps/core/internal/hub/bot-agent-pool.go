package hub

import (
	"context"
	"errors"

	"github.com/XiaoXianThis/Sous/apps/core/internal/autowork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

func (b *agentBindings) commitBinding(ctx context.Context, value string, slot store.PoolBinding) error {
	if slot.SourceRef == "" || b.deps.AutoWork == nil || !b.deps.Log.Store.BotAgentsEnabled() {
		return b.deps.Log.Store.SetSetting(ctx, bindingKey, value)
	}
	_, err := b.deps.Log.Write(ctx, func(w *store.Writer) error {
		if err := commitAgentPoolConfig(w, b.deps.AutoWork, slot); err != nil {
			return err
		}
		_, err := w.Tx().ExecContext(ctx, `INSERT INTO settings(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, bindingKey, value)
		return err
	})
	return err
}

// The trusted model configuration writer is the only place that advances a
// registered slot's pin. Do not copy this behavior into eligibility, summary,
// or projection reads; a revision mismatch there is a binding change.
func commitAgentPoolConfig(w *store.Writer, service *autowork.Service, slot store.PoolBinding) error {
	if slot.Source != store.PoolProvider || slot.SourceRef == "" || slot.BindingRevision <= 0 || slot.PoolID != "" {
		return store.ErrBotConflict
	}
	p, err := w.QuotaPoolForSource(slot.SourceRef)
	if errors.Is(err, store.ErrNotFound) {
		_, err = service.QuotaPoolForBinding(w, slot, "Sous")
		return err
	}
	if err != nil {
		return err
	}
	if slot.Source != p.Binding.Source || slot.BindingRevision < p.Binding.BindingRevision {
		return store.ErrBotConflict
	}
	if slot.BindingRevision == p.Binding.BindingRevision {
		return nil
	}
	// Keep user configuration and all throttle observations on this pool.
	p.Binding.BindingRevision = slot.BindingRevision
	return w.PutQuotaPool(p, p.Version)
}
