package hub

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/autowork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/eventlog"
	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/ids"
	"github.com/XiaoXianThis/Sous/apps/core/internal/localrun"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

const desktopAgentBotLimit = 10

type agentQueuedWork struct {
	id, bot, project, delegation, helper, identity, title, verify, brief, reviewTask, kind string
	enqueueSeq                                                                             int64
}

type agentPreparedLaunch struct {
	work     agentQueuedWork
	plan     agentLaunchPlan
	model    DesktopAgentModel
	headFile string // trusted preflight location; empty for plain directories
}

// The scheduler owns capacity and admission. Hub prepares only host-observed
// inputs: a scoped job, an exact slot, and a copy pin obtained outside the
// claim writer. A cached plan is never authorization to start.
type agentLaunchQueue struct {
	log       *eventlog.Log
	service   *autowork.Service
	authority agentAuthority
	runner    agentRunner
	models    func(string, string) (DesktopAgentModel, bool)
	mu        sync.RWMutex
	prepared  map[string]agentPreparedLaunch
}

func (q *agentLaunchQueue) markAgentWork(w *store.Writer, task, helper string) (bool, error) {
	if !q.log.Store.BotAgentsEnabled() {
		return false, nil
	}
	a, ok := guestwork.AgentByID(helper)
	if !ok {
		return false, nil // The legacy lite helper is P2 only.
	}
	if _, ok := qualifiedAgentProfile(q.authority.profile, helper, a.Version); !ok {
		return false, nil
	}
	source, err := q.service.AgentHelperSource(context.Background(), w, helper)
	if err != nil || source != guestwork.SourceSous {
		return false, err
	}
	return true, w.MarkBotAgentWork(task)
}

func readAgentWorkBrief(ctx context.Context, tx *sql.Tx, taskID string) (j agentQueuedWork, err error) {
	var goal, acceptance string
	err = tx.QueryRowContext(ctx, `SELECT a.id,a.bot_id,a.project_id,a.delegation_id,a.helper,a.model,a.title,a.verify,a.goal,a.acceptance, a.first_seq,a.review_task_id,a.kind
	 FROM auto_work a WHERE a.id=? AND a.execution_protocol=?`, taskID, store.BotAgentWorkProtocol).
		Scan(&j.id, &j.bot, &j.project, &j.delegation, &j.helper, &j.identity, &j.title, &j.verify, &goal, &acceptance, &j.enqueueSeq, &j.reviewTask, &j.kind)
	if err == nil {
		j.brief = "任务：" + j.title + "\n\n" + goal
		if acceptance != "" {
			j.brief += "\n\n验收要求：\n" + acceptance
		}
	}
	return
}

func (q *agentLaunchQueue) loadPrepared(ctx context.Context, taskID string) (out agentPreparedLaunch, err error) {
	var dir autowork.AgentJobAuthority
	var source string
	var ok bool
	_, err = q.log.Write(ctx, func(w *store.Writer) error {
		out.work, err = readAgentWorkBrief(ctx, w.Tx(), taskID)
		if err != nil {
			return err
		}
		dir, err = q.authority.bridge.AuthorizeAgentJob(ctx, w, taskID, autowork.AgentJobLaunch)
		if err != nil {
			return err
		}
		if dir.Agent.ID != "" {
			return store.ErrBotConflict
		}
		source, err = q.service.AgentHelperSource(ctx, w, out.work.helper)
		return err
	})
	if err != nil {
		return out, err
	}
	j := out.work
	a, known := guestwork.AgentByID(j.helper)
	if _, ok := qualifiedAgentProfile(q.authority.profile, j.helper, a.Version); !known || !ok || source != guestwork.SourceSous {
		return out, q.blockUnlaunched(ctx, j.id, "binding_changed")
	}
	out.model, ok = q.models(j.identity, j.helper)
	if !ok || out.model.Model.Provider == nil || out.model.Model.Identity != j.identity {
		return out, q.blockUnlaunched(ctx, j.id, "binding_changed")
	}
	pool, err := agentPoolBySource(ctx, q.log, out.model.PoolBinding())
	if errors.Is(err, store.ErrBotConflict) || errors.Is(err, store.ErrNotFound) {
		return out, q.blockUnlaunched(ctx, j.id, "binding_changed")
	}
	if err != nil {
		return out, err
	}
	// The v1 policy authorizes writable copies only for live OpExecute
	// delegations (checked above). Task prose and paths cannot choose a mode.
	pin, _, err := nativeAgentCopyPin(ctx, localrun.AgentCopySpec{Home: q.runner.cfg.RuntimeHome,
		Project: j.project, Agent: ids.New(), Source: dir.Directory, SourceIdentity: dir.Identity}, true)
	if errors.Is(err, localrun.ErrAgentDetachedHead) || err == nil && pin.TargetRef == localrun.AgentCopyDetachedTarget {
		return out, q.blockUnlaunched(ctx, j.id, "detached_head")
	}
	if err != nil {
		return out, err
	}
	if pin.TargetRef != "" {
		out.headFile, err = nativeAgentHeadFile(ctx, pin.Source)
		if err != nil {
			return out, err
		}
	}
	var input autowork.ReviewInput
	if j.reviewTask != "" {
		input, err = autowork.ReadReviewInput(ctx, q.log.Store.DB(), j.project, j.reviewTask)
		if err == nil && input.Epoch != dir.Epoch {
			err = autowork.ErrReviewInputUnavailable
		}
		if err == nil {
			pin, err = q.service.PrepareReviewInput(ctx, input, pin)
		}
		if errors.Is(err, autowork.ErrReviewInputUnavailable) {
			return out, q.blockUnlaunched(ctx, j.id, store.BlockedWorkReviewInput)
		}
		if err != nil {
			return out, err
		}
	} else {
		input, err = autowork.ReadConflictInput(ctx, q.log.Store.DB(), j.id)
		if err == nil && input.Epoch != dir.Epoch {
			err = autowork.ErrReviewInputUnavailable
		}
		if err == nil {
			pin, err = q.service.PrepareConflictInput(ctx, input, pin)
		}
		if errors.Is(err, autowork.ErrReviewInputUnavailable) {
			return out, q.blockUnlaunched(ctx, j.id, store.BlockedWorkReviewInput)
		}
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return out, err
		}
	}
	out.plan = agentLaunchPlan{ReviewInput: input, TaskID: j.id, BotID: j.bot, ProjectID: j.project, DelegationID: j.delegation,
		HelperID: j.helper, Version: a.Version, DirectoryEpoch: dir.Epoch, Pool: pool.Binding, Copy: pin}
	return out, nil
}

var errAgentPreflightBlocked = errors.New("agent preflight has been blocked")

func (q *agentLaunchQueue) blockUnlaunched(ctx context.Context, task, reason string) error {
	_, err := q.log.Write(ctx, func(w *store.Writer) error {
		return q.service.BlockUnlaunchedAgentWork(ctx, w, task, reason)
	})
	if err != nil {
		return err
	}
	return errAgentPreflightBlocked // No prepared candidate from this observation.
}

func (q *agentLaunchQueue) launchPlan(task string) (agentPreparedLaunch, bool) {
	q.mu.RLock()
	defer q.mu.RUnlock()
	p, ok := q.prepared[task]
	return p, ok
}

func (q *agentLaunchQueue) recheckPlan(ctx context.Context, w *store.Writer, v agentPreparedLaunch) error {
	p := v.plan
	j, err := readAgentWorkBrief(ctx, w.Tx(), p.TaskID)
	if err != nil {
		return err
	}
	if j != v.work {
		return store.ErrBotConflict
	}
	if p.ReviewInput.TaskID != "" {
		if err := p.ReviewInput.Check(ctx, w); err != nil {
			return err
		}
	}
	dir, err := q.authority.bridge.AuthorizeAgentJob(ctx, w, p.TaskID, autowork.AgentJobLaunch)
	if err != nil {
		return err
	}
	if dir.Agent.ID != "" || dir.Directory != p.Copy.Source || dir.Identity != p.Copy.SourceIdentity || dir.Epoch != p.DirectoryEpoch || !dir.ExpiresAt.After(time.Now()) {
		return botchat.ErrDenied
	}
	source, err := q.service.AgentHelperSource(ctx, w, p.HelperID)
	if err != nil {
		return err
	}
	if _, ok := qualifiedAgentProfile(q.authority.profile, p.HelperID, p.Version); !ok || source != guestwork.SourceSous {
		return botchat.ErrDenied
	}
	pool, err := w.QuotaPool(p.Pool.PoolID)
	if err != nil {
		return err
	}
	if pool.Binding != p.Pool || !matchesDesktopPool(v.model, p.Pool) {
		return store.ErrBotConflict
	}
	return nil
}

func (q *agentLaunchQueue) sealLaunch(ctx context.Context, w *store.Writer, claim autowork.AgentClaim) (autowork.AgentInterruption, error) {
	prepared, ok := q.launchPlan(claim.Lease.TaskID)
	if !ok {
		return autowork.AgentInterruption{}, store.ErrBotConflict
	}
	if err := q.recheckPlan(ctx, w, prepared); err != nil {
		return autowork.AgentInterruption{}, err
	}
	i, err := sealAgentLaunch(ctx, w, claim, prepared.plan)
	if err != nil {
		return autowork.AgentInterruption{}, err
	}
	return i, q.service.MarkAgentRunning(ctx, w, claim, i.Seq)
}

func (q *agentLaunchQueue) prepareQueued(ctx context.Context) error {
	rows, err := q.log.Store.DB().QueryContext(ctx, `SELECT a.id FROM auto_work a WHERE a.execution_protocol=? AND a.state=?
	 AND NOT EXISTS(SELECT 1 FROM bot_agent_sessions s WHERE s.task_id=a.id) ORDER BY a.first_seq,a.id`, store.BotAgentWorkProtocol, autowork.StateQueued)
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return err
		}
		if _, present := q.launchPlan(id); present {
			continue
		}
		check, cancel := context.WithTimeout(ctx, 8*time.Second)
		prepared, err := q.loadPrepared(check, id)
		cancel()
		if err != nil {
			continue // Unqualified/uncertain work cannot enter the ready snapshot.
		}
		_, err = q.log.Write(ctx, func(w *store.Writer) error {
			if err := q.recheckPlan(ctx, w, prepared); err != nil {
				return err
			}
			q.mu.Lock()
			defer q.mu.Unlock()
			if q.prepared == nil {
				q.prepared = make(map[string]agentPreparedLaunch)
			}
			q.prepared[id] = prepared
			return nil
		})
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			continue
		}
		// The assignment event can wake dispatch before this plan exists.
		// Caching it appends no event, so wake dispatch again after preflight.
		q.service.WakePreparedAgentWork()
	}
	return nil
}

func (q *agentLaunchQueue) readyInitial(ctx context.Context, w *store.Writer, legacy []autowork.LegacyOccupant, _ time.Time) ([]autowork.AgentReady, error) {
	q.mu.RLock()
	plans := make([]agentPreparedLaunch, 0, len(q.prepared))
	for _, p := range q.prepared {
		plans = append(plans, p)
	}
	q.mu.RUnlock()
	out := make([]autowork.AgentReady, 0, len(plans))
	for _, p := range plans {
		if err := q.recheckPlan(ctx, w, p); err != nil {
			if errors.Is(err, autowork.ErrReviewInputUnavailable) {
				if err := q.service.BlockUnlaunchedAgentWork(ctx, w, p.work.id, store.BlockedWorkReviewInput); err != nil {
					return nil, err
				}
				continue
			}
			if errors.Is(err, botchat.ErrDenied) || errors.Is(err, store.ErrBotConflict) || errors.Is(err, store.ErrNotFound) || errors.Is(err, sql.ErrNoRows) {
				continue
			}
			return nil, err
		}
		// Do not overlap a P2 writer on a potentially aliased directory.
		// Admission needs separate trusted physical pins before relaxing this.
		if len(legacy) != 0 {
			continue
		}
		var conflict bool
		err := w.Tx().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM bot_agent_copies WHERE physical_key=?
	 AND json_extract(record,'$.State') NOT IN ('retained','released','deleted')
	 AND json_extract(record,'$.Mode')<>'shared_ro' AND (json_extract(record,'$.Mode')='serial_rw' OR ?='serial_rw'))`, p.plan.Copy.PhysicalKey, p.plan.Copy.Mode).Scan(&conflict)
		if err != nil {
			return nil, err
		}
		if conflict {
			continue
		}
		// The cached pin may have been waiting for a slot. Re-observe HEAD
		// in the admission writer before a lease or start intent can exist.
		if p.headFile != "" {
			if err := nativeAgentCheckHead(ctx, p.plan.Copy.Source, p.headFile); err != nil {
				if errors.Is(err, localrun.ErrAgentDetachedHead) {
					if err := q.service.BlockUnlaunchedAgentWork(ctx, w, p.work.id, "detached_head"); err != nil {
						return nil, err
					}
				}
				// A blocked or uncertain observation invalidates this cached pin.
				q.mu.Lock()
				delete(q.prepared, p.work.id)
				q.mu.Unlock()
				continue
			}
		}
		out = append(out, autowork.AgentReady{EnqueueSeq: p.work.enqueueSeq, BotLimit: desktopAgentBotLimit,
			Lease: store.ResourceLease{Kind: store.WorkExecution, TaskID: p.work.id, BotID: p.work.bot, ProjectID: p.work.project,
				Pool: p.plan.Pool, RuntimeEpoch: 1, Priority: store.WorkNormal}})
	}
	return out, nil
}

func (q *agentLaunchQueue) takePrepared(claim autowork.AgentClaim) (agentPreparedLaunch, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	plan, ok := q.prepared[claim.Lease.TaskID]
	if !ok || claim.Launch == nil || claim.Launch.Ref.ID != plan.plan.Copy.Agent || claim.Launch.Ref.Pool != plan.plan.Pool {
		return agentPreparedLaunch{}, store.ErrBotConflict
	}
	delete(q.prepared, claim.Lease.TaskID)
	return plan, nil
}
