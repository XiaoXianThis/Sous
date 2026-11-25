package autowork

import "github.com/XiaoXianThis/Sous/apps/core/internal/store"

// QuotaPoolForBinding resolves or registers a pool for an already verified
// opaque credential slot. Call it with an event writer, not at HTTP read time.
// Existing pools retain their configured limit and cannot be silently repinned.
func (s *Service) QuotaPoolForBinding(w *store.Writer, pin store.PoolBinding, label string) (store.PoolState, error) {
	slots := s.Slots
	if slots <= 0 {
		slots = workstationDefaultSlots()
	}
	return quotaPoolForBindingLimit(w, pin, label, min(MaxQuotaPoolLimit, max(1, slots)))
}
