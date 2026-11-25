package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
)

type agentStoreFixture struct {
	st   *Store
	now  int64
	pool PoolState
}

func newAgentStoreFixture(t *testing.T) agentStoreFixture {
	t.Helper()
	return newAgentStoreFixtureAt(t, ":memory:")
}

func newAgentStoreFixtureAt(t *testing.T, path string) agentStoreFixture {
	t.Helper()
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	f := agentStoreFixture{st: st, now: time.Now().UnixMilli()}
	agentWriteError(t, st, ErrBotChatDisabled, (*Writer).EnableBotAgents)
	botAppend(t, st, botProject("p"), botProject("other"))
	botWrite(t, st, (*Writer).EnableBotChat)
	agentWriteError(t, st, ErrBotAgentsDisabled, func(w *Writer) error { return w.MarkBotAgentWork("unused") })
	agentWriteError(t, st, ErrBotConflict, func(w *Writer) error {
		if err := w.EnableBotAgents(); err != nil {
			return err
		}
		return ErrBotConflict
	})
	if st.BotAgentsEnabled() {
		t.Fatal("rolled-back opt-in escaped its transaction")
	}
	f.pool = PoolState{Binding: PoolBinding{PoolID: "pool", Source: PoolProvider, SourceRef: "private-slot", BindingRevision: 1}, Label: "provider", Configured: 2, Effective: 2}
	botWrite(t, st, func(w *Writer) error {
		if err := w.EnableBotAgents(); err != nil {
			return err
		}
		if err := w.PutQuotaPool(f.pool, 0); err != nil {
			return err
		}
		f.pool, err = w.QuotaPool("pool")
		return err
	})
	return f
}

func agentWriteError(t *testing.T, st *Store, want error, apply func(*Writer) error) {
	t.Helper()
	if _, _, err := st.Write(context.Background(), apply); !errors.Is(err, want) {
		t.Fatalf("want %v, got %v", want, err)
	}
}

func (f agentStoreFixture) task(t *testing.T, project, task string, p3 bool) AgentRef {
	t.Helper()
	b, c := botConv(t, f.st, project)
	a := AgentRef{ID: "agent-" + task, BotID: b.ID, ProjectID: project, TaskID: task, DelegationID: "grant-" + task,
		ConversationID: "child-" + task, HelperID: "codex", AdapterVersion: "adapter-v1", Pool: f.pool.Binding, CopyID: "copy-" + task,
		ACPSessionID: "private-session-" + task, RuntimeEpoch: 1, SessionIncarnation: 1, State: "ready"}
	var input int64
	botWrite(t, f.st, func(w *Writer) error {
		var err error
		id := "root-" + task
		input, _, err = w.AppendBotMessage(botMessage(c.ThreadID, id, "do the task", f.now-20), event.BotMessageRoutedPayload{
			ConversationID: c.ID, MessageID: id, From: "user", Origin: "user", Kind: "chat",
			Routes: []event.BotRoute{{Recipient: "bot:" + b.ID, Authority: "instruction"}},
		})
		return err
	})
	appendAutoFixture(t, f.st, task, project, c.ThreadID, input)
	botWrite(t, f.st, func(w *Writer) error {
		if _, err := w.tx.Exec(`UPDATE auto_work SET helper='codex' WHERE id=?`, task); err != nil {
			return err
		}
		id := "delegate-" + task
		if _, _, err := w.AppendBotMessage(botAssistant(c.ThreadID, id, "brief", f.now-19), event.BotMessageRoutedPayload{
			ConversationID: c.ID, MessageID: id, From: "bot:" + b.ID, Origin: "bot", Kind: "delegate", QuoteID: "root-" + task,
		}); err != nil {
			return err
		}
		if _, err := w.Append(botEvent(event.BotDelegationPut, event.ActorSystem, c.ThreadID, f.now-18, event.BotDelegationPayload{
			DelegationID: a.DelegationID, MessageID: id, Issuer: "bot:" + b.ID, Assignee: "helper:" + a.HelperID,
			BotID: b.ID, ProjectID: project, SourceKind: "user_grant", SourceSeq: input, Scope: json.RawMessage(`{"paths":["src"]}`),
			ExpiresAt: f.now + int64(time.Hour/time.Millisecond), Revision: 1, State: "active",
		})); err != nil {
			return err
		}
		if _, err := w.Append(botEvent(event.BotAutoWorkAssigned, event.ActorSystem, c.ThreadID, f.now-17, event.BotAutoWorkAssignedPayload{
			TaskID: task, BotID: b.ID, DelegationID: a.DelegationID, Policy: json.RawMessage(`{"auto_merge":false}`),
		})); err != nil {
			return err
		}
		if p3 {
			return w.MarkBotAgentWork(task)
		}
		return nil
	})
	if p3 {
		botAppend(t, f.st, botThread(a.ConversationID+"-thread", event.KindBotAgent, project, "", f.now-16),
			botEvent(event.BotConversationPut, event.ActorSystem, a.ConversationID+"-thread", f.now-15, event.BotConversationPutPayload{
				ConversationID: a.ConversationID, BotID: b.ID, Kind: "agent", ParentID: c.ID, SubjectID: task,
				Members: []string{"agent:" + a.ID, "bot:" + b.ID, "user"},
			}))
	}
	return a
}

func (f agentStoreFixture) lease(a AgentRef, id string) ResourceLease {
	return ResourceLease{ID: id, Kind: WorkExecution, TaskID: a.TaskID, BotID: a.BotID, ProjectID: a.ProjectID, Pool: f.pool.Binding, RuntimeEpoch: a.RuntimeEpoch}
}

func (f agentStoreFixture) limits() ResourceLimits {
	return ResourceLimits{MachineSlots: 2, BotMaxParallel: 2, PoolVersion: f.pool.Version, Now: f.now}
}

func (f agentStoreFixture) start(t *testing.T, a AgentRef) AgentRef {
	t.Helper()
	botWrite(t, f.st, func(w *Writer) error {
		if err := w.AcquireResourceLease(f.lease(a, "lease-"+a.TaskID), f.limits()); err != nil {
			return err
		}
		if err := w.PutCopyLease(CopyLease{ID: a.CopyID, TaskID: a.TaskID, AgentID: a.ID, ProjectID: a.ProjectID,
			PhysicalKey: "repo-" + a.ProjectID, DirectoryEpoch: "epoch", Mode: CopyIsolatedRW, State: "active", TargetRef: "refs/heads/main",
			SourceBaseOID: "base", BaseManifestDigest: "base-manifest", RuntimeEpoch: a.RuntimeEpoch, CandidateRev: 1}, 0); err != nil {
			return err
		}
		if err := w.PutAgent(a, 0); err != nil {
			return err
		}
		var err error
		a, err = w.Agent(a.ID)
		return err
	})
	return a
}

func (f agentStoreFixture) message(t *testing.T, a AgentRef, id, mode string) int64 {
	t.Helper()
	var seq int64
	botWrite(t, f.st, func(w *Writer) error {
		var err error
		seq, _, err = w.AppendBotMessage(botMessage(a.ConversationID+"-thread", id, "hello", f.now-10), event.BotMessageRoutedPayload{
			ConversationID: a.ConversationID, MessageID: id, From: "user", Origin: "user", Kind: "chat", Delivery: mode,
			Routes: []event.BotRoute{{Recipient: "agent:" + a.ID, Authority: "instruction"}},
		})
		return err
	})
	return seq
}

func TestBotAgentsLeaseRacingAndLegacyFence(t *testing.T) {
	ctx := context.Background()
	f := newAgentStoreFixture(t)
	a := f.task(t, "p", "a", true)
	b := f.task(t, "other", "b", true)
	legacy := f.task(t, "p", "legacy", false)
	for _, tc := range []struct{ id, want string }{{a.TaskID, BotAgentWorkProtocol}, {legacy.TaskID, ""}} {
		var got string
		if err := f.st.db.QueryRow(`SELECT execution_protocol FROM auto_work WHERE id=?`, tc.id).Scan(&got); err != nil || got != tc.want {
			t.Fatalf("protocol for %s = %q: %v", tc.id, got, err)
		}
	}
	agentWriteError(t, f.st, ErrBotConflict, func(w *Writer) error {
		return w.AcquireResourceLease(f.lease(legacy, "old"), f.limits())
	})
	wrong := f.lease(a, "wrong")
	wrong.BotID, wrong.ProjectID = b.BotID, b.ProjectID
	agentWriteError(t, f.st, ErrBotConflict, func(w *Writer) error { return w.AcquireResourceLease(wrong, f.limits()) })
	limits := f.limits()
	limits.MachineSlots = 1
	var wg sync.WaitGroup
	results := make(chan error, 2)
	for _, ref := range []AgentRef{a, b} {
		wg.Go(func() {
			_, _, err := f.st.Write(ctx, func(w *Writer) error { return w.AcquireResourceLease(f.lease(ref, ref.ID), limits) })
			results <- err
		})
	}
	wg.Wait()
	close(results)
	wins := 0
	for err := range results {
		if err == nil {
			wins++
		} else if !errors.Is(err, ErrBotConflict) {
			t.Fatal(err)
		}
	}
	leases, err := f.st.ActiveResourceLeases(ctx)
	if err != nil || wins != 1 || len(leases) != 1 {
		t.Fatalf("slots oversubscribed: %d wins, leases %+v, %v", wins, leases, err)
	}
	lease, waiting := leases[0], a
	if lease.TaskID == a.TaskID {
		waiting = b
	}
	botWrite(t, f.st, func(w *Writer) error { return w.DrainResourceLease(lease.ID, lease.RuntimeEpoch) })
	agentWriteError(t, f.st, ErrBotConflict, func(w *Writer) error { return w.AcquireResourceLease(f.lease(waiting, waiting.ID), limits) })
	agentWriteError(t, f.st, ErrBotConflict, func(w *Writer) error {
		return w.ReleaseResourceLease(LeaseRelease{LeaseID: lease.ID, RuntimeEpoch: lease.RuntimeEpoch + 1, Kind: "exited", EvidenceID: "proof"})
	})
	proof := LeaseRelease{LeaseID: lease.ID, RuntimeEpoch: lease.RuntimeEpoch, Kind: "exited", EvidenceID: "proof"}
	botWrite(t, f.st, func(w *Writer) error { return w.ReleaseResourceLease(proof) })
	if evs := botWrite(t, f.st, func(w *Writer) error { return w.ReleaseResourceLease(proof) }); len(evs) != 0 {
		t.Fatalf("duplicate proof appended %v", evs)
	}
	botWrite(t, f.st, func(w *Writer) error {
		if err := w.AcquireResourceLease(f.lease(waiting, waiting.ID), limits); err != nil {
			return err
		}
		cursor, err := w.BotScheduleCursor(f.pool.Binding.PoolID, WorkNormal)
		if err != nil || cursor != waiting.BotID {
			return fmt.Errorf("unexpected rotation cursor %q: %v", cursor, err)
		}
		return nil
	})
}

func TestBotAgentsReservedRecoveryCopyDoesNotAllowPrompt(t *testing.T) {
	ctx := context.Background()
	f := newAgentStoreFixture(t)
	a := f.start(t, f.task(t, "p", "a", true))
	copy, err := f.st.CopyLease(ctx, a.CopyID)
	if err != nil {
		t.Fatal(err)
	}
	botWrite(t, f.st, func(w *Writer) error {
		if err := w.ReleaseResourceLease(LeaseRelease{LeaseID: "lease-a", RuntimeEpoch: 1, Kind: "exited", EvidenceID: "exit"}); err != nil {
			return err
		}
		a.RuntimeEpoch, a.State = 2, "recovering"
		if err := w.AcquireResourceLease(f.lease(a, "lease-recovery"), f.limits()); err != nil {
			return err
		}
		copy.RuntimeEpoch, copy.State = a.RuntimeEpoch, "reserved"
		if err := w.PutCopyLease(copy, copy.Version); err != nil {
			return err
		}
		return w.PutAgent(a, a.Version)
	})
	agentWriteError(t, f.st, ErrBotConflict, func(w *Writer) error {
		_, err := w.BeginAgentPrompt(PromptIntent{AgentID: a.ID, RuntimeEpoch: a.RuntimeEpoch, SessionIncarnation: a.SessionIncarnation,
			Key: "premature", Kind: "recovery", IntentHash: "hash"})
		return err
	})
}

func TestBotAgentsDeliveryRecoveryAndSummary(t *testing.T) {
	ctx := context.Background()
	f := newAgentStoreFixture(t)
	a := f.start(t, f.task(t, "p", "a", true))
	b := f.start(t, f.task(t, "other", "b", true))
	if a.ACPSessionID == "" || a.Pool.SourceRef != "private-slot" {
		t.Fatalf("private binding identifiers did not round-trip: %+v", a)
	}
	input := f.message(t, a, "input", "queue")
	f.message(t, a, "piggy", "piggyback")
	foreign := f.message(t, b, "foreign", "piggyback")
	intent := PromptIntent{AgentID: a.ID, Key: "prompt-a", Kind: "launch", RuntimeEpoch: 1, SessionIncarnation: 1, InputIDs: []string{"input"}, IntentHash: "hash"}
	var turn PromptIntent
	botWrite(t, f.st, func(w *Writer) error {
		bad := intent
		bad.InputIDs = []string{"input", "foreign"}
		if _, err := w.BeginAgentPrompt(bad); !errors.Is(err, ErrNotFound) && !errors.Is(err, ErrBotConflict) {
			return fmt.Errorf("foreign input claimed: %v", err)
		}
		var err error
		turn, err = w.BeginAgentPrompt(intent)
		return err
	})
	if turn.TurnNo != 1 {
		t.Fatalf("failed claim left a partial turn: %+v", turn)
	}
	if evs := botWrite(t, f.st, func(w *Writer) error {
		got, err := w.BeginAgentPrompt(intent)
		if err != nil || got.Version != turn.Version {
			return fmt.Errorf("prompt retry did not reuse the first turn: %+v %v", got, err)
		}
		return nil
	}); len(evs) != 0 {
		t.Fatalf("retry emitted a second prompt: %+v", evs)
	}
	agentWriteError(t, f.st, ErrBotConflict, func(w *Writer) error {
		other := intent
		other.Key = "second-active-prompt"
		_, err := w.BeginAgentPrompt(other)
		return err
	})
	agentWriteError(t, f.st, ErrBotConflict, func(w *Writer) error {
		return w.RecordBotReceipt("input", "agent:"+a.ID, "delivered", "", false, f.now)
	})
	evidence := DeliveryEvidence{AgentID: a.ID, MessageID: "input", TurnNo: turn.TurnNo, RuntimeEpoch: 1, SessionIncarnation: 1,
		Kind: "prompt_accepted", EvidenceID: "accepted", ObservedAt: f.now + 1}
	botWrite(t, f.st, func(w *Writer) error { return w.RecordAgentDelivery(evidence) })
	botWrite(t, f.st, func(w *Writer) error {
		if err := w.SetAgentPromptState(a.ID, turn.TurnNo, 1, turn.Version, "running"); err != nil {
			return err
		}
		var err error
		turn, err = w.agentPrompt(a.ID, turn.TurnNo)
		return err
	})
	done := evidence
	done.Kind, done.EvidenceID = "turn_processed", "ok"
	agentWriteError(t, f.st, ErrBotConflict, func(w *Writer) error { return w.RecordAgentDelivery(done) })
	claim := DeliveryClaim{AgentID: a.ID, TurnNo: turn.TurnNo, RuntimeEpoch: 1, SessionIncarnation: 1, RequestID: "inbox-1", MessageIDs: []string{"piggy"}}
	botWrite(t, f.st, func(w *Writer) error {
		call := AgentCall{AgentID: a.ID, TurnNo: turn.TurnNo, RuntimeEpoch: 1, RequestID: claim.RequestID,
			Tool: "inbox", ArgsHash: "canonical", State: "intended"}
		if err := w.PutAgentCall(call, 0); err != nil {
			return err
		}
		call, err := w.AgentCall(a.ID, claim.RequestID)
		if err != nil {
			return err
		}
		if err := w.ClaimAgentDeliveries(claim); err != nil {
			return err
		}
		call.State, call.ResultMessageIDs = "committed", claim.MessageIDs
		return w.PutAgentCall(call, call.Version)
	})
	mcp := evidence
	mcp.MessageID, mcp.RequestID, mcp.Kind, mcp.EvidenceID = "piggy", claim.RequestID, "inbox_ack", "ack"
	agentWriteError(t, f.st, ErrBotConflict, func(w *Writer) error { return w.RecordAgentDelivery(mcp) })
	returned := mcp
	returned.Kind, returned.EvidenceID = "inbox_returned", "returned"
	botWrite(t, f.st, func(w *Writer) error { return w.RecordAgentDelivery(returned) })
	botWrite(t, f.st, func(w *Writer) error { return w.RecordAgentDelivery(mcp) })
	returned.ObservedAt++
	if evs := botWrite(t, f.st, func(w *Writer) error { return w.RecordAgentDelivery(returned) }); len(evs) != 0 {
		t.Fatalf("idempotent MCP response created events: %+v", evs)
	}
	for id, want := range map[string]string{"input": "delivered", "piggy": "read"} {
		rows, err := f.st.BotMessageRoutes(ctx, id)
		if err != nil || len(rows) != 1 || rows[0].Receipt.State != want {
			t.Fatalf("receipt %s: %+v %v", id, rows, err)
		}
	}
	badSummary := AgentSummary{ConversationID: a.ConversationID, ThroughSeq: foreign, SourceHash: "sum", Summary: "another project"}
	agentWriteError(t, f.st, ErrBotConflict, func(w *Writer) error { return w.PutAgentSummary(badSummary, 0) })
	summary := AgentSummary{ConversationID: a.ConversationID, ThroughSeq: input, SourceHash: "sum", Summary: "compact result"}
	botWrite(t, f.st, func(w *Writer) error { return w.PutAgentSummary(summary, 0) })
	if got, err := f.st.LatestAgentSummary(ctx, a.ConversationID); err != nil || got.ThroughSeq != input || got.Version <= input {
		t.Fatalf("wrong summary watermark: %+v %v", got, err)
	}
	evs := botWrite(t, f.st, func(w *Writer) error { return w.SetAgentPromptState(a.ID, turn.TurnNo, 1, turn.Version, "interrupted") })
	interruption := evs[0].Seq
	resume := ResumeIntent{AgentID: a.ID, InterruptionSeq: interruption, RuntimeEpoch: 1, SessionIncarnation: 1,
		Strategy: "brief", SummarySeq: input, InputIDs: []string{"input", "piggy"}, IntentHash: "resume"}
	agentWriteError(t, f.st, ErrBotConflict, func(w *Writer) error {
		wrong := resume
		wrong.AgentID = b.ID
		_, _, err := w.BeginAgentResume(wrong)
		return err
	})
	var durable ResumeIntent
	for _, fresh := range []bool{true, false} {
		botWrite(t, f.st, func(w *Writer) error {
			got, claimed, err := w.BeginAgentResume(resume)
			if err != nil || claimed != fresh || !fresh && durable.Version != got.Version {
				return fmt.Errorf("unexpected recovery replay: %+v %v %v", got, claimed, err)
			}
			durable = got
			return nil
		})
	}
	agentWriteError(t, f.st, ErrBotConflict, func(w *Writer) error {
		return w.SetAgentResumeState(a.ID, interruption, 2, durable.Version, "accepted")
	})
	copy, err := f.st.CopyLease(ctx, a.CopyID)
	if err != nil {
		t.Fatal(err)
	}
	botWrite(t, f.st, func(w *Writer) error {
		if err := w.ReleaseResourceLease(LeaseRelease{LeaseID: "lease-a", RuntimeEpoch: 1, Kind: "exited", EvidenceID: "process-exit"}); err != nil {
			return err
		}
		a.RuntimeEpoch, a.SessionIncarnation, a.ACPSessionID = 2, 2, "second-acp"
		if err := w.AcquireResourceLease(f.lease(a, "lease-a-new"), f.limits()); err != nil {
			return err
		}
		copy.RuntimeEpoch = 2
		if err := w.PutCopyLease(copy, copy.Version); err != nil {
			return err
		}
		return w.PutAgent(a, a.Version)
	})
	rows, err := f.st.BotMessageRoutes(ctx, "piggy")
	if err != nil || len(rows) != 1 || rows[0].Receipt.State != "read" || !rows[0].Receipt.SessionLost {
		t.Fatalf("session loss regressed the historical receipt: %+v %v", rows, err)
	}
	stale := evidence
	stale.EvidenceID = "stale-generation"
	agentWriteError(t, f.st, ErrBotConflict, func(w *Writer) error { return w.RecordAgentDelivery(stale) })
	public, err := f.st.EventsSince(ctx, 0, 1000)
	if err != nil || slices.ContainsFunc(public, func(e event.Event) bool { return e.Type == event.BotAgentDeliverySeen }) {
		t.Fatalf("private evidence leaked through public replay: %v", err)
	}
}
