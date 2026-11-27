package autowork

import (
	"context"
	"errors"
	"math"
	"net/http"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/ids"
	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
	"github.com/XiaoXianThis/Sous/apps/core/internal/workquota"
)

// agentReady is built by the trusted queue reader, after checking the P3
// protocol, current authorization, copy eligibility and pinned binding. Start
// and continuation both go through this decision with their stored priority.
type agentReady struct {
	lease           store.ResourceLease
	enqueueSeq      int64
	botLimit        int
	interruptionSeq int64 // first durable interruption; zero for non-recovery work
}

type agentClaim struct {
	lease            store.ResourceLease
	throttleEpoch    int64
	wakeAt           time.Time
	interruptionSeq  int64
	launch           *AgentInterruption // pre-effect marker; not a recovery dispatch
	continuation     *store.AgentRef
	resumingQuota    bool
	quotaPauseSeq    int64
	quotaContinueKey string
	recovery         *RecoveryAdmission
}

type legacyOccupant struct {
	taskID, botID, projectID string
}

// Install these hooks before Run, and only for an attested P3 runtime.
// fenceStartup verifies or fences earlier runtimes and journals eligible
// interruptions before the first scan. It never claims a new lease or invokes
// F. Leave revoked owners and leases for stop reconciliation, even at startup.
// ready reads both startup recoveries and ordinary work from the durable
// queue, preserving the first interruption seq on repeated failure. Healthy,
// intentionally stopped, and quota-paused sessions are not interruptions.
// The writer-side hooks do not start runtimes or mutate files. ready and
// legacyConflict check both directions of physical copy exclusion, including
// aliases and parked non-Git writers. ready must not filter on machine/bot
// slot counts; a summary probe also omits transient P2 occupancy so queued
// work waiting on it can reserve its pool. seal/run are for non-recovery work.
type agentScheduleHooks struct {
	fenceStartup   func(context.Context) error
	startupReady   func()
	activeLeases   func(*store.Writer) ([]store.ResourceLease, error)
	ready          func(context.Context, *store.Writer, []legacyOccupant, time.Time) ([]agentReady, error)
	legacyConflict func(context.Context, *store.Writer, string) (bool, error)
	seal           func(context.Context, *store.Writer, agentClaim) error // existing live session only
	run            func(context.Context, agentClaim) error
	quotaReceipt   func(context.Context, *store.Writer, string) (AgentQuotaQuiesceReceipt, error)
	anchors        agentAnchorHooks
	recovery       recoveryScheduleHooks
	stop           agentStopHooks
}

func (h *agentScheduleHooks) complete() bool {
	return h != nil && h.fenceStartup != nil && h.activeLeases != nil && h.ready != nil && h.legacyConflict != nil &&
		h.seal != nil && h.run != nil && h.anchors.complete() && h.recovery.complete() && h.stop.complete()
}

// claimAgent runs under s.mu, so P2 cannot take a slot between the occupancy
// sample and commit. The same writer reads P3 usage and eligibility, and A's
// projection checks all resource limits again when acquiring the lease.
func (s *Service) claimAgent(ctx context.Context, slots int) (agentClaim, error) {
	var result agentClaim
	_, err := s.log.Write(ctx, func(w *store.Writer) error {
		now := time.Now()
		ready, live, legacy, err := s.agentQueueSnapshot(ctx, w, now, "")
		if err != nil {
			return err
		}
		result, err = claimAgentQuota(w, now, slots, ready, live, legacy)
		if err != nil || result.lease.ID == "" {
			return err
		}
		result.lease, err = w.ResourceLease(result.lease.ID)
		if err != nil {
			return err
		}
		switch {
		case result.interruptionSeq > 0:
			result.recovery, err = s.prepareAgentRecovery(ctx, w, result)
			return err
		case result.lease.AgentID == "":
			result.launch, err = s.sealAgentLaunch(ctx, w, result)
			return err
		default:
			return s.sealAgentContinuation(ctx, w, &result)
		}
	})
	if err != nil {
		return agentClaim{}, err
	}
	if result.lease.ID != "" {
		s.agentDispatch[result.lease.TaskID] = result.lease.ID
	}
	return result, nil
}

// agentQueueSnapshot is shared by execution and best-effort inference.
// Caller holds s.mu and the writer. A summary probe reads candidates for
// its own pool, including work waiting on a legacy occupant.
func (s *Service) agentQueueSnapshot(ctx context.Context, w *store.Writer, now time.Time, summaryPool string) ([]agentReady, []store.ResourceLease, []workquota.Lease, error) {
	legacy := make([]legacyOccupant, 0, len(s.occupied))
	usage := make([]workquota.Lease, 0, len(s.occupied))
	for _, local := range s.occupied {
		legacy = append(legacy, local)
		usage = append(usage, workquota.Lease{TaskID: local.taskID, BotID: local.botID, Machine: true})
	}
	live, err := s.agents.activeLeases(w)
	if err != nil {
		return nil, nil, nil, err
	}
	if summaryPool != "" {
		legacy = nil // Read pending work, not just work P2 leaves runnable now.
	}
	ready, err := s.agents.ready(ctx, w, legacy, now)
	if err != nil {
		return nil, nil, nil, err
	}
	selectable := make([]agentReady, 0, len(ready))
	for _, next := range ready {
		_, busy := s.occupied[projectKeyOf(next.lease.ProjectID)]
		_, stopping := s.agentStopping[next.lease.TaskID]
		if stopping || s.agentDispatch[next.lease.TaskID] != "" ||
			(summaryPool == "" && busy) || (summaryPool != "" && next.lease.Pool.PoolID != summaryPool) {
			continue
		}
		allowed, err := liveAgentCandidate(ctx, w, next.lease, now)
		if err != nil {
			return nil, nil, nil, err
		}
		if !allowed {
			continue
		}
		if next.interruptionSeq == 0 && next.lease.AgentID != "" {
			ref, err := w.Agent(next.lease.AgentID)
			if err != nil {
				return nil, nil, nil, err
			}
			if ref.State == "waiting_quota" {
				// An unproven wait is not runnable and must not keep other
				// tasks out of the queue or reserve capacity against summaries.
				prior := next.lease
				prior.AcquiredSeq = math.MaxInt64
				p, err := readPriorQuotaPause(ctx, w, prior, false)
				if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrBotConflict) {
					continue
				}
				if err != nil {
					return nil, nil, nil, err
				}
				if p.epoch != ref.RuntimeEpoch || p.incarnation != ref.SessionIncarnation {
					continue
				}
			}
		}
		selectable = append(selectable, next)
	}
	return selectable, live, usage, nil
}

// Apart from the durable lease, hold a local exclusion until the dispatch
// returns. A runtime can confirm an early pause and release its lease while F
// is still recording the result; the next turn must not overlap that write.
func (s *Service) runAgentClaim(ctx context.Context, claim agentClaim) error {
	defer func() {
		s.mu.Lock()
		if s.agentDispatch[claim.lease.TaskID] == claim.lease.ID {
			delete(s.agentDispatch, claim.lease.TaskID)
		}
		s.mu.Unlock()
		s.poke()
	}()
	// A committed claim can be revoked before this goroutine starts. Do
	// not launch it; the stop pass owns the resulting lease and proof.
	var allowed bool
	_, err := s.log.Write(ctx, func(w *store.Writer) error {
		l, err := w.ResourceLease(claim.lease.ID)
		if err != nil || l.State != "active" || l.RuntimeEpoch != claim.lease.RuntimeEpoch {
			return err
		}
		allowed, err = liveAgentCandidate(ctx, w, l, time.Now())
		if err != nil || !allowed {
			return err
		}
		pool, err := w.QuotaPool(l.Pool.PoolID)
		if err != nil {
			return err
		}
		if l.Pool != pool.Binding {
			return store.ErrBotConflict
		}
		if claim.interruptionSeq != 0 {
			return nil
		}
		if l.AgentID == "" {
			if claim.launch == nil {
				return store.ErrBotConflict
			}
			return checkLaunchAnchor(ctx, w, l, *claim.launch)
		}
		if err := checkAgentContinuation(w, l); err != nil {
			return err
		}
		a, err := w.Agent(l.AgentID)
		if err != nil {
			return err
		}
		if claim.continuation == nil || !sameAgentSession(a, *claim.continuation) {
			return store.ErrBotConflict
		}
		if claim.resumingQuota {
			return checkQuotaContinuation(w, claim, a)
		}
		return nil
	})
	if err != nil || !allowed {
		return err
	}
	if claim.interruptionSeq != 0 {
		return s.runAgentRecovery(ctx, claim)
	}
	return s.agents.run(ctx, claim)
}

// RecoveryAdmission identifies one committed dispatch, not an independent
// right to open a session. In particular, the old process must be safely
// reattached or confirmed unable to write by the inspection adapter.
// It contains private host identities and is not a wire or API DTO.
type RecoveryAdmission struct {
	Interruption  AgentInterruption
	Lease         store.ResourceLease
	Copy          store.CopyLease
	ThrottleEpoch int64
}

// AgentRecoveryDispatchHooks is the aggregate B/D/E/runtime adapter bound to
// one RecoveryAdmission. The five F hooks retain their evidence requirements.
// MarkRecoverySessionLost records a verified old-incarnation loss independently
// of whether a replacement starts. Its receipt adapter must recheck the fenced
// owner in the write transaction and only annotate actual read/replied receipts.
// BlockRecovery runs in the writer that closes the intent: park the agent,
// notify its owning bot, and retain the copy and any uncertain process lease.
// Do not enter another writer or run I/O from BlockRecovery.
type AgentRecoveryDispatchHooks interface {
	AgentRecoveryHooks
	BlockRecovery(context.Context, *store.Writer, AgentInterruption, string) error
}

type recoveryScheduleHooks struct {
	// reserve fences the AgentRef and reserves its original copy under the
	// newly acquired lease. It verifies the first durable interruption seq;
	// it may not open a session or pre-create F's recovery/prompt intent.
	reserve func(context.Context, *store.Writer, store.ResourceLease, int64) (AgentInterruption, store.CopyLease, error)
	// authorize rechecks the current root, delegation, directory and pool
	// authorization and returns the current copy lease from this writer.
	authorize func(context.Context, *store.Writer, RecoveryAdmission) (store.CopyLease, error)
	// bind only constructs the scoped adapters; no external operations.
	bind func(RecoveryAdmission) AgentRecoveryDispatchHooks
}

func (h recoveryScheduleHooks) complete() bool {
	return h.reserve != nil && h.authorize != nil && h.bind != nil
}

func (s *Service) prepareAgentRecovery(ctx context.Context, w *store.Writer, claim agentClaim) (*RecoveryAdmission, error) {
	h := s.agents.recovery
	if !h.complete() {
		return nil, errors.New("recovery: scheduler hooks unavailable")
	}
	lease, err := w.ResourceLease(claim.lease.ID)
	if err != nil {
		return nil, err
	}
	if !activeRecoveryLease(lease, claim.lease) {
		return nil, store.ErrBotConflict
	}
	if err := checkInterruptionEvent(ctx, w, lease.AgentID, lease.RuntimeEpoch, claim.interruptionSeq); err != nil {
		return nil, err
	}
	i, copy, err := h.reserve(ctx, w, lease, claim.interruptionSeq)
	if err != nil {
		return nil, err
	}
	a := RecoveryAdmission{Interruption: i, Lease: lease, Copy: copy, ThrottleEpoch: claim.throttleEpoch}
	if i.Seq != claim.interruptionSeq || (i.Ref.State != "interrupted" && i.Ref.State != "recovering") || !heldRecoveryCopy(i.Ref, copy) {
		return nil, store.ErrBotConflict
	}
	if err := h.checkAdmission(ctx, w, a); err != nil {
		return nil, err
	}
	return &a, nil
}

func activeRecoveryLease(live, expected store.ResourceLease) bool {
	return live.State == "active" && live.Kind == store.WorkExecution && live.ID == expected.ID && live.TaskID == expected.TaskID &&
		live.AgentID != "" && live.AgentID == expected.AgentID && live.BotID == expected.BotID && live.ProjectID == expected.ProjectID &&
		live.RuntimeEpoch == expected.RuntimeEpoch && quotaBindingMatches(expected.Pool, live.Pool)
}

func heldRecoveryCopy(ref store.AgentRef, copy store.CopyLease) bool {
	return ref.CopyID != "" && ref.CopyID == copy.ID && copy.AgentID == ref.ID && copy.TaskID == ref.TaskID && copy.ProjectID == ref.ProjectID &&
		copy.RuntimeEpoch == ref.RuntimeEpoch && copy.Version > 0 && copy.PhysicalKey != "" && copy.DirectoryEpoch != "" &&
		(copy.State == "reserved" || copy.State == "ready" || copy.State == "active")
}

func (h recoveryScheduleHooks) checkAdmission(ctx context.Context, w *store.Writer, a RecoveryAdmission) error {
	ref := a.Interruption.Ref
	lease, err := w.ResourceLease(a.Lease.ID)
	if err != nil {
		return err
	}
	if !activeRecoveryLease(lease, a.Lease) || lease.AgentID != ref.ID || lease.TaskID != ref.TaskID || lease.BotID != ref.BotID ||
		lease.ProjectID != ref.ProjectID || lease.RuntimeEpoch != ref.RuntimeEpoch || !quotaBindingMatches(ref.Pool, lease.Pool) {
		return store.ErrBotConflict
	}
	live, err := w.Agent(ref.ID)
	if err != nil {
		return err
	}
	switch live.State {
	case "interrupted", "recovering", "ready", "running", "idle":
	default:
		return store.ErrBotConflict
	}
	// State and revision may move as the runtime publishes real progress.
	ref.State, ref.Version = live.State, live.Version
	if live != ref {
		return store.ErrBotConflict
	}
	pool, err := w.QuotaPool(lease.Pool.PoolID)
	if err != nil {
		return err
	}
	if !quotaBindingMatches(lease.Pool, pool.Binding) {
		return store.ErrBotConflict
	}
	allowed, err := liveAgentCandidate(ctx, w, lease, time.Now())
	if err != nil {
		return err
	}
	if !allowed {
		return store.ErrBotConflict
	}
	copy, err := h.authorize(ctx, w, a)
	if err != nil {
		return err
	}
	if !heldRecoveryCopy(ref, copy) || copy.PhysicalKey != a.Copy.PhysicalKey || copy.DirectoryEpoch != a.Copy.DirectoryEpoch || copy.Mode != a.Copy.Mode {
		return store.ErrBotConflict
	}
	return nil
}

func (s *Service) runAgentRecovery(ctx context.Context, claim agentClaim) error {
	if claim.recovery == nil || claim.recovery.Interruption.Seq != claim.interruptionSeq || claim.recovery.Lease.ID != claim.lease.ID {
		return errors.New("recovery: missing committed admission")
	}
	a := *claim.recovery
	h := s.agents.recovery
	hooks := h.bind(a)
	if hooks == nil {
		return errors.New("recovery: runtime hooks unavailable")
	}
	journal := RecoveryJournal{Log: s.log, Park: func(w *store.Writer, i AgentInterruption, reason string) error {
		j, err := p3WorkInWriter(ctx, w, i.Ref.TaskID)
		if err != nil {
			return err
		}
		_, stopped, err := agentDelegation(w, j, time.Now())
		if err != nil || stopped {
			return err // The stop path owns terminal notification and resource settlement.
		}
		return hooks.BlockRecovery(ctx, w, i, reason)
	}}
	guarded := checkedRecoveryHooks{
		AgentRecoveryHooks: hooks,
		checkLoss: func(ctx context.Context, i AgentInterruption, in store.ResumeIntent) error {
			return s.checkRecoverySessionLoss(ctx, a.Interruption, i, in)
		},
		check: func(ctx context.Context, ref store.AgentRef) error {
			if !s.log.Store.BotAgentsEnabled() {
				return store.ErrBotAgentsDisabled
			}
			check := a
			check.Interruption.Ref = ref
			_, err := s.log.Write(ctx, func(w *store.Writer) error { return h.checkAdmission(ctx, w, check) })
			return err
		},
	}
	_, err := RecoverAgent(ctx, journal, guarded, a.Interruption)
	return err
}

// Loss is a historical observation, not permission to mount, open or send.
// It should survive a failed replacement, even if that failure also ends the
// execution lease or cancels the turn. The receipt writer repeats ownership
// checks at commit; these reads cannot substitute for that final check.
func (s *Service) checkRecoverySessionLoss(ctx context.Context, original, i AgentInterruption, in store.ResumeIntent) error {
	if !s.log.Store.BotAgentsEnabled() {
		return store.ErrBotAgentsDisabled
	}
	ref := original.Ref
	if i != original || i.Seq <= 0 || ref.SessionIncarnation <= 0 || ref.ACPSessionID == "" || in.Version <= 0 ||
		in.AgentID != ref.ID || in.InterruptionSeq != i.Seq || in.RuntimeEpoch != ref.RuntimeEpoch || in.SessionIncarnation != ref.SessionIncarnation {
		return store.ErrBotConflict
	}
	stored, err := s.log.Store.AgentResume(ctx, ref.ID, i.Seq)
	if err != nil {
		return err
	}
	if stored.CreatedEpoch != ref.RuntimeEpoch || stored.SessionIncarnation != ref.SessionIncarnation ||
		stored.Version < in.Version || stored.IntentHash != in.IntentHash {
		return store.ErrBotConflict
	}
	live, err := s.log.Store.Agent(ctx, ref.ID)
	if err != nil {
		return err
	}
	if live.SessionIncarnation < ref.SessionIncarnation || live.SessionIncarnation-ref.SessionIncarnation > 1 ||
		(live.SessionIncarnation == ref.SessionIncarnation) != (live.ACPSessionID == ref.ACPSessionID) {
		return store.ErrBotConflict
	}
	live.State, live.Version = ref.State, ref.Version
	live.SessionIncarnation, live.ACPSessionID = ref.SessionIncarnation, ref.ACPSessionID
	if live != ref {
		return store.ErrBotConflict
	}
	return nil
}

// Recheck at each adapter boundary; an adapter must also fence the actual
// effect at its runtime boundary, since host I/O runs outside the writer.
type checkedRecoveryHooks struct {
	AgentRecoveryHooks
	check     func(context.Context, store.AgentRef) error
	checkLoss func(context.Context, AgentInterruption, store.ResumeIntent) error
}

func (h checkedRecoveryHooks) InspectRecovery(ctx context.Context, i AgentInterruption) (RecoverySnapshot, error) {
	if err := h.check(ctx, i.Ref); err != nil {
		return RecoverySnapshot{}, err
	}
	return h.AgentRecoveryHooks.InspectRecovery(ctx, i)
}

func (h checkedRecoveryHooks) ReconcileRecovery(ctx context.Context, i AgentInterruption, in store.ResumeIntent) (RecoveryProgress, error) {
	if err := h.check(ctx, i.Ref); err != nil {
		return "", err
	}
	return h.AgentRecoveryHooks.ReconcileRecovery(ctx, i, in)
}

func (h checkedRecoveryHooks) OpenRecoverySession(ctx context.Context, i AgentInterruption, in store.ResumeIntent, mode RecoverySessionMode) (store.AgentRef, error) {
	if err := h.check(ctx, i.Ref); err != nil {
		// A permission/fence check cannot prove that the adapter rejected load.
		return store.AgentRef{}, ErrRecoveryUncertain
	}
	return h.AgentRecoveryHooks.OpenRecoverySession(ctx, i, in, mode)
}

func (h checkedRecoveryHooks) MarkRecoverySessionLost(ctx context.Context, i AgentInterruption, in store.ResumeIntent) error {
	settle, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err := h.checkLoss(settle, i, in); err != nil {
		return err
	}
	return h.AgentRecoveryHooks.MarkRecoverySessionLost(settle, i, in)
}

func (h checkedRecoveryHooks) ContinueRecovery(ctx context.Context, ref store.AgentRef, in store.ResumeIntent, prompt RecoveryPrompt) (RecoveryProgress, error) {
	if err := h.check(ctx, ref); err != nil {
		return "", err
	}
	return h.AgentRecoveryHooks.ContinueRecovery(ctx, ref, in, prompt)
}

type quotaPoolReader interface {
	QuotaPool(poolID string) (store.PoolState, error)
}

type quotaClaimWriter interface {
	quotaPoolReader
	BotScheduleCursor(poolID string, priority store.WorkPriority) (string, error)
	AcquireResourceLease(store.ResourceLease, store.ResourceLimits) error
}

type quotaConfigWriter interface {
	quotaPoolReader
	QuotaPoolForSource(sourceRef string) (store.PoolState, error)
	PutQuotaPool(store.PoolState, int64) error
}

// quotaPoolForBinding resolves an already verified opaque credential slot.
// It never derives one from a model ID or Key, nor advances its pin revision.
func quotaPoolForBinding(w quotaConfigWriter, pin store.PoolBinding, label string) (store.PoolState, error) {
	limit := workquota.DefaultKeyLimit
	if pin.Source == store.PoolAccount {
		limit = workquota.DefaultAccountLimit
	}
	return quotaPoolForBindingLimit(w, pin, label, limit)
}

func quotaPoolForBindingLimit(w quotaConfigWriter, pin store.PoolBinding, label string, limit int) (store.PoolState, error) {
	if pin.SourceRef == "" || pin.BindingRevision <= 0 {
		return store.PoolState{}, errors.New("missing verified quota slot")
	}
	if pin.Source != store.PoolProvider && pin.Source != store.PoolAccount {
		return store.PoolState{}, errors.New("unknown quota source")
	}
	p, err := w.QuotaPoolForSource(pin.SourceRef)
	if err == nil {
		if pin.PoolID == "" {
			pin.PoolID = p.Binding.PoolID
		}
		if pin != p.Binding {
			return store.PoolState{}, store.ErrBotConflict
		}
		return p, nil
	}
	if !errors.Is(err, store.ErrNotFound) || pin.PoolID != "" {
		return store.PoolState{}, err // Never recreate a missing pinned pool.
	}
	pin.PoolID = ids.New()
	p = store.PoolState{Binding: pin, Label: label, Configured: limit, Effective: limit}
	if err := w.PutQuotaPool(p, 0); err != nil {
		return store.PoolState{}, err
	}
	return w.QuotaPool(pin.PoolID)
}

// configureQuotaLimit uses a settings CAS, not the reducer's state version:
// intervening model observations must not invalidate a settings edit.
func configureQuotaLimit(w quotaConfigWriter, id string, configVersion int64, limit int) error {
	if limit < 1 || limit > MaxQuotaPoolLimit {
		return ErrQuotaLimitRange
	}
	p, err := w.QuotaPool(id)
	if err != nil {
		return err
	}
	if p.ConfigVersion != configVersion {
		return store.ErrBotConflict
	}
	if p.Configured == limit {
		return nil
	}
	policy := quotaPolicy(p)
	policy.SetLimit(limit)
	p.Configured, p.Effective = policy.ConfiguredLimit, policy.EffectiveLimit
	return w.PutQuotaPool(p, p.Version)
}

// claimAgentQuota must run inside the same writer that loaded ready and live
// and records the resulting start/continue intent. legacy contains current P2
// occupancy sampled under the shared scheduler lock. A worker may start only
// once that outer transaction commits, never on a tentative lease.
func claimAgentQuota(w quotaClaimWriter, now time.Time, slots int, ready []agentReady, live []store.ResourceLease, legacy []workquota.Lease) (agentClaim, error) {
	if len(ready) == 0 {
		return agentClaim{}, nil
	}
	snapshot, pools, tasks, err := agentQuotaSnapshot(w, slots, ready, live, legacy)
	if err != nil {
		return agentClaim{}, err
	}
	for priority := store.WorkNormal; priority <= store.WorkUser; priority++ {
		last, err := w.BotScheduleCursor("", priority)
		if err != nil {
			return agentClaim{}, err
		}
		snapshot.LastBot[priority] = last
	}
	d := workquota.Choose(now, snapshot)
	if d.Next == nil {
		return agentClaim{wakeAt: d.WakeAt}, nil
	}
	next := tasks[d.Next.TaskID]
	lease := next.lease
	lease.ID = ids.New()
	p := pools[lease.Pool.PoolID]
	limits := store.ResourceLimits{MachineSlots: slots, BotMaxParallel: snapshot.BotLimits[lease.BotID], PoolVersion: p.Version, Now: now.UnixMilli()}
	for _, l := range legacy {
		if l.Machine {
			limits.OtherMachineUsed++
		}
		if l.Machine && l.BotID == lease.BotID {
			limits.OtherBotUsed++
		}
	}
	if err := w.AcquireResourceLease(lease, limits); err != nil {
		return agentClaim{}, err
	}
	return agentClaim{lease: lease, throttleEpoch: p.ThrottleEpoch, interruptionSeq: next.interruptionSeq}, nil
}

func agentQuotaSnapshot(w quotaPoolReader, slots int, ready []agentReady, live []store.ResourceLease, legacy []workquota.Lease) (workquota.Snapshot, map[string]store.PoolState, map[string]agentReady, error) {
	snapshot := workquota.Snapshot{
		MachineSlots: slots,
		Pools:        make(map[string]workquota.Pool),
		BotLimits:    make(map[string]int),
		Leases:       append([]workquota.Lease(nil), legacy...),
	}
	for _, lease := range live {
		if lease.State == "released" {
			continue
		}
		l := workquota.Lease{TaskID: lease.TaskID, PoolID: lease.Pool.PoolID}
		if lease.Kind == store.WorkExecution {
			l.BotID, l.Machine = lease.BotID, true
		}
		snapshot.Leases = append(snapshot.Leases, l)
	}
	pools := make(map[string]store.PoolState)
	tasks := make(map[string]agentReady)
	for _, next := range ready {
		l := next.lease
		if l.TaskID == "" || l.BotID == "" || l.ProjectID == "" || l.RuntimeEpoch <= 0 || l.Kind != store.WorkExecution ||
			l.Priority < store.WorkNormal || l.Priority > store.WorkUser || l.Pool.PoolID == "" || next.enqueueSeq <= 0 ||
			next.interruptionSeq < 0 || next.interruptionSeq > 0 && l.AgentID == "" {
			return workquota.Snapshot{}, nil, nil, errors.New("invalid agent claim candidate")
		}
		if _, duplicate := tasks[l.TaskID]; duplicate {
			return workquota.Snapshot{}, nil, nil, errors.New("multiple eligible submissions for one agent task")
		}
		tasks[l.TaskID] = next
		p, known := pools[l.Pool.PoolID]
		if !known {
			var err error
			p, err = w.QuotaPool(l.Pool.PoolID)
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				return workquota.Snapshot{}, nil, nil, err
			}
			pools[l.Pool.PoolID] = p
		}
		// A removed or rotated binding is not quota waiting and may not be
		// substituted with another pool or the new revision of the same slot.
		if !quotaBindingMatches(l.Pool, p.Binding) {
			continue
		}
		snapshot.Pools[l.Pool.PoolID] = quotaPolicy(p)
		limit := min(workquota.MaxBotLimit, next.botLimit)
		if current, ok := snapshot.BotLimits[l.BotID]; ok {
			limit = min(limit, current)
		}
		snapshot.BotLimits[l.BotID] = limit
		snapshot.Candidates = append(snapshot.Candidates, workquota.Candidate{
			TaskID: l.TaskID, BotID: l.BotID, PoolID: l.Pool.PoolID, EnqueueSeq: next.enqueueSeq, Priority: workquota.Priority(l.Priority),
		})
	}
	return snapshot, pools, tasks, nil
}

func quotaBindingMatches(pin, current store.PoolBinding) bool {
	return pin.PoolID == current.PoolID && pin.BindingRevision > 0 && pin.BindingRevision == current.BindingRevision &&
		(pin.Source == "" || pin.Source == current.Source) && (pin.SourceRef == "" || pin.SourceRef == current.SourceRef)
}

func quotaPolicy(p store.PoolState) workquota.Pool {
	return workquota.Pool{
		ConfiguredLimit: p.Configured, EffectiveLimit: p.Effective, CooldownUntil: fromMillis(p.CooldownUntil),
		Epoch: uint64(p.ThrottleEpoch), BackoffStep: uint8(p.BackoffStep), SuccessStreak: uint8(p.SuccessStreak),
	}
}

type quotaObservationWriter interface {
	quotaPoolReader
	ResourceLease(leaseID string) (store.ResourceLease, error)
	RecordThrottleObservation(observation store.ThrottleObservation, next store.PoolState, expectedVersion int64) (bool, error)
}

// observeQuota is called only for trusted host observations. The worker's
// identity is fenced again by the writer; result strings and wire HTTP status
// are never used for classification here.
func observeQuota(w quotaObservationWriter, now time.Time, obs store.ThrottleObservation) (bool, error) {
	var outcome workquota.Outcome
	switch obs.Kind {
	case "limited":
		outcome = workquota.RateLimited
	case "success":
		outcome = workquota.ModelSuccess
	default:
		return false, nil
	}
	lease, err := w.ResourceLease(obs.LeaseID)
	if err != nil {
		return false, err
	}
	if obs.ID == "" || obs.RuntimeEpoch <= 0 || obs.ThrottleEpoch < 0 || lease.RuntimeEpoch != obs.RuntimeEpoch ||
		lease.Pool.PoolID != obs.PoolID || (lease.State != "active" && lease.State != "draining") {
		return false, errors.New("stale quota observation")
	}
	p, err := w.QuotaPool(obs.PoolID)
	if err != nil {
		return false, err
	}
	if !quotaBindingMatches(lease.Pool, p.Binding) {
		return false, errors.New("quota binding changed")
	}
	observedAt := fromMillis(obs.ObservedAt)
	if obs.ObservedAt <= 0 || observedAt.After(now) || obs.RetryAfterMS < 0 || obs.RetryAfterMS > math.MaxInt64-obs.ObservedAt || obs.ResetAt < 0 {
		return false, errors.New("invalid quota observation time")
	}
	resetAt := fromMillis(obs.ResetAt)
	if obs.RetryAfterMS > 0 {
		if until := time.UnixMilli(obs.ObservedAt + obs.RetryAfterMS); until.After(resetAt) {
			resetAt = until
		}
	}
	policy := quotaPolicy(p)
	if policy.Observe(now, workquota.Observation{Outcome: outcome, Epoch: uint64(obs.ThrottleEpoch), ObservedAt: observedAt, ResetAt: resetAt}) {
		p.Effective = policy.EffectiveLimit
		if !policy.CooldownUntil.IsZero() {
			p.CooldownUntil = policy.CooldownUntil.UnixMilli()
		}
		p.ThrottleEpoch, p.BackoffStep, p.SuccessStreak = int64(policy.Epoch), int(policy.BackoffStep), int(policy.SuccessStreak)
	}
	return w.RecordThrottleObservation(obs, p, p.Version)
}

// upstreamThrottle selects an actual upstream 429 and normalizes its timing
// before persisting anything. Host relay metadata never uses the translated
// status or error body as evidence.
func upstreamThrottle(claim agentClaim, id string, now time.Time, upstream *provider.UpstreamError) (store.ThrottleObservation, bool) {
	if upstream == nil || upstream.Status != http.StatusTooManyRequests {
		return store.ThrottleObservation{}, false
	}
	observed := upstream.ReceivedAt
	if observed.IsZero() || observed.After(now) {
		observed = now
	}
	obs := store.ThrottleObservation{
		ID: id, LeaseID: claim.lease.ID, PoolID: claim.lease.Pool.PoolID, RuntimeEpoch: claim.lease.RuntimeEpoch,
		ThrottleEpoch: claim.throttleEpoch, Kind: "limited", ObservedAt: observed.UnixMilli(),
	}
	if !upstream.ResetAt.IsZero() {
		obs.ResetAt = upstream.ResetAt.UnixMilli()
	}
	if retry := workquota.RetryAfterAt(observed, upstream.RetryAfter); !retry.IsZero() {
		if delay := retry.Sub(observed); observed.Add(delay).Equal(retry) && delay >= time.Millisecond {
			obs.RetryAfterMS = retry.UnixMilli() - obs.ObservedAt
		} else if ms := retry.UnixMilli(); ms > obs.ResetAt {
			// Keep absolute dates beyond time.Duration, and distinguish a
			// valid zero-second header from absent RetryAfterMS (also zero).
			obs.ResetAt = ms
		}
	}
	return obs, true
}

func fromMillis(ms int64) time.Time {
	if ms == 0 {
		return time.Time{}
	}
	return time.UnixMilli(ms)
}

var (
	_ quotaClaimWriter       = (*store.Writer)(nil)
	_ quotaConfigWriter      = (*store.Writer)(nil)
	_ quotaObservationWriter = (*store.Writer)(nil)
)
