package hub

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/autowork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/botwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/httpapi"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

func (h *Hub) desktopAgentCandidate(catalog *LocalAgents) *desktopAgentRuntime {
	if !catalog.BotAgents || catalog.AgentModels == nil || h.AutoWork == nil || !h.Cfg.LocalWorkspace || !h.Cfg.LocalDesktopAuth || h.Cfg.HostedWorkspace || nativeAgentDeliveryLock == nil || nativeAgentCopyPin == nil {
		return nil
	}
	profile := agentProfileLookup(guestwork.SessionProfile)
	probeTimeout := 3 * time.Second
	if catalog.AgentProfiles != nil {
		profile = catalog.AgentProfiles
	}
	if catalog.AgentProbeTimeout > 0 {
		probeTimeout = catalog.AgentProbeTimeout
	}
	if !hasAgentProfile(profile) {
		return nil // Empty production qualification is a closed gate, including HTTP.
	}
	runner := agentRunner{cfg: *catalog.AutoWork, wsArgs: h.AutoWork.AgentRunnerArgs}
	q := &agentLaunchQueue{log: h.Log, service: h.AutoWork, runner: runner,
		authority: agentAuthority{profile: profile},
		models: func(identity, helper string) (DesktopAgentModel, bool) {
			if h.bindings == nil || identity == "" || identity != h.bindings.autoIdentity() {
				return DesktopAgentModel{}, false
			}
			return catalog.AgentModels(identity, helper)
		}}
	return &desktopAgentRuntime{queue: q, router: h.botRouter, startupFenced: make(chan struct{}),
		probeTimeout: probeTimeout, retryDelays: [3]time.Duration{5 * time.Second, 15 * time.Second, 45 * time.Second}}
}

func (r *desktopAgentRuntime) probe(ctx context.Context) error {
	if err := r.queue.runner.checkProtocol(ctx, r.probeTimeout); err != nil {
		return err
	}
	r.queue.runner.quota = r.queue.runner.supportsQuota(ctx, r.probeTimeout)
	return ctx.Err()
}

func (r *desktopAgentRuntime) retryProbe(ctx context.Context) bool {
	for _, delay := range r.retryDelays {
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return false
		case <-timer.C:
		}
		if r.probe(ctx) == nil {
			return true
		}
	}
	if ctx.Err() == nil {
		slog.Warn("bot agents: protocol retries exhausted; P3 remains disabled")
	}
	return false
}

func (h *Hub) activateBotAgents(ctx context.Context, notify bool) error {
	// Do not seed quota pins for an identity being replaced by a model save.
	h.bindings.serial.Lock()
	defer h.bindings.serial.Unlock()
	r := h.botAgents
	if err := r.installScheduler(); err != nil {
		return err
	}
	return r.enable(ctx, h.bindings.autoIdentity, notify)
}

// The Hub can serve P2 while the probe retries, but its single dispatcher
// must not start until the selection of a scheduler is final.
func (h *Hub) runAutoWork(ctx context.Context) {
	r := h.botAgents
	if r != nil && r.probePending && r.retryProbe(ctx) {
		if err := h.activateBotAgents(ctx, true); err != nil && ctx.Err() == nil {
			slog.Warn("bot agents: activation failed; P3 remains disabled")
		}
	}
	if ctx.Err() != nil {
		return
	}
	if r != nil && h.Store.BotAgentsEnabled() {
		agentCtx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() { defer close(done); r.serve(agentCtx) }()
		defer func() { cancel(); <-done }()
	}
	h.AutoWork.Run(ctx)
}

func (r *desktopAgentRuntime) attach(bridge *autowork.BotBridge, deps *AgentDeps, database string) {
	q := r.queue
	q.authority.bridge = bridge
	enabled := q.log.Store.BotAgentsEnabled
	r.router.Agents = q.authority.messaging()
	r.router.Agents.Enabled = enabled
	host := agentCandidateHost{queue: q, opts: autowork.StoreMergeHostOptions{
		RuntimeHome: q.runner.cfg.RuntimeHome, LockDelivery: nativeAgentDeliveryLock, RunVerify: q.service.AgentVerificationRunner(database),
	}}
	host.opts.Artifacts, host.opts.BackupDir = host.artifacts, host.backupDir
	r.finish = host.finish
	r.merges = autowork.NewMergeQueue(agentMergeStore{log: q.log}, autowork.NewStoreMergeHost(bridge, host.opts))
	profile := botchat.AgentToolProfile{}
	for _, a := range guestwork.Agents {
		if _, ok := qualifiedAgentProfile(q.authority.profile, a.ID, a.Version); ok {
			profile = botchat.AgentToolProfile{HelperID: a.ID, Version: a.Version, Source: guestwork.SourceSous}
			break
		}
	}
	deps.AgentTools = agentTools{router: r.router, enabled: enabled, profile: profile, order: true,
		P3Dispatcher: botwork.NewP3Dispatcher(botwork.P3DispatcherOptions{Router: r.router, Enabled: enabled, Permissions: deps.BotPermissions})}
}

func (r *desktopAgentRuntime) installScheduler() error {
	q := r.queue
	return q.service.InstallAgentRuntime(autowork.AgentRuntime{
		FenceStartup: r.fenceStartup,
		StartupReady: func() { close(r.startupFenced) },
		ActiveLeases: func(w *store.Writer) ([]store.ResourceLease, error) {
			return activeAgentLeases(context.Background(), w)
		},
		Ready: func(ctx context.Context, w *store.Writer, legacy []autowork.LegacyOccupant, now time.Time) ([]autowork.AgentReady, error) {
			first, err := q.readyInitial(ctx, w, legacy, now)
			if err != nil || len(legacy) != 0 {
				return first, err
			}
			recovering, err := r.readyRecovery(ctx, w, now)
			if err != nil {
				return nil, err
			}
			continuing, err := r.readyQuota(ctx, w)
			return append(append(first, recovering...), continuing...), err
		},
		LegacyConflict: func(ctx context.Context, w *store.Writer, _ string) (bool, error) {
			// Until both schedulers have a pinned alias key at readiness, a
			// potentially live writer is exclusive across the two protocols.
			var active bool
			err := w.Tx().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM bot_agent_sessions a JOIN bot_agent_copies c ON c.id=a.copy_id
			 WHERE json_extract(a.record,'$.State') NOT IN ('stopped','ended','closed')
			 AND json_extract(c.record,'$.State') NOT IN ('retained','released','deleted'))`).Scan(&active)
			return active, err
		},
		Seal: r.sealQuotaContinuation,
		Run: func(ctx context.Context, claim autowork.AgentClaim) error {
			if claim.ResumingQuota {
				return r.runQuotaContinuation(ctx, claim)
			}
			return r.runInitial(ctx, claim)
		},
		QuotaReceipt: r.quotaReceipt,
		Anchors:      autowork.AgentAnchorHooks{SealLaunch: q.sealLaunch, StartupInterrupted: startupAgentInterruptions},
		Stop:         autowork.AgentStopHooks{Sessions: stopAgentSessions, Runtime: r.stops(), Settle: settleStoppedAgent},
		Recovery: autowork.AgentRecoveryScheduleHooks{Reserve: r.reserveRecovery, Authorize: r.authorizeRecovery,
			Bind: func(a autowork.RecoveryAdmission) autowork.AgentRecoveryDispatchHooks {
				return &agentRecovery{runtime: r, admission: a}
			}},
	})
}

func (r *desktopAgentRuntime) slots(identity string) []store.PoolBinding {
	q := r.queue
	var slots []store.PoolBinding
	seen := make(map[store.PoolBinding]bool)
	for _, a := range guestwork.Agents {
		if _, ok := qualifiedAgentProfile(q.authority.profile, a.ID, a.Version); !ok {
			continue
		}
		m, ok := q.models(identity, a.ID)
		if !ok || m.Model.Provider == nil {
			continue
		}
		p := m.PoolBinding()
		if p.SourceRef == "" || seen[p] {
			continue
		}
		seen[p] = true
		slots = append(slots, p)
	}
	return slots
}

func (r *desktopAgentRuntime) enable(ctx context.Context, identity func() string, notify bool) error {
	r.bindingIdentity = identity
	q := r.queue
	slots := r.slots(identity())
	_, err := q.log.Write(ctx, func(w *store.Writer) error {
		var pins []store.PoolBinding
		if err := w.EnableBotAgents(); err != nil {
			return err
		}
		for _, slot := range slots {
			p, err := q.service.QuotaPoolForBinding(w, slot, "Sous")
			if errors.Is(err, store.ErrBotConflict) {
				continue // Only the configuration writer advances an existing slot.
			}
			if err != nil {
				return err
			}
			pins = append(pins, p.Binding)
		}
		if notify {
			if err := notifyBotAgentTeams(ctx, w); err != nil {
				return err
			}
		}
		// Readers only see P3 after the writer commits and publishes the opt-in.
		q.mu.Lock()
		r.poolPins = pins
		q.mu.Unlock()
		return nil
	})
	return err
}

func notifyBotAgentTeams(ctx context.Context, w *store.Writer) error {
	rows, err := w.Tx().QueryContext(ctx, `SELECT id FROM bots WHERE kind='lead' AND archived_at=0 ORDER BY id`)
	if err != nil {
		return err
	}
	defer rows.Close()
	var bots []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return err
		}
		bots = append(bots, id)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, id := range bots {
		if _, err := w.Append(event.New(event.BotTeamChanged, event.ActorSystem, "", event.BotTeamChangedPayload{BotID: id, Reason: "state"})); err != nil {
			return err
		}
	}
	return nil
}

func (r *desktopAgentRuntime) sources() httpapi.BotAgentSources {
	team := agentTeamViews{runtime: r}
	return httpapi.BotAgentSources{Messages: r.router, Team: team, Quota: team, Warnings: agentDeliveryViews{},
		Conversations: team, Merge: agentDeliveryViews{}, Conflict: r}
}

func (r *desktopAgentRuntime) ResolveConflict(ctx context.Context, w *store.Writer, task string, rev int64) (int64, string, error) {
	return r.queue.authority.bridge.ResolveConflict(ctx, w, task, rev)
}

func (r *desktopAgentRuntime) serve(ctx context.Context) {
	defer r.closeQuotaWorkers(ctx)
	select {
	case <-ctx.Done():
		return
	case <-r.startupFenced:
	}
	stopWarnings := r.startScopeWarnings(ctx)
	defer stopWarnings()
	q := r.queue
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	recovered := make(map[string]bool)
	for {
		slots := r.slots(r.bindingIdentity())
		pins := make([]store.PoolBinding, 0, len(slots))
		for _, raw := range slots {
			if p, err := agentPoolBySource(ctx, q.log, raw); err == nil {
				pins = append(pins, p.Binding)
			}
		}
		q.mu.Lock()
		r.poolPins = pins
		q.mu.Unlock()
		if err := q.prepareQueued(ctx); err != nil && ctx.Err() == nil {
			slog.Warn("bot agents: cannot prepare queue", "err", err)
		}
		projects, err := r.mergeProjects(ctx)
		if err == nil {
			for _, id := range projects {
				if !recovered[id] {
					if err := r.merges.RecoverProject(ctx, id); err != nil {
						continue
					}
					recovered[id] = true
				}
				if _, err := r.merges.RunNext(ctx, id); err != nil && ctx.Err() == nil && !errors.Is(err, autowork.ErrQueueChanged) {
					slog.Warn("bot agents: delivery retained", "project", id)
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (r *desktopAgentRuntime) mergeProjects(ctx context.Context) ([]string, error) {
	rows, err := r.queue.log.Store.DB().QueryContext(ctx, `SELECT DISTINCT project_id FROM bot_merge_entries
	 WHERE state IN ('queued','reviewing','apply_intended') ORDER BY project_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}
