package autowork

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/eventlog"
	"github.com/XiaoXianThis/Sous/apps/core/internal/localrun"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

func TestScheduledPreSessionRecoveryUsesSealedFirstLaunch(t *testing.T) {
	ctx := t.Context()
	f := newBotWorkFixture(t)
	delegated, err := f.delegate(f.args, f.turn)
	if err != nil {
		t.Fatal(err)
	}
	ref := store.AgentRef{ID: "presessionagent", TaskID: delegated.TaskID, BotID: f.turn.Policy.BotID, ProjectID: f.turn.Policy.ProjectID,
		DelegationID: delegated.DelegationID, ConversationID: "pre-session-child", HelperID: f.args.Helper, AdapterVersion: "adapter-v1",
		CopyID: "pre-session-copy", RuntimeEpoch: 1, State: "starting"}
	source, err := filepath.EvalSymlinks(f.dir)
	if err != nil {
		t.Fatal(err)
	}
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	identity, err := localrun.IdentifySource(source)
	if err != nil {
		t.Fatal(err)
	}
	spec := localrun.AgentCopySpec{Home: home, Project: ref.ProjectID, Agent: ref.ID, Source: source, SourceIdentity: identity, Mode: localrun.AgentCopyPlainWrite}
	pin, err := localrun.ResolveAgentCopyPin(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	spec.PhysicalKey = pin.PhysicalKey
	copy := store.CopyLease{ID: ref.CopyID, AgentID: ref.ID, TaskID: ref.TaskID, ProjectID: ref.ProjectID, PhysicalKey: pin.PhysicalKey,
		DirectoryEpoch: "epoch", Mode: store.CopySerialRW, State: "reserved", RuntimeEpoch: ref.RuntimeEpoch, CandidateRev: 1}
	f.write(func(w *store.Writer) error {
		if err := w.EnableBotAgents(); err != nil {
			return err
		}
		if err := w.MarkBotAgentWork(ref.TaskID); err != nil {
			return err
		}
		pool, err := quotaPoolForBinding(w, store.PoolBinding{Source: store.PoolAccount, SourceRef: "launch-account", BindingRevision: 1}, "Fixture account")
		if err != nil {
			return err
		}
		ref.Pool = pool.Binding
		const thread = "pre-session-thread"
		if _, err := w.Append(event.New(event.ThreadCreated, event.ActorSystem, thread, event.ThreadCreatedPayload{Kind: event.KindBotAgent, ProjectID: ref.ProjectID})); err != nil {
			return err
		}
		_, err = w.Append(event.New(event.BotConversationPut, event.ActorSystem, thread, event.BotConversationPutPayload{
			ConversationID: ref.ConversationID, BotID: ref.BotID, Kind: "agent", ParentID: f.turn.ConversationID,
			SubjectID: ref.TaskID, Members: []string{"user", "bot:" + ref.BotID, "agent:" + ref.ID}}))
		return err
	})
	candidate := agentReady{lease: store.ResourceLease{Kind: store.WorkExecution, TaskID: ref.TaskID, BotID: ref.BotID, ProjectID: ref.ProjectID,
		Pool: ref.Pool, RuntimeEpoch: ref.RuntimeEpoch}, enqueueSeq: 1, botLimit: 1}
	queue := func(context.Context, *store.Writer, []legacyOccupant, time.Time) ([]agentReady, error) {
		return []agentReady{candidate}, nil
	}
	active := func(*store.Writer) ([]store.ResourceLease, error) { return nil, nil } // claimWork checks the sole machine slot
	f.s.agents = &agentScheduleHooks{ready: queue, activeLeases: active, anchors: agentAnchorHooks{
		sealLaunch: func(_ context.Context, w *store.Writer, claim agentClaim) (AgentInterruption, error) {
			if claim.lease.AgentID != "" || claim.interruptionSeq != 0 {
				return AgentInterruption{}, store.ErrBotConflict
			}
			if err := w.PutCopyLease(copy, 0); err != nil {
				return AgentInterruption{}, err
			}
			if err := w.PutAgent(ref, 0); err != nil {
				return AgentInterruption{}, err
			}
			a, err := w.Agent(ref.ID)
			if err != nil {
				return AgentInterruption{}, err
			}
			seq, err := w.SealAgentLaunch(a.ID, a.RuntimeEpoch)
			return AgentInterruption{Ref: a, Seq: seq}, err
		},
	}}
	first, err := f.s.claimWork(ctx, func() {}, 1)
	if err != nil || first.agent.launch == nil || first.agent.recovery != nil {
		t.Fatalf("initial claim: %+v %v", first.agent, err)
	}
	anchor := *first.agent.launch
	stored, err := f.st.Agent(ctx, ref.ID)
	if err != nil || stored != anchor.Ref || stored.State != "starting" || stored.ACPSessionID != "" || stored.SessionIncarnation != 0 {
		t.Fatalf("initial seal: %+v %v", stored, err)
	}
	if _, err := f.st.LatestCheckpoint(ctx, ref.CopyID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("seal unexpectedly checkpointed the copy: %v", err)
	}
	if _, err := f.st.AgentResume(ctx, ref.ID, anchor.Seq); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("seal consumed the automatic attempt: %v", err)
	}
	copy, err = f.st.CopyLease(ctx, ref.CopyID)
	if err != nil || copy.State != "reserved" {
		t.Fatalf("seal did not leave a reserved copy: %+v %v", copy, err)
	}

	// Crash before calling runAgentClaim. There was no mount or process; the
	// restart's host fixture can prove exit without inventing a checkpoint.
	restarted := New(eventlog.New(f.st, event.NewBus()), f.s.cfg)
	if _, err := restarted.log.Write(ctx, func(w *store.Writer) error {
		return w.ReleaseResourceLease(store.LeaseRelease{LeaseID: first.agent.lease.ID, RuntimeEpoch: ref.RuntimeEpoch,
			Kind: "exited", EvidenceID: "no-dispatch-before-crash"})
	}); err != nil {
		t.Fatal(err)
	}
	candidate.lease.AgentID, candidate.lease.RuntimeEpoch = ref.ID, ref.RuntimeEpoch+1
	candidate.enqueueSeq, candidate.interruptionSeq = anchor.Seq, anchor.Seq
	guest := &preSessionRecoveryGuest{t: t, log: restarted.log, spec: spec, copy: &copy}
	restarted.agents = &agentScheduleHooks{ready: queue, activeLeases: active, anchors: agentAnchorHooks{
		startupInterrupted: func(context.Context, *store.Writer) ([]startupInterruption, error) {
			return []startupInterruption{{TaskID: ref.TaskID, AgentID: ref.ID, Seq: anchor.Seq}}, nil
		},
	}, recovery: recoveryScheduleHooks{
		reserve: func(_ context.Context, w *store.Writer, l store.ResourceLease, seq int64) (AgentInterruption, store.CopyLease, error) {
			live, err := w.Agent(ref.ID)
			if err != nil {
				return AgentInterruption{}, store.CopyLease{}, err
			}
			if live.State != "interrupted" || seq != anchor.Seq {
				return AgentInterruption{}, store.CopyLease{}, store.ErrBotConflict
			}
			copy.RuntimeEpoch = l.RuntimeEpoch
			if err := w.PutCopyLease(copy, copy.Version); err != nil {
				return AgentInterruption{}, store.CopyLease{}, err
			}
			live.RuntimeEpoch, live.State = l.RuntimeEpoch, "recovering"
			if err := w.PutAgent(live, live.Version); err != nil {
				return AgentInterruption{}, store.CopyLease{}, err
			}
			live, err = w.Agent(ref.ID)
			return AgentInterruption{Ref: live, Seq: seq}, copy, err
		},
		authorize: func(context.Context, *store.Writer, RecoveryAdmission) (store.CopyLease, error) { return copy, nil },
		bind:      func(RecoveryAdmission) AgentRecoveryDispatchHooks { return guest },
	}}
	if err := restarted.reconcileStartupAnchors(ctx); err != nil {
		t.Fatal(err)
	}
	next, err := restarted.claimWork(ctx, func() {}, 1)
	if err != nil || next.agent.recovery == nil || next.agent.launch != nil || next.agent.lease.ID == first.agent.lease.ID ||
		next.agent.lease.RuntimeEpoch != ref.RuntimeEpoch+1 || next.agent.recovery.Interruption.Seq != anchor.Seq {
		t.Fatalf("restart claim: %+v %v", next.agent, err)
	}
	copy, err = f.st.CopyLease(ctx, ref.CopyID)
	if err != nil {
		t.Fatal(err)
	}
	if err := restarted.runAgentClaim(ctx, next.agent); err != nil {
		t.Fatal(err)
	}
	if err := restarted.runAgentRecovery(ctx, next.agent); err != nil {
		t.Fatal(err)
	}
	in, err := f.st.AgentResume(ctx, ref.ID, anchor.Seq)
	if err != nil || in.State != string(RecoveryDone) || in.Strategy != string(RecoveryBrief) || in.CreatedEpoch != next.agent.lease.RuntimeEpoch ||
		in.SessionIncarnation != 0 || guest.inspect != 1 || guest.opens != 1 || guest.prompts != 1 {
		t.Fatalf("resume=%+v inspect/open/prompt=%d/%d/%d err=%v", in, guest.inspect, guest.opens, guest.prompts, err)
	}
	ready, err := f.st.Agent(ctx, ref.ID)
	if err != nil || ready.State != "ready" || ready.ACPSessionID != "first-ready-acp" || ready.SessionIncarnation != 1 {
		t.Fatalf("first ready was not persisted: %+v %v", ready, err)
	}
	if _, err := restarted.log.Write(ctx, func(w *store.Writer) error {
		bad := ready
		bad.ACPSessionID, bad.SessionIncarnation, bad.State = "", 0, "blocked"
		return w.PutAgent(bad, ready.Version)
	}); !errors.Is(err, store.ErrBotConflict) {
		t.Fatalf("cleared the ACP identity after ready: %v", err)
	}
	evs, err := f.st.AuditEventsSince(ctx, anchor.Seq, 100)
	if err != nil {
		t.Fatal(err)
	}
	var attempts, prompts int
	for _, ev := range evs {
		switch ev.Type {
		case event.BotAgentResumeBegun:
			attempts++
		case event.BotAgentPromptBegun:
			prompts++
		}
	}
	if attempts != 1 || prompts != 1 {
		t.Fatalf("durable attempts=%d prompts=%d", attempts, prompts)
	}
}

type preSessionRecoveryGuest struct {
	AgentRecoveryHooks      // Unexpected reconciliation or session-loss annotation fails the test.
	t                       *testing.T
	log                     *eventlog.Log
	spec                    localrun.AgentCopySpec
	copy                    *store.CopyLease
	inspect, opens, prompts int
}

func (g *preSessionRecoveryGuest) InspectRecovery(ctx context.Context, i AgentInterruption) (RecoverySnapshot, error) {
	g.inspect++
	// Host-only staging and verification of a real private copy. No VM mount
	// or Guest process is started by the fixture.
	staged, err := localrun.PrepareAgentCopy(ctx, g.spec)
	if err != nil {
		g.t.Fatalf("stage the reserved copy: %v", err)
	}
	verified, err := staged.Checkpoint(ctx)
	if err != nil {
		g.t.Fatalf("verify the staged copy: %v", err)
	}
	g.copy.BaseManifestDigest = staged.Baseline().ManifestDigest
	g.copy.State = "ready"
	point := store.Checkpoint{CopyID: i.Ref.CopyID, RuntimeEpoch: i.Ref.RuntimeEpoch, CandidateRev: g.copy.CandidateRev,
		ManifestDigest: verified.ManifestDigest, Paths: verified.Paths, ObservedAt: time.Now().UnixMilli()}
	if _, err := g.log.Write(ctx, func(w *store.Writer) error {
		if err := w.PutCopyLease(*g.copy, g.copy.Version); err != nil {
			return err
		}
		_, err := w.RecordCheckpoint(point)
		return err
	}); err != nil {
		g.t.Fatal(err)
	}
	point, err = g.log.Store.LatestCheckpoint(ctx, g.copy.ID)
	return RecoverySnapshot{Process: RecoveryDrained, Checkpoint: point, Task: "Fix the spelling"}, err
}

func (g *preSessionRecoveryGuest) OpenRecoverySession(ctx context.Context, i AgentInterruption, in store.ResumeIntent, mode RecoverySessionMode) (store.AgentRef, error) {
	g.opens++
	stored, err := g.log.Store.AgentResume(ctx, i.Ref.ID, i.Seq)
	if err != nil || in.Version != stored.Version || stored.State != "intended" || mode != RecoveryBrief || i.Ref.ACPSessionID != "" || i.Ref.SessionIncarnation != 0 {
		g.t.Fatalf("first new without a sealed pre-session attempt: %+v %s %v", stored, mode, err)
	}
	ref := i.Ref
	ref.ACPSessionID, ref.SessionIncarnation, ref.State = "first-ready-acp", 1, "ready"
	_, err = g.log.Write(ctx, func(w *store.Writer) error { return w.PutAgent(ref, i.Ref.Version) })
	if err != nil {
		return store.AgentRef{}, err
	}
	return g.log.Store.Agent(ctx, ref.ID)
}

func (g *preSessionRecoveryGuest) ContinueRecovery(ctx context.Context, ref store.AgentRef, in store.ResumeIntent, p RecoveryPrompt) (RecoveryProgress, error) {
	if ref.SessionIncarnation != 1 || p.Mode != RecoveryBrief || strings.Contains(p.Text, "原会话已丢失") {
		g.t.Fatalf("pre-session recovery treated as lost history: mode=%s incarnation=%d", p.Mode, ref.SessionIncarnation)
	}
	_, err := g.log.Write(ctx, func(w *store.Writer) error {
		intent, fresh, err := SealRecoveryPrompt(w, ref, in, p)
		if err != nil {
			return err
		}
		if !fresh || intent.TurnNo != 2 {
			g.t.Fatalf("first real prompt did not follow the never-sent anchor: %+v", intent)
		}
		g.prompts++
		return w.SetAgentPromptState(ref.ID, intent.TurnNo, ref.RuntimeEpoch, intent.Version, "done")
	})
	return RecoveryDone, err
}

func (g *preSessionRecoveryGuest) BlockRecovery(_ context.Context, _ *store.Writer, _ AgentInterruption, reason string) error {
	g.t.Fatalf("pre-session recovery unexpectedly blocked: %s", reason)
	return nil
}
