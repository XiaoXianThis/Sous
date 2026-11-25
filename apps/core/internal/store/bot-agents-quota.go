package store

import (
	"context"
	"database/sql"
	"errors"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
)

type quotaPoolRecord struct {
	PoolState
	SourceRef string `json:"source_ref"`
}

func poolWithSource(rec quotaPoolRecord) PoolState {
	rec.Binding.SourceRef = rec.SourceRef
	return rec.PoolState
}

func readQuotaPool(ctx context.Context, q botQuerier, column, value string) (PoolState, error) {
	rec, err := agentRecord[quotaPoolRecord](ctx, q, `SELECT record FROM bot_work_pools WHERE `+column+`=?`, value)
	return poolWithSource(rec), err
}

func (s *Store) QuotaPool(ctx context.Context, poolID string) (PoolState, error) {
	return readQuotaPool(ctx, s.db, "id", poolID)
}

func (w *Writer) QuotaPool(poolID string) (PoolState, error) {
	return readQuotaPool(w.ctx, w.tx, "id", poolID)
}

func (w *Writer) QuotaPoolForSource(sourceRef string) (PoolState, error) {
	return readQuotaPool(w.ctx, w.tx, "source_ref", sourceRef)
}

func (s *Store) QuotaPools(ctx context.Context) ([]PoolState, error) {
	recs, err := agentRecords[quotaPoolRecord](ctx, s.db, `SELECT record FROM bot_work_pools ORDER BY id`)
	if err != nil {
		return nil, err
	}
	out := make([]PoolState, 0, len(recs))
	for _, r := range recs {
		out = append(out, poolWithSource(r))
	}
	return out, nil
}

func (w *Writer) PutQuotaPool(pool PoolState, expectedVersion int64) error {
	_, err := w.appendAgentFact(event.BotAgentPoolPut, "", 0, agentChange[quotaPoolRecord]{quotaPoolRecord{pool, pool.Binding.SourceRef}, expectedVersion})
	return err
}

func validPool(p PoolState) bool {
	return agentKey(p.Binding.PoolID) && agentKey(p.Binding.SourceRef) && p.Binding.BindingRevision > 0 &&
		(p.Binding.Source == PoolProvider || p.Binding.Source == PoolAccount) && len(p.Label) <= 200 &&
		p.Configured > 0 && p.Effective > 0 && p.Effective <= p.Configured && p.CooldownUntil >= 0 &&
		p.ThrottleEpoch >= 0 && p.BackoffStep >= 0 && p.SuccessStreak >= 0 && p.ConfigVersion >= 0
}

func projectQuotaPool(w *Writer, ev event.Event, p agentChange[quotaPoolRecord]) error {
	pool := poolWithSource(p.Value)
	if !validPool(pool) {
		return ErrBotConflict
	}
	old, err := w.QuotaPool(pool.Binding.PoolID)
	if err := agentVersion(p.ExpectedVersion, old.Version, err); err != nil {
		return err
	}
	if old.Version > 0 {
		if old.Binding.Source != pool.Binding.Source || old.Binding.SourceRef != pool.Binding.SourceRef ||
			pool.Binding.BindingRevision < old.Binding.BindingRevision || pool.ThrottleEpoch != old.ThrottleEpoch ||
			pool.CooldownUntil != old.CooldownUntil || pool.BackoffStep != old.BackoffStep || pool.SuccessStreak != old.SuccessStreak ||
			pool.Effective > max(1, min(old.Effective, pool.Configured)) {
			return ErrBotConflict
		}
		pool.ConfigVersion = old.ConfigVersion + 1
	} else {
		pool.ConfigVersion = 1
	}
	if err := w.writeQuotaPool(ev.Seq, pool); err != nil {
		return err
	}
	return w.agentQuotaChanged(ev, pool.Binding.PoolID, "limit")
}

func (w *Writer) writeQuotaPool(seq int64, p PoolState) error {
	p.Version = seq
	return w.agentExec(`INSERT INTO bot_work_pools(id,source_ref,record) VALUES(?,?,?) ON CONFLICT(id) DO UPDATE SET record=excluded.record`,
		p.Binding.PoolID, p.Binding.SourceRef, agentRecordJSON(quotaPoolRecord{p, p.Binding.SourceRef}))
}

type throttleFact struct {
	Observation ThrottleObservation
	Next        agentChange[quotaPoolRecord]
}

// RecordThrottleObservation commits the observation and C's pure reducer
// result together; an identical observation replay returns false, nil.
func (w *Writer) RecordThrottleObservation(observation ThrottleObservation, next PoolState, expectedVersion int64) (bool, error) {
	if !w.botAgents {
		return false, ErrBotAgentsDisabled
	}
	old, err := agentRecord[ThrottleObservation](w.ctx, w.tx, `SELECT record FROM bot_work_throttle_observations WHERE id=?`, observation.ID)
	if err == nil {
		if old != observation {
			return false, ErrBotConflict
		}
		return false, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return false, err
	}
	_, err = w.appendAgentFact(event.BotAgentThrottle, "", observation.ObservedAt,
		throttleFact{observation, agentChange[quotaPoolRecord]{quotaPoolRecord{next, next.Binding.SourceRef}, expectedVersion}})
	return err == nil, err
}

func projectThrottleObservation(w *Writer, ev event.Event, p throttleFact) error {
	o := p.Observation
	if !agentKey(o.ID) || !agentOneOf(o.Kind, "limited", "success") || o.ObservedAt <= 0 || o.RetryAfterMS < 0 || o.ResetAt < 0 {
		return ErrBotConflict
	}
	lease, err := w.ResourceLease(o.LeaseID)
	if err != nil {
		return err
	}
	old, err := w.QuotaPool(o.PoolID)
	if err != nil {
		return err
	}
	next := poolWithSource(p.Next.Value)
	if next.Binding.SourceRef == "" {
		next.Binding.SourceRef = old.Binding.SourceRef
	}
	if !validPool(next) || !samePoolBinding(lease.Pool, old.Binding) || lease.Pool.PoolID != o.PoolID || lease.RuntimeEpoch != o.RuntimeEpoch ||
		o.ThrottleEpoch < 0 || o.ThrottleEpoch > old.ThrottleEpoch || old.Version != p.Next.ExpectedVersion ||
		next.Binding != old.Binding || next.Label != old.Label || next.Configured != old.Configured || next.ConfigVersion != old.ConfigVersion ||
		next.ThrottleEpoch < old.ThrottleEpoch || next.ThrottleEpoch-old.ThrottleEpoch > 1 {
		return ErrBotConflict
	}
	next.Version = old.Version
	if o.Kind == "limited" && (next.Effective > old.Effective || next.CooldownUntil < old.CooldownUntil) ||
		o.Kind == "success" && (next.Effective < old.Effective || next.Effective-old.Effective > 1 || next.ThrottleEpoch != old.ThrottleEpoch ||
			(old.CooldownUntil > o.ObservedAt || o.ThrottleEpoch < old.ThrottleEpoch) && next != old) {
		return ErrBotConflict
	}
	if err := w.agentExec(`INSERT INTO bot_work_throttle_observations(id,lease_id,record) VALUES(?,?,?)`, o.ID, o.LeaseID, agentRecordJSON(o)); err != nil {
		return err
	}
	if next == old {
		return nil // e.g. a late success during a newer cooling epoch.
	}
	if err := w.writeQuotaPool(ev.Seq, next); err != nil {
		return err
	}
	reason := "available"
	if next.CooldownUntil > o.ObservedAt {
		reason = "cooldown"
	} else if next.Effective != old.Effective {
		reason = "limit"
	}
	if next.Effective == old.Effective && next.CooldownUntil == old.CooldownUntil {
		return nil
	}
	return w.agentQuotaChanged(ev, o.PoolID, reason)
}

// A process may know only the opaque pool ID and pin revision. Any supplied
// source fields must also match; omitted ones do not change the binding.
func samePoolBinding(pinned, current PoolBinding) bool {
	return pinned.PoolID == current.PoolID && pinned.BindingRevision > 0 && pinned.BindingRevision == current.BindingRevision &&
		(pinned.Source == "" || current.Source == "" || pinned.Source == current.Source) &&
		(pinned.SourceRef == "" || current.SourceRef == "" || pinned.SourceRef == current.SourceRef)
}

type resourceLeaseRecord struct {
	ResourceLease
	SourceRef string        `json:"source_ref"`
	Release   *LeaseRelease `json:"release,omitempty"`
}

func resourceWithSource(r resourceLeaseRecord) ResourceLease {
	r.Pool.SourceRef = r.SourceRef
	return r.ResourceLease
}

func (s *Store) ActiveResourceLeases(ctx context.Context) ([]ResourceLease, error) {
	recs, err := agentRecords[resourceLeaseRecord](ctx, s.db, `SELECT record FROM bot_work_leases WHERE state<>'released' ORDER BY acquired_seq,id`)
	if err != nil {
		return nil, err
	}
	out := make([]ResourceLease, 0, len(recs))
	for _, r := range recs {
		out = append(out, resourceWithSource(r))
	}
	return out, nil
}

func (w *Writer) leaseRecord(leaseID string) (resourceLeaseRecord, error) {
	return agentRecord[resourceLeaseRecord](w.ctx, w.tx, `SELECT record FROM bot_work_leases WHERE id=?`, leaseID)
}

func (w *Writer) ResourceLease(leaseID string) (ResourceLease, error) {
	r, err := w.leaseRecord(leaseID)
	return resourceWithSource(r), err
}

type resourceAcquireFact struct {
	Lease  resourceLeaseRecord
	Limits ResourceLimits
}

// AcquireResourceLease checks all capacities together and advances the
// successful execution claim's round-robin cursor in the same transaction.
func (w *Writer) AcquireResourceLease(lease ResourceLease, limits ResourceLimits) error {
	if !w.botAgents {
		return ErrBotAgentsDisabled
	}
	old, err := w.ResourceLease(lease.ID)
	if err == nil {
		if old.State == "active" && old.Kind == lease.Kind && old.TaskID == lease.TaskID && old.AgentID == lease.AgentID &&
			old.BotID == lease.BotID && old.ProjectID == lease.ProjectID && old.RuntimeEpoch == lease.RuntimeEpoch && old.Priority == lease.Priority &&
			samePoolBinding(lease.Pool, old.Pool) {
			return nil
		}
		return ErrBotConflict
	}
	if !errors.Is(err, ErrNotFound) {
		return err
	}
	_, err = w.appendAgentFact(event.BotAgentLeaseAcquired, lease.TaskID, limits.Now,
		resourceAcquireFact{resourceLeaseRecord{ResourceLease: lease, SourceRef: lease.Pool.SourceRef}, limits})
	return err
}

func projectResourceAcquire(w *Writer, ev event.Event, p resourceAcquireFact) error {
	x, lim := resourceWithSource(p.Lease), p.Limits
	if !agentKey(x.ID) || x.RuntimeEpoch <= 0 || x.Priority < WorkNormal || x.Priority > WorkUser || lim.Now <= 0 ||
		(x.Kind != WorkExecution && x.Kind != WorkInference) || (x.State != "" && x.State != "active") || ev.TaskID != x.TaskID {
		return ErrBotConflict
	}
	pool, err := w.QuotaPool(x.Pool.PoolID)
	if err != nil {
		return err
	}
	if !samePoolBinding(x.Pool, pool.Binding) || pool.Version != lim.PoolVersion || pool.CooldownUntil > lim.Now {
		return ErrBotConflict
	}
	if x.BotID != "" {
		bot, err := w.Bot(x.BotID)
		if err != nil {
			return err
		}
		if bot.ArchivedAt != 0 || bot.ProjectID != x.ProjectID {
			return ErrBotConflict
		}
	} else if x.ProjectID != "" {
		return ErrBotConflict
	}
	var poolUsed, machineUsed, botUsed int
	if err := w.tx.QueryRowContext(w.ctx, `SELECT COUNT(*) FILTER (WHERE pool_id=?),
 COUNT(*) FILTER (WHERE kind='execution'),COUNT(*) FILTER (WHERE kind='execution' AND bot_id=?)
 FROM bot_work_leases WHERE state<>'released'`, x.Pool.PoolID, x.BotID).Scan(&poolUsed, &machineUsed, &botUsed); err != nil {
		return err
	}
	if poolUsed >= pool.Effective {
		return ErrBotConflict
	}
	if x.Kind == WorkExecution {
		if lim.BotMaxParallel <= 0 || lim.BotMaxParallel > 10 || lim.MachineSlots <= 0 || lim.OtherMachineUsed < 0 || lim.OtherBotUsed < 0 ||
			machineUsed >= lim.MachineSlots || lim.OtherMachineUsed >= lim.MachineSlots-machineUsed ||
			botUsed >= lim.BotMaxParallel || lim.OtherBotUsed >= lim.BotMaxParallel-botUsed {
			return ErrBotConflict
		}
		if err := w.checkExecutionLease(x, ev.TS); err != nil {
			return err
		}
	} else if x.TaskID != "" || x.AgentID != "" {
		return ErrBotConflict
	}
	x.Pool, x.State, x.AcquiredSeq, x.ReleasedSeq, x.Version = pool.Binding, "active", ev.Seq, 0, ev.Seq
	record := resourceLeaseRecord{ResourceLease: x, SourceRef: x.Pool.SourceRef}
	if err := w.agentExec(`INSERT INTO bot_work_leases(id,task_id,agent_id,bot_id,pool_id,record) VALUES(?,?,?,?,?,?)`,
		x.ID, null(x.TaskID), null(x.AgentID), null(x.BotID), x.Pool.PoolID, agentRecordJSON(record)); err != nil {
		return err
	}
	if x.Kind == WorkExecution {
		for _, id := range []string{"", x.Pool.PoolID} {
			if err := w.agentExec(`INSERT INTO bot_work_scheduler(pool_id,priority,bot_id) VALUES(?,?,?)
 ON CONFLICT(pool_id,priority) DO UPDATE SET bot_id=excluded.bot_id`, id, x.Priority, x.BotID); err != nil {
				return err
			}
		}
		if err := w.agentTeamChanged(ev, x.BotID, x.TaskID, "", "running"); err != nil {
			return err
		}
	}
	return w.agentQuotaChanged(ev, x.Pool.PoolID, "leases")
}

func (w *Writer) checkExecutionLease(x ResourceLease, at int64) error {
	own, err := w.agentWorkOwner(x.TaskID)
	if err != nil {
		return err
	}
	if !own.p3() || !own.Active || x.BotID != own.BotID || x.ProjectID != own.ProjectID ||
		!agentOneOf(own.State, "queued", "running", "done", "interrupted") {
		return ErrBotConflict
	}
	if err := w.checkAgentDelegation(own.DelegationID, own.BotID, own.ProjectID, at); err != nil {
		return err
	}
	a, err := readAgent(w.ctx, w.tx, "task_id", x.TaskID)
	if err == nil {
		if (x.AgentID != "" && a.ID != x.AgentID) || !samePoolBinding(x.Pool, a.Pool) || a.RuntimeEpoch > x.RuntimeEpoch ||
			own.State == "interrupted" && (x.AgentID != a.ID || !agentOneOf(a.State, "interrupted", "recovering")) {
			return ErrBotConflict
		}
	} else if !errors.Is(err, ErrNotFound) || x.AgentID != "" {
		return errOrConflict(err)
	} else if agentOneOf(own.State, "done", "interrupted") {
		return ErrBotConflict
	}
	prior, err := agentRecord[resourceLeaseRecord](w.ctx, w.tx, `SELECT record FROM bot_work_leases WHERE task_id=? ORDER BY acquired_seq DESC LIMIT 1`, x.TaskID)
	if err == nil {
		if prior.State != "released" || x.RuntimeEpoch < prior.RuntimeEpoch ||
			x.RuntimeEpoch == prior.RuntimeEpoch && (prior.Release == nil || prior.Release.Kind != "paused") || !samePoolBinding(x.Pool, resourceWithSource(prior).Pool) {
			return ErrBotConflict
		}
	} else if !errors.Is(err, ErrNotFound) {
		return err
	}
	return nil
}

func (w *Writer) DrainResourceLease(leaseID string, runtimeEpoch int64) error {
	if !w.botAgents {
		return ErrBotAgentsDisabled
	}
	lease, err := w.ResourceLease(leaseID)
	if err != nil {
		return err
	}
	if lease.RuntimeEpoch == runtimeEpoch && lease.State == "draining" {
		return nil
	}
	_, err = w.appendAgentFact(event.BotAgentLeaseDraining, lease.TaskID, 0, LeaseRelease{LeaseID: leaseID, RuntimeEpoch: runtimeEpoch})
	return err
}

func (w *Writer) ReleaseResourceLease(release LeaseRelease) error {
	if !w.botAgents {
		return ErrBotAgentsDisabled
	}
	rec, err := w.leaseRecord(release.LeaseID)
	if err != nil {
		return err
	}
	if rec.State == "released" && rec.Release != nil && *rec.Release == release {
		return nil
	}
	_, err = w.appendAgentFact(event.BotAgentLeaseReleased, rec.TaskID, 0, release)
	return err
}

func projectResourceRelease(w *Writer, ev event.Event, p LeaseRelease) error {
	r, err := w.leaseRecord(p.LeaseID)
	if err != nil {
		return err
	}
	if r.RuntimeEpoch != p.RuntimeEpoch || ev.TaskID != r.TaskID || r.State == "released" {
		return ErrBotConflict
	}
	r.Version = ev.Seq
	if ev.Type == event.BotAgentLeaseDraining {
		if r.State != "active" || p.Kind != "" || p.EvidenceID != "" {
			return ErrBotConflict
		}
		r.State = "draining"
	} else {
		if !agentKey(p.EvidenceID) || !agentOneOf(p.Kind, "paused", "exited") || r.State == "draining" && p.Kind != "exited" {
			return ErrBotConflict
		}
		r.State, r.ReleasedSeq, r.Release = "released", ev.Seq, &p
	}
	if err := w.agentExec(`UPDATE bot_work_leases SET record=? WHERE id=?`, agentRecordJSON(r), p.LeaseID); err != nil {
		return err
	}
	if r.Kind == WorkExecution {
		if err := w.agentTeamChanged(ev, r.BotID, r.TaskID, "", "wait"); err != nil {
			return err
		}
	}
	return w.agentQuotaChanged(ev, r.Pool.PoolID, "leases")
}

// An empty poolID identifies the workspace-wide cursor. The empty result
// means that no bot has yet been scheduled at this priority.
func (w *Writer) BotScheduleCursor(poolID string, priority WorkPriority) (string, error) {
	var botID string
	err := w.tx.QueryRowContext(w.ctx, `SELECT bot_id FROM bot_work_scheduler WHERE pool_id=? AND priority=?`, poolID, priority).Scan(&botID)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return botID, err
}
