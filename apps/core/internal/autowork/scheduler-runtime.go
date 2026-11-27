package autowork

import (
	"context"
	"errors"
	"reflect"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

// AgentRuntime is the trusted host adapter for the single auto-work scheduler.
// Install only after attesting the runner protocol. Ready must check the exact
// helper/version/source capability profile, current authority and physical copy
// eligibility; a Guest assertion does not qualify a candidate. Writer hooks
// must not send frames, start runtimes, mutate files, or open another writer.
// A host metadata check must be read-only and bounded.
type AgentRuntime struct {
	FenceStartup   func(context.Context) error
	ActiveLeases   func(*store.Writer) ([]store.ResourceLease, error)
	Ready          func(context.Context, *store.Writer, []LegacyOccupant, time.Time) ([]AgentReady, error)
	LegacyConflict func(context.Context, *store.Writer, string) (bool, error)
	Seal           func(context.Context, *store.Writer, AgentClaim) error
	Run            func(context.Context, AgentClaim) error
	Anchors        AgentAnchorHooks
	Stop           AgentStopHooks
	Recovery       AgentRecoveryScheduleHooks
	// StartupReady optionally signals host maintenance once, after the startup
	// fence and anchor reconciliation commit and before dispatch. It runs outside
	// the writer on the scheduler goroutine and must return promptly.
	StartupReady func()
	// Optional until a host can attest same-session quiescence. No receipt
	// reader means the pool can cool but cannot release a quota-paused lease.
	QuotaReceipt func(context.Context, *store.Writer, string) (AgentQuotaQuiesceReceipt, error)
}

// LegacyOccupant identifies a P2 worker currently holding a project.
type LegacyOccupant struct{ TaskID, BotID, ProjectID string }

// AgentReady is a durable queue candidate, not a claim. For a quota resume,
// use the existing agent ID, owner epoch and pool pin, with InterruptionSeq 0.
// Ready must not filter on machine, bot, or pool capacity.
type AgentReady struct {
	Lease           store.ResourceLease
	EnqueueSeq      int64
	BotLimit        int
	InterruptionSeq int64
}

// AgentClaim is the host dispatch input. SealLaunch and Seal receive it in the
// claim transaction; Run receives it only after commit and an ownership check.
// Continuation names the exact existing session; it cannot authorize a new one.
// For ResumingQuota, Seal journals a prompt in this writer using the supplied
// QuotaContinueKey, which binds QuotaPauseSeq and the new lease. The committed
// intent is not evidence that the prompt ran.
// These values are for host code only, not for HTTP or the Guest wire.
type AgentClaim struct {
	Lease            store.ResourceLease
	ThrottleEpoch    int64
	Launch           *AgentInterruption
	Continuation     *store.AgentRef
	ResumingQuota    bool
	QuotaPauseSeq    int64
	QuotaContinueKey string
}

type StartupInterruption struct {
	TaskID, AgentID string
	Seq             int64 // first durable unresolved interruption, zero if missing
	// Idle: no anchor because the latest turn had already finished done when
	// the runtime was fenced. Nothing was interrupted; park it truthfully.
	Idle bool
}

type AgentAnchorHooks struct {
	// SealLaunch persists copy reservation, AgentRef (including HelperID,
	// AdapterVersion and the acquired lease's pool pin), and the pre-effect
	// interruption anchor in this order, using the supplied writer.
	SealLaunch func(context.Context, *store.Writer, AgentClaim) (AgentInterruption, error)
	// StartupInterrupted lists only verified process loss after FenceStartup;
	// a live quota-paused session does not appear in this list.
	StartupInterrupted func(context.Context, *store.Writer) ([]StartupInterruption, error)
}

type AgentStopHooks struct {
	Sessions func(context.Context, *store.Writer) ([]store.AgentRef, error)
	Runtime  AgentStopRuntime
	Settle   func(context.Context, *store.Writer, AgentStopTarget, AgentDrainEvidence) error
}

type AgentRecoveryScheduleHooks struct {
	Reserve   func(context.Context, *store.Writer, store.ResourceLease, int64) (AgentInterruption, store.CopyLease, error)
	Authorize func(context.Context, *store.Writer, RecoveryAdmission) (store.CopyLease, error)
	Bind      func(RecoveryAdmission) AgentRecoveryDispatchHooks
}

// InstallAgentRuntime installs all hooks or none. It may succeed once, before
// Run starts. It neither enables the store feature nor starts a dispatcher.
func (s *Service) InstallAgentRuntime(r AgentRuntime) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.runStarted || s.agents != nil {
		return errors.New("agent runtime can only be installed once before Run")
	}
	if r.Ready == nil || r.Seal == nil || r.Run == nil || r.Anchors.SealLaunch == nil ||
		r.Anchors.StartupInterrupted == nil || nilStopRuntime(r.Stop.Runtime) {
		return errors.New("incomplete agent runtime wiring")
	}
	h := &agentScheduleHooks{
		fenceStartup: r.FenceStartup, startupReady: r.StartupReady, activeLeases: r.ActiveLeases,
		legacyConflict: r.LegacyConflict, quotaReceipt: r.QuotaReceipt,
		ready: func(ctx context.Context, w *store.Writer, legacy []legacyOccupant, now time.Time) ([]agentReady, error) {
			var occupied []LegacyOccupant
			for _, l := range legacy {
				occupied = append(occupied, LegacyOccupant{TaskID: l.taskID, BotID: l.botID, ProjectID: l.projectID})
			}
			ready, err := r.Ready(ctx, w, occupied, now)
			out := make([]agentReady, 0, len(ready))
			for _, a := range ready {
				out = append(out, agentReady{lease: a.Lease, enqueueSeq: a.EnqueueSeq, botLimit: a.BotLimit, interruptionSeq: a.InterruptionSeq})
			}
			return out, err
		},
		seal: func(ctx context.Context, w *store.Writer, claim agentClaim) error {
			return r.Seal(ctx, w, claim.public())
		},
		run: func(ctx context.Context, claim agentClaim) error {
			return r.Run(ctx, claim.public())
		},
		anchors: agentAnchorHooks{
			sealLaunch: func(ctx context.Context, w *store.Writer, claim agentClaim) (AgentInterruption, error) {
				return r.Anchors.SealLaunch(ctx, w, claim.public())
			},
			startupInterrupted: func(ctx context.Context, w *store.Writer) ([]startupInterruption, error) {
				rows, err := r.Anchors.StartupInterrupted(ctx, w)
				out := make([]startupInterruption, 0, len(rows))
				for _, row := range rows {
					out = append(out, startupInterruption{TaskID: row.TaskID, AgentID: row.AgentID, Seq: row.Seq, Idle: row.Idle})
				}
				return out, err
			},
		},
		stop:     agentStopHooks{sessions: r.Stop.Sessions, runtime: r.Stop.Runtime, settle: r.Stop.Settle},
		recovery: recoveryScheduleHooks{reserve: r.Recovery.Reserve, authorize: r.Recovery.Authorize, bind: r.Recovery.Bind},
	}
	if !h.complete() {
		return errors.New("incomplete agent runtime wiring")
	}
	s.agents = h
	return nil
}

func nilStopRuntime(r AgentStopRuntime) bool {
	if r == nil {
		return true
	}
	v := reflect.ValueOf(r)
	switch v.Kind() {
	case reflect.Chan, reflect.Func, reflect.Map, reflect.Pointer, reflect.Slice:
		return v.IsNil()
	default:
		return false
	}
}

func (c agentClaim) public() AgentClaim {
	out := AgentClaim{Lease: c.lease, ThrottleEpoch: c.throttleEpoch, ResumingQuota: c.resumingQuota,
		QuotaPauseSeq: c.quotaPauseSeq, QuotaContinueKey: c.quotaContinueKey}
	if c.launch != nil {
		launch := *c.launch
		out.Launch = &launch
	}
	if c.continuation != nil {
		ref := *c.continuation
		out.Continuation = &ref
	}
	return out
}

// AgentRunnerArgs uses the existing workstation runtime and network settings.
// The host must still attest the runner protocol before installing AgentRuntime.
func (s *Service) AgentRunnerArgs(ctx context.Context) ([]string, error) {
	return s.wsArgs(ctx)
}

// AgentHelperSource reads the current helper source from the caller's writer.
// It does not return credentials or qualify the helper/version/source profile.
func (s *Service) AgentHelperSource(ctx context.Context, w *store.Writer, helperID string) (string, error) {
	if !guestwork.Helper(helperID) {
		return "", store.ErrNotFound
	}
	settings, err := botSettings(ctx, w)
	if err != nil {
		return "", err
	}
	return s.sourceFor(settings, helperID), nil
}
