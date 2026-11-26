package autowork

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

func markedWork(t *testing.T, f *botWorkFixture) BotWorkReceipt {
	t.Helper()
	r, err := f.delegate(f.args, f.turn)
	if err != nil {
		t.Fatal(err)
	}
	f.write(func(w *store.Writer) error {
		if err := w.EnableBotAgents(); err != nil {
			return err
		}
		return w.MarkBotAgentWork(r.TaskID)
	})
	return r
}

func TestDetachedAgentWorkBlocksBeforeTakingAnyResources(t *testing.T) {
	f := newBotWorkFixture(t)
	r := markedWork(t, f)
	for range 2 {
		f.write(func(w *store.Writer) error {
			return f.s.BlockUnlaunchedAgentWork(f.ctx, w, r.TaskID, "detached_head")
		})
	}
	j, err := f.s.job(f.ctx, r.TaskID)
	if err != nil || j.State != StateBlocked || j.Reason != "detached_head" {
		t.Fatalf("task not durably blocked: %+v %v", j, err)
	}
	todos, err := f.st.BotTodos(f.ctx, "blocked_work", j.Bot, 10)
	if err != nil || len(todos) != 1 || todos[0].SourceID != r.TaskID || todos[0].ReasonCode != "detached_head" || todos[0].Revision != 1 {
		t.Fatalf("missing or duplicate blocked-work todo: %+v %v", todos, err)
	}
	var text string
	if err := f.st.DB().QueryRow(`SELECT content FROM messages WHERE id=?`, todos[0].MessageID).Scan(&text); err != nil || !strings.Contains(text, "切到一个分支后重试") {
		t.Fatalf("todo text %q: %v", text, err)
	}
	for range 2 {
		f.write(func(w *store.Writer) error {
			return f.s.BlockUnlaunchedAgentWork(f.ctx, w, r.TaskID, "binding_changed")
		})
	}
	assertAgentBlockRevision(t, f, j.ID, "binding_changed", todos[0])
	if _, err := f.st.AgentForTask(f.ctx, r.TaskID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("detached preflight invented a session: %v", err)
	}
	if live, err := f.st.ActiveResourceLeases(f.ctx); err != nil || len(live) != 0 {
		t.Fatalf("detached preflight acquired resources: %+v %v", live, err)
	}
	if _, err := f.s.claimWork(f.ctx, func() {}, 1); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("blocked task leaked to legacy dispatch: %v", err)
	}
}

func assertAgentBlockRevision(t *testing.T, f *botWorkFixture, taskID, reason string, old store.BotTodo) {
	t.Helper()
	j, err := f.s.job(f.ctx, taskID)
	if err != nil || j.State != StateBlocked || j.Reason != reason {
		t.Fatalf("blocked work did not record the new reason: %+v %v", j, err)
	}
	task, err := f.st.Task(f.ctx, taskID)
	if err != nil || task.Status != event.TaskBlocked || task.StatusReason != store.BlockedWorkText(reason) || strings.Contains(task.StatusReason, "_") {
		t.Fatalf("task projection did not record the new reason: %+v %v", task, err)
	}
	todos, err := f.st.BotTodos(f.ctx, "blocked_work", j.Bot, 10)
	if err != nil || len(todos) != 1 || todos[0].ID != old.ID || todos[0].ReasonCode != reason ||
		todos[0].Revision != old.Revision+1 || todos[0].MessageID == old.MessageID {
		t.Fatalf("new reason did not advance the existing todo once: old %+v, current %+v %v", old, todos, err)
	}
}

func TestLeasedAgentWorkUpdatesBlockReasonOnlyForItsOwner(t *testing.T) {
	f := newAgentStopFixture(t, false)
	f.write(func(w *store.Writer) error {
		l, err := w.ResourceLease(f.lease.ID)
		if err != nil {
			return err
		}
		f.lease = l
		return f.s.BlockAgentWork(f.ctx, w, l, "recovery_uncertain")
	})
	todos, err := f.st.BotTodos(f.ctx, "blocked_work", f.ref.BotID, 10)
	if err != nil || len(todos) != 1 || todos[0].Revision != 1 || todos[0].ReasonCode != "recovery_uncertain" {
		t.Fatalf("missing initial blocked-work todo: %+v %v", todos, err)
	}
	stale := f.lease
	stale.RuntimeEpoch++
	_, err = f.s.log.Write(f.ctx, func(w *store.Writer) error {
		return f.s.BlockAgentWork(f.ctx, w, stale, "unreported_changes")
	})
	if !errors.Is(err, store.ErrBotConflict) {
		t.Fatalf("stale owner could replace a block reason: %v", err)
	}
	for range 2 {
		f.write(func(w *store.Writer) error {
			return f.s.BlockAgentWork(f.ctx, w, f.lease, "unreported_changes")
		})
	}
	assertAgentBlockRevision(t, f.botWorkFixture, f.ref.TaskID, "unreported_changes", todos[0])
	if live, err := f.st.ActiveResourceLeases(f.ctx); err != nil || len(live) != 1 || live[0] != f.lease {
		t.Fatalf("blocked-work update altered the owner lease: %+v %v", live, err)
	}
	f.wire(&fakeStopRuntime{drain: func(_ context.Context, target AgentStopTarget) (AgentDrainEvidence, error) {
		return stopProof(target), nil
	}})
	f.revoke(t)
	if err := f.s.stopAgentRuntime(f.ctx, f.stopTarget(t)); err != nil {
		t.Fatal(err)
	}
	if task, err := f.st.Task(f.ctx, f.ref.TaskID); err != nil || task.Status != event.TaskCancelled || task.StatusReason != "助手已叫停。" {
		t.Fatalf("stop did not clear the block on the task: %+v (%v)", task, err)
	}
	if todos, err := f.st.BotTodos(f.ctx, "blocked_work", f.ref.BotID, 10); err != nil || len(todos) != 0 {
		t.Fatalf("stop left the blocked-work todo open: %+v (%v)", todos, err)
	}
}

func TestAgentWorkRunningAndFinishRequireDurableEvidence(t *testing.T) {
	f := newBotWorkFixture(t)
	r := markedWork(t, f)
	ref := store.AgentRef{ID: "state-agent", TaskID: r.TaskID, BotID: f.turn.Policy.BotID, ProjectID: f.turn.Policy.ProjectID,
		DelegationID: r.DelegationID, ConversationID: "state-conversation", HelperID: f.args.Helper, AdapterVersion: "adapter-v1",
		CopyID: "state-copy", RuntimeEpoch: 1, State: "starting"}
	copy := store.CopyLease{ID: ref.CopyID, AgentID: ref.ID, TaskID: ref.TaskID, ProjectID: ref.ProjectID, PhysicalKey: "state-directory",
		DirectoryEpoch: "epoch", Mode: store.CopySerialRW, State: "reserved", RuntimeEpoch: ref.RuntimeEpoch, CandidateRev: 1}
	var l store.ResourceLease
	f.write(func(w *store.Writer) error {
		p, err := f.s.QuotaPoolForBinding(w, store.PoolBinding{Source: store.PoolProvider, SourceRef: "state-key", BindingRevision: 1}, "Test slot")
		if err != nil {
			return err
		}
		ref.Pool = p.Binding
		const thread = "state-thread"
		if _, err := w.Append(event.New(event.ThreadCreated, event.ActorSystem, thread, event.ThreadCreatedPayload{Kind: event.KindBotAgent, ProjectID: ref.ProjectID})); err != nil {
			return err
		}
		if _, err := w.Append(event.New(event.BotConversationPut, event.ActorSystem, thread, event.BotConversationPutPayload{
			ConversationID: ref.ConversationID, BotID: ref.BotID, Kind: "agent", ParentID: f.turn.ConversationID,
			SubjectID: ref.TaskID, Members: []string{"user", "bot:" + ref.BotID, "agent:" + ref.ID},
		})); err != nil {
			return err
		}
		l = store.ResourceLease{ID: "state-lease", Kind: store.WorkExecution, TaskID: ref.TaskID, BotID: ref.BotID, ProjectID: ref.ProjectID,
			Pool: p.Binding, RuntimeEpoch: ref.RuntimeEpoch}
		if err := w.AcquireResourceLease(l, store.ResourceLimits{MachineSlots: 1, BotMaxParallel: 1, PoolVersion: p.Version, Now: time.Now().UnixMilli()}); err != nil {
			return err
		}
		l, err = w.ResourceLease(l.ID)
		if err != nil {
			return err
		}
		if err := w.PutCopyLease(copy, 0); err != nil {
			return err
		}
		if err := w.PutAgent(ref, 0); err != nil {
			return err
		}
		claim := AgentClaim{Lease: l}
		if err := f.s.MarkAgentRunning(f.ctx, w, claim, 0); !errors.Is(err, store.ErrBotConflict) {
			t.Fatalf("unanchored job marked running: %v", err)
		}
		seq, err := w.SealAgentLaunch(ref.ID, ref.RuntimeEpoch)
		if err != nil {
			return err
		}
		stale := claim
		stale.Lease.RuntimeEpoch++
		if err := f.s.MarkAgentRunning(f.ctx, w, stale, seq); !errors.Is(err, store.ErrBotConflict) {
			t.Fatalf("stale owner marked running: %v", err)
		}
		bridge := f.s.bot
		f.s.bot = nil
		err = f.s.MarkAgentRunning(f.ctx, w, claim, seq)
		f.s.bot = bridge
		if !errors.Is(err, botchat.ErrDenied) {
			t.Fatalf("launch without P3 authority: %v", err)
		}
		return f.s.MarkAgentRunning(f.ctx, w, claim, seq)
	})
	j, err := f.s.job(f.ctx, r.TaskID)
	if err != nil || j.State != StateRunning {
		t.Fatalf("anchored task not running: %+v %v", j, err)
	}
	copy, err = f.st.CopyLease(f.ctx, copy.ID)
	if err != nil {
		t.Fatal(err)
	}
	result := &guestwork.Result{Changes: 1, Summary: "Corrected spelling"}
	f.write(func(w *store.Writer) error {
		copy.State, copy.BaseManifestDigest = "ready", "base-manifest"
		if err := w.PutCopyLease(copy, copy.Version); err != nil {
			return err
		}
		a, err := w.Agent(ref.ID)
		if err != nil {
			return err
		}
		a.State, a.ACPSessionID, a.SessionIncarnation = "ready", "state-acp", 1
		if err := w.PutAgent(a, a.Version); err != nil {
			return err
		}
		if err := f.s.FinishAgentWork(f.ctx, w, l, DeliveryEntry{}, result); !errors.Is(err, store.ErrBotConflict) {
			t.Fatalf("task finished with no candidate: %v", err)
		}
		p := store.Checkpoint{CopyID: copy.ID, RuntimeEpoch: a.RuntimeEpoch, CandidateRev: copy.CandidateRev,
			ManifestDigest: strings.Repeat("a", 64), Paths: []string{"readme.md"}, ObservedAt: time.Now().UnixMilli()}
		p.Seq, err = w.RecordCheckpoint(p)
		if err != nil {
			return err
		}
		candidate, err := WriteStoreCandidateIntent(w, DeliveryEntry{MergeCandidate: store.MergeCandidate{TaskID: a.TaskID,
			ProjectID: a.ProjectID, CopyID: a.CopyID, Revision: p.CandidateRev, RuntimeEpoch: a.RuntimeEpoch,
			ManifestDigest: strings.Repeat("b", 64), State: MergeQueued}}, p)
		if err != nil {
			return err
		}
		wrong := candidate
		wrong.ManifestDigest = "wrong-manifest"
		if err := f.s.FinishAgentWork(f.ctx, w, l, wrong, result); !errors.Is(err, store.ErrBotConflict) {
			t.Fatalf("task finished with mismatched evidence: %v", err)
		}
		return f.s.FinishAgentWork(f.ctx, w, l, candidate, result)
	})
	j, err = f.s.job(f.ctx, r.TaskID)
	if err != nil || j.State != StateDone {
		t.Fatalf("verified candidate did not finish the task: %+v %v", j, err)
	}
	if live, err := f.st.ActiveResourceLeases(f.ctx); err != nil || len(live) != 1 || live[0].ID != l.ID {
		t.Fatalf("finishing before drain unexpectedly released resources: %+v %v", live, err)
	}
}
