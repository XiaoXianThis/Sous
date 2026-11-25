package autowork

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

const MaxQuotaPoolLimit = 64

var ErrQuotaLimitRange = errors.New("quota pool limit out of range")

// QuotaPoolView contains only public pool fields. SourceRef and binding
// revisions are host-only, and the label must be a non-secret display name.
type QuotaPoolView struct {
	ID              string           `json:"id"`
	Label           string           `json:"label"`
	Source          store.PoolSource `json:"source"`
	ConfiguredLimit int              `json:"configured_limit"`
	EffectiveLimit  int              `json:"effective_limit"`
	ActiveLeases    int              `json:"active_leases"`
	WaitingCount    int              `json:"waiting_count"`
	State           string           `json:"state"`
	RetryAt         int64            `json:"retry_at,omitempty"`
	ConfigVersion   int64            `json:"config_version"`
}

// QuotaPoolInspector checks owner visibility and whether the exact pinned
// credential slot is still usable. It must use the caller's read transaction
// for DB state and must not probe an upstream or modify bindings.
type QuotaPoolInspector func(context.Context, *sql.Tx, store.PoolBinding) (visible, available bool, err error)

// QuotaPoolWaiter is a trusted eligible queue entry read in the same snapshot
// as the pools. It must already pass non-capacity gates and have an exact pin.
type QuotaPoolWaiter struct {
	TaskID string
	Pool   store.PoolBinding
}

// ReadQuotaPoolViews projects the public contract alongside last_seq in the
// caller's snapshot. All durable active and draining leases count, including
// inference; any task already holding a lease is not also counted as waiting.
func ReadQuotaPoolViews(ctx context.Context, tx *sql.Tx, inspect QuotaPoolInspector, ready []QuotaPoolWaiter) ([]QuotaPoolView, error) {
	if inspect == nil {
		return nil, errors.New("quota pool visibility check required")
	}
	return readQuotaPoolViews(ctx, tx, inspect, ready, "", time.Now().UnixMilli())
}

func readQuotaPoolViews(ctx context.Context, tx *sql.Tx, inspect QuotaPoolInspector, ready []QuotaPoolWaiter, id string, now int64) ([]QuotaPoolView, error) {
	rows, err := tx.QueryContext(ctx, `SELECT p.record, p.source_ref, (SELECT COUNT(*) FROM bot_work_leases l
 WHERE l.pool_id=p.id AND l.state IN ('active','draining')) FROM bot_work_pools p WHERE (?='' OR p.id=?) ORDER BY p.id`, id, id)
	if err != nil {
		return nil, err
	}
	type poolUsage struct {
		pool store.PoolState
		used int
	}
	var pools []poolUsage
	for rows.Next() {
		var p poolUsage
		var record []byte
		var sourceRef string
		if err := rows.Scan(&record, &sourceRef, &p.used); err != nil {
			rows.Close()
			return nil, err
		}
		if err := json.Unmarshal(record, &p.pool); err != nil {
			rows.Close()
			return nil, err
		}
		p.pool.Binding.SourceRef = sourceRef
		pools = append(pools, p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()

	active := make(map[string]bool)
	if len(pools) != 0 && len(ready) != 0 {
		rows, err := tx.QueryContext(ctx, `SELECT task_id FROM bot_work_leases WHERE state IN ('active','draining') AND task_id IS NOT NULL`)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var taskID string
			if err := rows.Scan(&taskID); err != nil {
				return nil, err
			}
			active[taskID] = true
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	waiters := make(map[string][]QuotaPoolWaiter)
	for _, q := range ready {
		if q.TaskID != "" && !active[q.TaskID] {
			waiters[q.Pool.PoolID] = append(waiters[q.Pool.PoolID], q)
		}
	}
	out := make([]QuotaPoolView, 0, len(pools))
	for _, usage := range pools {
		p := usage.pool
		visible, available, err := inspect(ctx, tx, p.Binding)
		if err != nil {
			return nil, err
		}
		if !visible {
			continue
		}
		v := QuotaPoolView{ID: p.Binding.PoolID, Label: p.Label, Source: p.Binding.Source, ConfiguredLimit: p.Configured,
			EffectiveLimit: p.Effective, ActiveLeases: usage.used, ConfigVersion: p.ConfigVersion, State: "normal"}
		switch {
		case !available:
			v.State = "unavailable"
		case p.CooldownUntil > now:
			v.State, v.RetryAt = "cooldown", p.CooldownUntil
		case usage.used >= p.Effective:
			v.State = "full"
		}
		if v.State == "cooldown" || v.State == "full" {
			seen := make(map[string]bool)
			for _, q := range waiters[v.ID] {
				if q.Pool == p.Binding {
					seen[q.TaskID] = true
				}
			}
			v.WaitingCount = len(seen)
		}
		out = append(out, v)
	}
	return out, nil
}

// WriteQuotaPoolLimit applies the settings CAS in the caller's event writer.
// HTTP adapters must first check owner visibility using that same writer.
func WriteQuotaPoolLimit(w *store.Writer, poolID string, configVersion int64, limit int) error {
	return configureQuotaLimit(w, poolID, configVersion, limit)
}

// QuotaPools is the local scheduler's view. HTTP uses ReadQuotaPoolViews with
// the host's independent visibility and credential-availability checks.
func (s *Service) QuotaPools(ctx context.Context) ([]QuotaPoolView, error) {
	return s.localQuotaPools(ctx, "", nil)
}

// SetQuotaPoolLimit changes only the configured ceiling, using its own CAS
// version. Decreasing the ceiling can clamp effective capacity immediately.
func (s *Service) SetQuotaPoolLimit(ctx context.Context, poolID string, configVersion int64, limit int) (QuotaPoolView, error) {
	views, err := s.localQuotaPools(ctx, poolID, func(w *store.Writer) error {
		return WriteQuotaPoolLimit(w, poolID, configVersion, limit)
	})
	if err != nil {
		return QuotaPoolView{}, err
	}
	return views[0], nil
}

func (s *Service) localQuotaPools(ctx context.Context, id string, update func(*store.Writer) error) ([]QuotaPoolView, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var views []QuotaPoolView
	_, err := s.log.Write(ctx, func(w *store.Writer) error {
		if update != nil {
			if err := update(w); err != nil {
				return err
			}
		}
		now := time.Now()
		installed := s.agents != nil && s.log.Store.BotAgentsEnabled()
		var ready []QuotaPoolWaiter
		if installed {
			candidates, err := s.agents.ready(ctx, w, nil, now)
			if err != nil {
				return err
			}
			for _, q := range candidates {
				allowed, err := liveAgentCandidate(ctx, w, q.lease, now)
				if err != nil {
					return err
				}
				if allowed {
					ready = append(ready, QuotaPoolWaiter{TaskID: q.lease.TaskID, Pool: q.lease.Pool})
				}
			}
		}
		inspect := func(context.Context, *sql.Tx, store.PoolBinding) (bool, bool, error) { return true, installed, nil }
		var err error
		views, err = readQuotaPoolViews(ctx, w.Tx(), inspect, ready, id, now.UnixMilli())
		if err == nil && update != nil && len(views) == 0 {
			return store.ErrNotFound
		}
		return err
	})
	return views, err
}

// AgentQuotaStatus is a durable session phase plus a known quota retry time,
// if any. RetryAt is not a promise that machine or bot slots will be free.
type AgentQuotaStatus struct {
	AgentID string `json:"agent_id"`
	PoolID  string `json:"pool_id"`
	State   string `json:"state"`
	RetryAt int64  `json:"retry_at,omitempty"`
}

func (s *Service) AgentQuotaStatus(ctx context.Context, agentID string) (AgentQuotaStatus, error) {
	var out AgentQuotaStatus
	_, err := s.log.Write(ctx, func(w *store.Writer) error {
		a, err := w.Agent(agentID)
		if err != nil {
			return err
		}
		out = AgentQuotaStatus{AgentID: a.ID, PoolID: a.Pool.PoolID, State: a.State}
		if a.State != "waiting_quota" {
			return nil
		}
		pool, err := w.QuotaPool(a.Pool.PoolID)
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if quotaBindingMatches(a.Pool, pool.Binding) && pool.CooldownUntil > time.Now().UnixMilli() {
			out.RetryAt = pool.CooldownUntil
		}
		return nil
	})
	return out, err
}
