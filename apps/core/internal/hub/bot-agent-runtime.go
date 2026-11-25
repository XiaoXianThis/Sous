package hub

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/autowork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/localrun"
	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

type desktopAgentRuntime struct {
	queue           *agentLaunchQueue
	router          *botchat.Router
	merges          *autowork.MergeQueue
	startupFenced   chan struct{}
	probeTimeout    time.Duration
	retryDelays     [3]time.Duration
	probePending    bool
	bindingIdentity func() string
	poolPins        []store.PoolBinding // guarded by queue.mu

	mu      sync.Mutex
	workers map[string]*agentWorker
	finish  func(context.Context, autowork.AgentClaim, store.AgentRef, agentQueuedWork, *agentRunnerProcess, agentFinalResult) error
}

var errAgentWireLost = errors.New("agent transport failed before a terminal turn observation")

type agentWorker struct {
	proc  *agentRunnerProcess
	actor *agentSession
	done  chan struct{}
	err   error // published by closing done

	claim autowork.AgentClaim        // protected by runtime.mu; relay accounting follows the current lease
	work  agentQueuedWork            // fixed at registration
	pause localrun.AgentQuotaReceipt // protected by runtime.mu
}

func (r *desktopAgentRuntime) stops() agentStopRuntime {
	return agentStopRuntime{log: r.queue.log, runner: r.queue.runner, find: r.find}
}

func (r *desktopAgentRuntime) find(t autowork.AgentStopTarget) (*agentRunnerProcess, *agentSession) {
	r.mu.Lock()
	w := r.workers[t.Agent.ID]
	r.mu.Unlock()
	if w == nil {
		return nil, nil
	}
	w.actor.mu.Lock()
	defer w.actor.mu.Unlock()
	a := w.actor.ref
	if a.RuntimeEpoch != t.Agent.RuntimeEpoch || a.SessionIncarnation != t.Agent.SessionIncarnation || a.CopyID != t.Agent.CopyID ||
		a.ACPSessionID != t.Agent.ACPSessionID || (t.Lease.ID != "" && t.Lease.ID != w.actor.leaseID) {
		return nil, nil
	}
	return w.proc, w.actor
}

func (r *desktopAgentRuntime) register(ctx context.Context, proc *agentRunnerProcess, actor *agentSession,
	claim autowork.AgentClaim, model DesktopAgentModel, work agentQueuedWork) (*agentWorker, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.workers == nil {
		r.workers = make(map[string]*agentWorker)
	}
	if r.workers[actor.ref.ID] != nil {
		return nil, store.ErrBotConflict
	}
	w := &agentWorker{proc: proc, actor: actor, done: make(chan struct{}), claim: claim, work: work}
	r.workers[actor.ref.ID] = w
	// A quota-paused runner survives the end of its dispatch. The owning
	// dispatch closes ordinary runners; Hub shutdown closes parked ones.
	wireCtx := ctx
	if proc.quota != nil {
		wireCtx = context.WithoutCancel(ctx)
	}
	go func() {
		w.err = actor.serve(wireCtx, model.Model, func(ctx context.Context, id string, e *provider.UpstreamError) error {
			r.mu.Lock()
			current := w.claim
			r.mu.Unlock()
			return r.queue.service.ObserveAgentThrottle(ctx, current, id, e)
		})
		close(w.done)
	}()
	return w, nil
}

func (r *desktopAgentRuntime) unregister(w *agentWorker) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.workers[w.actor.ref.ID] == w {
		delete(r.workers, w.actor.ref.ID)
	}
}

func (w *agentWorker) prompt(ctx context.Context, intent store.PromptIntent, fresh bool, text string) (agentWireOutcome, error) {
	a, err := w.actor.beginPrompt(ctx, intent, fresh, text)
	if err != nil {
		return agentWireOutcome{}, err
	}
	if a == nil {
		return agentWireOutcome{}, store.ErrBotConflict // Existing intent is not a new send.
	}
	select {
	case out := <-a.done:
		return out, nil
	case <-w.done:
		select {
		case out := <-a.done:
			return out, nil // The ordered observer can commit just before EOF.
		default:
			return agentWireOutcome{}, errors.Join(errAgentWireLost, w.err)
		}
	case <-ctx.Done():
		return agentWireOutcome{}, ctx.Err()
	}
}

func closeAgentProcess(ctx context.Context, p *agentRunnerProcess) {
	if p == nil {
		return
	}
	p.peer.Close()
	wait, cancel := context.WithTimeout(context.WithoutCancel(ctx), 35*time.Second)
	defer cancel()
	_ = p.wait(wait) // Closing and waiting still do not release a lease.
}

func (r *desktopAgentRuntime) runInitial(ctx context.Context, claim autowork.AgentClaim) error {
	p, err := r.queue.takePrepared(claim)
	if err != nil {
		return err
	}
	startup, cancel := context.WithTimeout(ctx, 2*time.Minute)
	proc, actor, err := r.queue.runner.openInitialAgent(startup, r.router, r.queue.authority, claim, p.plan, p.model, p.work.verify)
	cancel()
	parked := false
	defer func() {
		if !parked {
			closeAgentProcess(ctx, proc)
		}
	}()
	settleLoss := func(ref store.AgentRef) error {
		// Broken transports are not VM proof. Close the runner and independently
		// ask B for a fence using the original owner and retained copy pin.
		settle, cancel := context.WithTimeout(ctx, 35*time.Second)
		defer cancel()
		proc.peer.Close()
		_ = proc.wait(settle)
		target := autowork.AgentStopTarget{Agent: ref, Lease: claim.Lease}
		proof, err := r.stops().DrainAgent(settle, target)
		if err != nil {
			return r.blockUnprovenAgentFence(ctx, target, err)
		}
		return r.noteAgentInterruption(settle, target, proof)
	}
	if err != nil {
		if proc != nil && ctx.Err() == nil {
			return errors.Join(err, settleLoss(claim.Launch.Ref))
		}
		return err
	}
	w, err := r.register(ctx, proc, actor, claim, p.model, p.work)
	if err != nil {
		return err
	}
	defer func() {
		if !parked {
			r.unregister(w)
		}
	}()
	prepared, fresh, err := r.router.PrepareAgentLaunchPrompt(ctx, actor.mcp.Binding, p.work.brief)
	if err != nil {
		return err
	}
	err = r.runPrepared(ctx, claim, w, p.work, prepared.Intent, fresh, prepared.Text)
	if errors.Is(err, errAgentQuotaParked) {
		parked = true
		return nil
	}
	if errors.Is(err, errAgentWireLost) && ctx.Err() == nil {
		return errors.Join(err, settleLoss(actor.ref))
	}
	return r.blockUnprovenAgentFence(ctx, autowork.AgentStopTarget{Agent: actor.ref, Lease: claim.Lease}, err)
}

func (r *desktopAgentRuntime) runPrepared(ctx context.Context, claim autowork.AgentClaim, w *agentWorker, work agentQueuedWork,
	intent store.PromptIntent, fresh bool, text string) error {
	out, err := w.prompt(ctx, intent, fresh, text)
	if err != nil {
		return err
	}
	if out.upstream != nil {
		if w.proc.quota != nil {
			return r.pauseQuota(ctx, w, claim, out)
		}
		// A legacy host only cools the pool. The idle ACP stream is not a
		// quiescence receipt, so it still holds the exact execution lease.
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-w.done:
			return w.err
		}
	}
	if out.output.Outcome != guestwork.TurnNormalEnd || out.output.StopReason != "end_turn" || out.output.Evidence != "acp_response" {
		return errors.New("agent turn completion was not verified")
	}
	ref := w.actor.ref
	if out.modelOK {
		if err := r.queue.service.RecordAgentQuotaSuccess(ctx, ref, claim, intent.Key); err != nil {
			return err
		}
	}
	finalize, end := context.WithTimeout(ctx, 2*time.Minute)
	defer end()
	if _, err := w.actor.sendControl(finalize, "stop", nil); err != nil {
		return err
	}
	final, err := readAgentFinalResult(finalize, r.stops(), w.proc, autowork.AgentStopTarget{Agent: ref, Lease: claim.Lease})
	if err != nil {
		return err
	}
	final.result.Summary = out.output.Summary
	if final.result.Changes == 0 {
		return finishAgentWithoutChanges(finalize, r.queue.log, r.queue.service, claim, ref, final)
	}
	if r.finish == nil {
		return errors.New("agent delivery host is not installed")
	}
	return r.finish(finalize, claim, ref, work, w.proc, final)
}
