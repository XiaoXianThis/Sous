package autowork

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/eventlog"
	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

func interruptedAgentForScheduler(t *testing.T, f *botWorkFixture) AgentInterruption {
	t.Helper()
	return interruptedAgentWithInbox(t, f, nil)
}

func interruptedAgentWithInbox(t *testing.T, f *botWorkFixture, seed func(*store.Writer, store.AgentRef, string) error) AgentInterruption {
	t.Helper()
	r, err := f.delegate(f.args, f.turn)
	if err != nil {
		t.Fatal(err)
	}
	ref := store.AgentRef{ID: "agent-restart", TaskID: r.TaskID, BotID: f.turn.Policy.BotID, ProjectID: f.turn.Policy.ProjectID,
		DelegationID: r.DelegationID, ConversationID: "child-restart", HelperID: f.args.Helper, AdapterVersion: "adapter-v1",
		CopyID: "copy-restart", RuntimeEpoch: 1, SessionIncarnation: 1, ACPSessionID: "original-acp", State: "ready"}
	evs, err := f.s.log.Write(f.ctx, func(w *store.Writer) error {
		if err := w.EnableBotAgents(); err != nil {
			return err
		}
		if err := w.MarkBotAgentWork(ref.TaskID); err != nil {
			return err
		}
		p, err := quotaPoolForBinding(w, store.PoolBinding{Source: store.PoolAccount, SourceRef: "restart-account", BindingRevision: 1}, "Fixture account")
		if err != nil {
			return err
		}
		ref.Pool = p.Binding
		const thread = "restart-thread"
		if _, err := w.Append(event.New(event.ThreadCreated, event.ActorSystem, thread, event.ThreadCreatedPayload{Kind: event.KindBotAgent, ProjectID: ref.ProjectID})); err != nil {
			return err
		}
		if _, err := w.Append(event.New(event.BotConversationPut, event.ActorSystem, thread, event.BotConversationPutPayload{
			ConversationID: ref.ConversationID, BotID: ref.BotID, Kind: "agent", ParentID: f.turn.ConversationID,
			SubjectID: ref.TaskID, Members: []string{"user", "bot:" + ref.BotID, "agent:" + ref.ID},
		})); err != nil {
			return err
		}
		old := store.ResourceLease{ID: "initial-lease", Kind: store.WorkExecution, TaskID: ref.TaskID, BotID: ref.BotID,
			ProjectID: ref.ProjectID, Pool: ref.Pool, RuntimeEpoch: 1}
		if err := w.AcquireResourceLease(old, store.ResourceLimits{MachineSlots: 1, BotMaxParallel: 1, PoolVersion: p.Version, Now: time.Now().UnixMilli()}); err != nil {
			return err
		}
		if err := w.PutCopyLease(store.CopyLease{ID: ref.CopyID, AgentID: ref.ID, TaskID: ref.TaskID, ProjectID: ref.ProjectID,
			PhysicalKey: "fixture-directory", DirectoryEpoch: "epoch", Mode: store.CopySerialRW, State: "ready",
			RuntimeEpoch: 1, BaseManifestDigest: "base-manifest"}, 0); err != nil {
			return err
		}
		if err := w.PutAgent(ref, 0); err != nil {
			return err
		}
		if seed != nil {
			if err := seed(w, ref, thread); err != nil {
				return err
			}
		}
		prompt, err := w.BeginAgentPrompt(store.PromptIntent{AgentID: ref.ID, RuntimeEpoch: 1, SessionIncarnation: 1,
			Key: "original-prompt", Kind: "start", IntentHash: "original-proof"})
		if err != nil {
			return err
		}
		if err := w.SetAgentPromptState(ref.ID, prompt.TurnNo, 1, prompt.Version, "interrupted"); err != nil {
			return err
		}
		return w.ReleaseResourceLease(store.LeaseRelease{LeaseID: old.ID, RuntimeEpoch: 1, Kind: "exited", EvidenceID: "initial-exit"})
	})
	if err != nil {
		t.Fatal(err)
	}
	for n := len(evs) - 1; n >= 0; n-- {
		if evs[n].Type == event.BotAgentPromptState {
			return AgentInterruption{Ref: ref, Seq: evs[n].Seq}
		}
	}
	t.Fatal("missing original interruption event")
	return AgentInterruption{}
}

// The queue and Guest are fixtures. Admission, dispatch, both intent writes,
// and the CAS transitions go through the real scheduler and event log.
func TestScheduledRecoveryRestartsAfterSealWithoutSpendingAttempt(t *testing.T) {
	f := newBotWorkFixture(t)
	original := interruptedAgentForScheduler(t, f)
	ref, anchor := original.Ref, original.Seq
	ctx := t.Context()
	runtime := &recoveryGuestFixture{t: t, log: f.s.log, original: original}
	install := func(s *Service) {
		copy, err := f.st.CopyLease(ctx, ref.CopyID)
		if err != nil {
			t.Fatal(err)
		}
		s.agents = &agentScheduleHooks{
			activeLeases: func(*store.Writer) ([]store.ResourceLease, error) { return nil, nil }, // claimWork checks the sole machine slot
			ready: func(_ context.Context, w *store.Writer, _ []legacyOccupant, _ time.Time) ([]agentReady, error) {
				live, err := w.Agent(ref.ID)
				if err != nil {
					return nil, err
				}
				return []agentReady{{lease: store.ResourceLease{Kind: store.WorkExecution, TaskID: live.TaskID, AgentID: live.ID,
					BotID: live.BotID, ProjectID: live.ProjectID, Pool: live.Pool, RuntimeEpoch: live.RuntimeEpoch + 1},
					enqueueSeq: anchor, interruptionSeq: anchor, botLimit: 1}}, nil
			},
			recovery: recoveryScheduleHooks{
				reserve: func(_ context.Context, w *store.Writer, l store.ResourceLease, seq int64) (AgentInterruption, store.CopyLease, error) {
					if seq != anchor {
						return AgentInterruption{}, store.CopyLease{}, store.ErrBotConflict
					}
					live, err := w.Agent(ref.ID)
					if err != nil {
						return AgentInterruption{}, store.CopyLease{}, err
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
				bind:      func(RecoveryAdmission) AgentRecoveryDispatchHooks { return runtime },
			},
		}
	}
	install(f.s)
	sealed, err := f.s.claimWork(ctx, func() {}, 1)
	if err != nil || sealed.agent.recovery == nil || sealed.agent.recovery.Interruption.Seq != anchor {
		t.Fatalf("seal: %+v, %v", sealed.agent, err)
	}
	if _, err := f.st.AgentResume(ctx, ref.ID, anchor); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("seal spent the automatic attempt: %v", err)
	}
	// Crash: discard the scheduler without calling runAgentClaim. A new
	// scheduler fences the previous lease from durable state before scanning.
	restarted := New(eventlog.New(f.st, event.NewBus()), f.s.cfg)
	leases, err := f.st.ActiveResourceLeases(ctx)
	if err != nil || len(leases) != 1 || leases[0].ID != sealed.agent.lease.ID || runtime.opens != 0 || runtime.prompts != 0 {
		t.Fatalf("pre-dispatch crash: leases=%+v opens=%d prompts=%d err=%v", leases, runtime.opens, runtime.prompts, err)
	}
	_, err = restarted.log.Write(ctx, func(w *store.Writer) error {
		l := leases[0]
		// This fixture never mounted or started the sealed runtime.
		return w.ReleaseResourceLease(store.LeaseRelease{LeaseID: l.ID, RuntimeEpoch: l.RuntimeEpoch, Kind: "exited", EvidenceID: "no-effects-before-crash"})
	})
	if err != nil {
		t.Fatal(err)
	}
	runtime = &recoveryGuestFixture{t: t, log: restarted.log, original: original}
	install(restarted)
	restarted.agents.anchors.startupInterrupted = func(context.Context, *store.Writer) ([]startupInterruption, error) {
		return []startupInterruption{{TaskID: ref.TaskID, AgentID: ref.ID, Seq: anchor}}, nil
	}
	if err := restarted.reconcileStartupAnchors(ctx); err != nil {
		t.Fatal(err)
	}
	next, err := restarted.claimWork(ctx, func() {}, 1)
	if err != nil || next.agent.recovery == nil || next.agent.lease.ID == sealed.agent.lease.ID ||
		next.agent.lease.RuntimeEpoch != sealed.agent.lease.RuntimeEpoch+1 || next.agent.recovery.Interruption.Seq != anchor {
		t.Fatalf("restart admission: %+v, %v", next.agent, err)
	}
	if err := restarted.runAgentClaim(ctx, next.agent); err != nil {
		t.Fatal(err)
	}
	if err := restarted.runAgentRecovery(ctx, next.agent); err != nil {
		t.Fatalf("repeat at the same interruption: %v", err)
	}
	in, err := f.st.AgentResume(ctx, ref.ID, anchor)
	if err != nil || in.State != string(RecoveryDone) || in.Version <= runtime.acceptedVersion || runtime.acceptedVersion == 0 ||
		in.RuntimeEpoch != next.agent.lease.RuntimeEpoch || runtime.opens != 1 || runtime.prompts != 1 {
		t.Fatalf("resume=%+v accepted=%d opens=%d prompts=%d err=%v", in, runtime.acceptedVersion, runtime.opens, runtime.prompts, err)
	}
	evs, err := f.st.AuditEventsSince(ctx, anchor, 100)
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

func TestRecoveryJournalReconcilesOnlyFromCurrentOwner(t *testing.T) {
	for _, terminal := range []RecoveryProgress{RecoveryDone, RecoveryBlocked} {
		t.Run(string(terminal), func(t *testing.T) {
			f := newBotWorkFixture(t)
			old := interruptedAgentForScheduler(t, f)
			ctx := t.Context()
			parked := 0
			j := RecoveryJournal{Log: f.s.log, Park: func(_ *store.Writer, _ AgentInterruption, _ string) error {
				parked++
				return nil
			}}
			in, fresh, err := j.BeginRecovery(ctx, store.ResumeIntent{AgentID: old.Ref.ID, InterruptionSeq: old.Seq,
				RuntimeEpoch: old.Ref.RuntimeEpoch, SessionIncarnation: old.Ref.SessionIncarnation, Strategy: "load", IntentHash: "resume-proof"})
			if err != nil || !fresh {
				t.Fatalf("begin: %+v, fresh=%v err=%v", in, fresh, err)
			}
			if err := j.RecordRecovery(ctx, old, in, RecoveryAccepted); err != nil {
				t.Fatal(err)
			}
			accepted, err := j.AgentResume(ctx, old.Ref.ID, old.Seq)
			if err != nil {
				t.Fatal(err)
			}
			owner, _ := acquireRecoveryFixtureLease(t, f, old)
			closeIntent := func(i AgentInterruption, cas store.ResumeIntent) error {
				if terminal == RecoveryBlocked {
					return j.BlockRecovery(ctx, i, cas)
				}
				return j.RecordRecovery(ctx, i, cas, terminal)
			}
			if err := closeIntent(old, accepted); !errors.Is(err, store.ErrBotConflict) || parked != 0 {
				t.Fatalf("old owner with fresh CAS: %v (parked=%d)", err, parked)
			}
			if err := closeIntent(owner, in); !errors.Is(err, store.ErrBotConflict) || parked != 0 {
				t.Fatalf("current owner with stale CAS: %v (parked=%d)", err, parked)
			}
			if err := closeIntent(owner, accepted); err != nil {
				t.Fatal(err)
			}
			closed, err := j.AgentResume(ctx, old.Ref.ID, old.Seq)
			if err != nil || closed.State != string(terminal) || closed.CreatedEpoch != old.Ref.RuntimeEpoch ||
				closed.Version <= accepted.Version || (parked == 1) != (terminal == RecoveryBlocked) {
				t.Fatalf("terminal=%s row=%+v parked=%d err=%v", terminal, closed, parked, err)
			}
		})
	}
}

func acquireRecoveryFixtureLease(t *testing.T, f *botWorkFixture, old AgentInterruption) (AgentInterruption, store.ResourceLease) {
	t.Helper()
	copy, err := f.st.CopyLease(t.Context(), old.Ref.CopyID)
	if err != nil {
		t.Fatal(err)
	}
	owner := old
	var l store.ResourceLease
	f.write(func(w *store.Writer) error {
		live, err := w.Agent(old.Ref.ID)
		if err != nil {
			return err
		}
		pool, err := w.QuotaPool(live.Pool.PoolID)
		if err != nil {
			return err
		}
		live.RuntimeEpoch++
		l = store.ResourceLease{ID: "reconcile-lease", Kind: store.WorkExecution, TaskID: live.TaskID, AgentID: live.ID, BotID: live.BotID,
			ProjectID: live.ProjectID, Pool: live.Pool, RuntimeEpoch: live.RuntimeEpoch}
		if err := w.AcquireResourceLease(l, store.ResourceLimits{MachineSlots: 1, BotMaxParallel: 1, PoolVersion: pool.Version, Now: time.Now().UnixMilli()}); err != nil {
			return err
		}
		copy.RuntimeEpoch = live.RuntimeEpoch
		if err := w.PutCopyLease(copy, copy.Version); err != nil {
			return err
		}
		live.State = "recovering"
		if err := w.PutAgent(live, live.Version); err != nil {
			return err
		}
		owner.Ref, err = w.Agent(live.ID)
		return err
	})
	return owner, l
}

func TestRecoverySessionReplacementRequiresAllWriterGuards(t *testing.T) {
	for _, scenario := range []string{"all guards", "not recovering", "no intent", "consumed intent", "no live lease", "active prompt"} {
		t.Run(scenario, func(t *testing.T) {
			f := newBotWorkFixture(t)
			old := interruptedAgentForScheduler(t, f)
			i, lease := acquireRecoveryFixtureLease(t, f, old)
			ctx := t.Context()
			j := RecoveryJournal{Log: f.s.log}
			if scenario != "no intent" {
				in, fresh, err := j.BeginRecovery(ctx, store.ResumeIntent{AgentID: i.Ref.ID, InterruptionSeq: i.Seq, RuntimeEpoch: i.Ref.RuntimeEpoch,
					SessionIncarnation: i.Ref.SessionIncarnation, Strategy: "brief", IntentHash: "replace-proof"})
				if err != nil || !fresh {
					t.Fatalf("begin: %+v, fresh=%v err=%v", in, fresh, err)
				}
				if scenario == "consumed intent" {
					if err := j.RecordRecovery(ctx, i, in, RecoveryDone); err != nil {
						t.Fatal(err)
					}
				}
			}
			f.write(func(w *store.Writer) error {
				switch scenario {
				case "not recovering":
					live := i.Ref
					live.State = "ready"
					return w.PutAgent(live, live.Version)
				case "no live lease":
					return w.ReleaseResourceLease(store.LeaseRelease{LeaseID: lease.ID, RuntimeEpoch: lease.RuntimeEpoch, Kind: "exited", EvidenceID: "fixture-exit"})
				case "active prompt":
					_, err := w.BeginAgentPrompt(store.PromptIntent{AgentID: i.Ref.ID, RuntimeEpoch: i.Ref.RuntimeEpoch, SessionIncarnation: i.Ref.SessionIncarnation,
						Key: "still-active", Kind: "recovery", IntentHash: "pending-prompt", InterruptionSeq: i.Seq})
					return err
				}
				return nil
			})
			before, err := f.st.Agent(ctx, i.Ref.ID)
			if err != nil {
				t.Fatal(err)
			}
			replacement := before
			replacement.SessionIncarnation++
			replacement.ACPSessionID, replacement.State = "new-acp", "ready"
			_, err = f.s.log.Write(ctx, func(w *store.Writer) error { return w.PutAgent(replacement, before.Version) })
			saved, readErr := f.st.Agent(ctx, i.Ref.ID)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if scenario == "all guards" {
				if err != nil || saved.Version <= before.Version || !matchesRecoverySession(before, saved, RecoveryBrief) {
					t.Fatalf("permitted replacement did not commit in the same epoch: saved=%+v err=%v", saved, err)
				}
			} else if !errors.Is(err, store.ErrBotConflict) || saved != before {
				t.Fatalf("replacement did not fail closed: before=%+v saved=%+v err=%v", before, saved, err)
			}
		})
	}
}

type recoveryGuestFixture struct {
	AgentRecoveryHooks // Unexpected hooks (fallback or reconciliation) fail the test.
	t                  *testing.T
	log                *eventlog.Log
	original           AgentInterruption
	opens, prompts     int
	acceptedVersion    int64
}

func (f *recoveryGuestFixture) InspectRecovery(_ context.Context, i AgentInterruption) (RecoverySnapshot, error) {
	return RecoverySnapshot{Process: RecoveryDrained, Load: RecoveryLoadVerified,
		Checkpoint: store.Checkpoint{CopyID: i.Ref.CopyID, RuntimeEpoch: f.original.Ref.RuntimeEpoch, Seq: i.Seq - 1, ManifestDigest: "copy-proof"}}, nil
}

func (f *recoveryGuestFixture) OpenRecoverySession(ctx context.Context, i AgentInterruption, in store.ResumeIntent, mode RecoverySessionMode) (store.AgentRef, error) {
	f.opens++
	stored, err := f.log.Store.AgentResume(ctx, i.Ref.ID, i.Seq)
	if err != nil || stored.Version != in.Version || stored.State != "intended" || mode != RecoveryLoad || i.Ref.ACPSessionID != f.original.Ref.ACPSessionID {
		f.t.Fatalf("load without a committed claim or original session: %+v %s %v", stored, mode, err)
	}
	return i.Ref, CheckRecoveryLoadReady(i.Ref.ACPSessionID, guestwork.ReadySession{SessionID: f.original.Ref.ACPSessionID, Loaded: true})
}

func (f *recoveryGuestFixture) ContinueRecovery(ctx context.Context, ref store.AgentRef, in store.ResumeIntent, p RecoveryPrompt) (RecoveryProgress, error) {
	if ref.ACPSessionID != f.original.Ref.ACPSessionID || ref.SessionIncarnation != f.original.Ref.SessionIncarnation || p.Mode != RecoveryLoad {
		f.t.Fatalf("continuation changed the restored binding: %+v %s", ref, p.Mode)
	}
	var intent store.PromptIntent
	_, err := f.log.Write(ctx, func(w *store.Writer) error {
		var fresh bool
		var err error
		intent, fresh, err = SealRecoveryPrompt(w, ref, in, p)
		if err == nil && !fresh {
			f.t.Fatal("first recovery did not seal a fresh prompt")
		}
		return err
	})
	if err != nil {
		return "", err
	}
	f.prompts++
	// A correlated acceptance callback may land before the foreground call
	// receives the end of turn. F must close using the advanced intent CAS.
	j := RecoveryJournal{Log: f.log}
	if err := j.RecordRecovery(ctx, AgentInterruption{Ref: ref, Seq: f.original.Seq}, in, RecoveryAccepted); err != nil {
		return "", err
	}
	accepted, err := j.AgentResume(ctx, ref.ID, f.original.Seq)
	if err != nil || accepted.State != string(RecoveryAccepted) || accepted.Version <= in.Version {
		f.t.Fatalf("acceptance did not advance the intent: %+v %v", accepted, err)
	}
	f.acceptedVersion = accepted.Version
	_, err = f.log.Write(ctx, func(w *store.Writer) error {
		return w.SetAgentPromptState(ref.ID, intent.TurnNo, ref.RuntimeEpoch, intent.Version, "done")
	})
	return RecoveryDone, err
}

func (f *recoveryGuestFixture) BlockRecovery(_ context.Context, _ *store.Writer, _ AgentInterruption, reason string) error {
	f.t.Fatalf("clean recovery unexpectedly blocked: %s", reason)
	return nil
}
