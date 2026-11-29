package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/autowork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/eventlog"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

// Seed an already completed first revision through Store's public writers. No
// production repository, ACP process or model is involved in this fixture.
func seedAgentRework(t *testing.T, log *eventlog.Log) (agentReworkClaim, store.BotReworkIntent) {
	t.Helper()
	return seedAgentReworkSource(t, log, store.MergeCandidate{SourceBaseOID: "old-base", CandidateOID: "old-oid", SourceTreeOID: "old-tree", ManifestDigest: "old-manifest"}, "fixed-target", "", nil)
}

func seedAgentReworkSource(t *testing.T, log *eventlog.Log, git store.MergeCandidate, target, physicalKey string, ownerAdmission func(*store.Writer, store.BotReworkRequest, store.MergeCandidate, store.Conversation) (store.BotReworkIntent, error)) (agentReworkClaim, store.BotReworkIntent) {
	t.Helper()
	ctx := t.Context()
	deadline := time.Now().Add(time.Hour)
	now := time.Now().UnixMilli()
	approvalFixture := physicalKey != ""
	if !approvalFixture {
		physicalKey = "repo"
	}
	pool := store.PoolState{Binding: store.PoolBinding{PoolID: "pool", Source: store.PoolProvider, SourceRef: "slot", BindingRevision: 1}, Label: "fixture", Configured: 2, Effective: 2}
	a := store.AgentRef{ID: "agent", TaskID: "task", ProjectID: "proj", CopyID: "copy", ConversationID: "child", DelegationID: "grant", HelperID: "codex", AdapterVersion: "fixture", Pool: pool.Binding, ACPSessionID: "original-acp", RuntimeEpoch: 1, SessionIncarnation: 1, State: "ready"}
	var i store.BotReworkIntent
	_, err := log.Write(ctx, func(w *store.Writer) error {
		appendEvent := func(e event.Event) error { _, err := w.Append(e); return err }
		if err := appendEvent(event.New(event.ProjectPut, event.ActorUser, "", event.ProjectPayload{ProjectID: a.ProjectID, Name: "Fixture"})); err != nil {
			return err
		}
		if err := w.EnableBotChat(); err != nil {
			return err
		}
		if err := w.EnableBotAgents(); err != nil {
			return err
		}
		bot, err := w.BotForProject(a.ProjectID)
		if err != nil {
			return err
		}
		a.BotID = bot.ID
		main, err := w.BotMainConversation(bot.ID)
		if err != nil {
			return err
		}
		root, _, err := w.AppendBotMessage(event.New(event.MessageUser, event.ActorUser, main.ThreadID, event.MessagePayload{MessageID: "root", Content: "Original task"}), event.BotMessageRoutedPayload{ConversationID: main.ID, MessageID: "root", From: "user", Origin: "user", Kind: "chat", Routes: []event.BotRoute{{Recipient: "bot:" + bot.ID, Authority: "instruction"}}})
		if err != nil {
			return err
		}
		task := event.New(event.TaskCreated, event.ActorSupervisor, main.ThreadID, event.TaskCreatedPayload{ProjectID: a.ProjectID, Title: "Fixture", Kind: event.TaskKindCode, Status: event.TaskPlanned})
		task.TaskID = a.TaskID
		if err := appendEvent(task); err != nil {
			return err
		}
		if _, err := w.Tx().Exec(`INSERT INTO auto_work(id,project_id,thread_id,topic_id,first_seq,goal,verify,epoch,model,state,created_at,helper) VALUES(?,?,?,'',?,'goal','verify','dir-epoch','model','queued',?,'codex')`, a.TaskID, a.ProjectID, main.ThreadID, root, now); err != nil {
			return err
		}
		_, _, err = w.AppendBotMessage(event.New(event.MessageAssistant, event.ActorSupervisor, main.ThreadID, event.MessagePayload{MessageID: "delegated", Content: "brief"}), event.BotMessageRoutedPayload{ConversationID: main.ID, MessageID: "delegated", From: "bot:" + bot.ID, Origin: "bot", Kind: "delegate", QuoteID: "root"})
		if err != nil {
			return err
		}
		scope := json.RawMessage(`{"paths":["src"]}`)
		policy := json.RawMessage(`{"auto_merge":false}`)
		if approvalFixture {
			objects := []botchat.ObjectRef{{Type: botchat.ObjectProject, ID: a.ProjectID}}
			ops := []botchat.Operation{botchat.OpExecute, botchat.OpAutoMerge}
			allowed := botchat.Scope{Objects: objects, Operations: ops}
			project := botchat.ProjectScope{ProjectID: a.ProjectID, Scope: botchat.Scope{Objects: objects, Operations: append([]botchat.Operation{botchat.OpDelegate}, ops...)}}
			epoch := autowork.BotDirectoryEpoch("dir-epoch")
			scope, err = json.Marshal(allowed)
			if err != nil {
				return err
			}
			policy, err = json.Marshal(map[string]any{
				"AutoMerge": true, "Targets": objects, "Scope": allowed,
				"Turn": botchat.Turn{BotID: bot.ID, ProjectID: a.ProjectID, Mode: botchat.ModeChat, Generation: root, PermVersion: bot.PermVersion, DirectoryEpoch: epoch, InstructionIDs: []string{"root"}, GrantIDs: []string{"root"}},
				"Root": botchat.Grant{ID: "root", Kind: botchat.GrantUserMessage, BotID: bot.ID, SourceSeq: root, ExpiresAt: deadline, Scope: project,
					User: &botchat.UserMessageGrant{RootID: "root", DeliveryID: "root", Delivery: botchat.Delivery{Actor: botchat.Actor{Kind: botchat.ActorUser, ID: "user"}, Recipient: botchat.Actor{Kind: botchat.ActorBot, ID: bot.ID}, Route: botchat.RouteDirect, Kind: botchat.KindChat}}},
				"Directory": botchat.DirectoryGrant{Epoch: epoch, Active: true, Scope: project},
			})
			if err != nil {
				return err
			}
		}
		if err := appendEvent(event.New(event.BotDelegationPut, event.ActorSystem, main.ThreadID, event.BotDelegationPayload{DelegationID: a.DelegationID, MessageID: "delegated", Issuer: "bot:" + bot.ID, Assignee: "helper:codex", BotID: bot.ID, ProjectID: a.ProjectID, SourceKind: "user_grant", SourceSeq: root, Scope: scope, ExpiresAt: deadline.UnixMilli(), Revision: 1, State: "active"})); err != nil {
			return err
		}
		if err := appendEvent(event.New(event.BotAutoWorkAssigned, event.ActorSystem, main.ThreadID, event.BotAutoWorkAssignedPayload{TaskID: a.TaskID, BotID: bot.ID, DelegationID: a.DelegationID, Policy: policy})); err != nil {
			return err
		}
		if err := w.MarkBotAgentWork(a.TaskID); err != nil {
			return err
		}
		if err := appendEvent(event.New(event.ThreadCreated, event.ActorSystem, "child-thread", event.ThreadCreatedPayload{Title: "Child", Kind: event.KindBotAgent, ProjectID: a.ProjectID})); err != nil {
			return err
		}
		if err := appendEvent(event.New(event.BotConversationPut, event.ActorSystem, "child-thread", event.BotConversationPutPayload{ConversationID: a.ConversationID, BotID: bot.ID, Kind: "agent", ParentID: main.ID, SubjectID: a.TaskID, Members: []string{"agent:" + a.ID, "bot:" + bot.ID, "user"}})); err != nil {
			return err
		}
		if err := w.PutQuotaPool(pool, 0); err != nil {
			return err
		}
		pool, err = w.QuotaPool(pool.Binding.PoolID)
		if err != nil {
			return err
		}
		lim := store.ResourceLimits{MachineSlots: 2, BotMaxParallel: 2, PoolVersion: pool.Version, Now: now}
		lease := store.ResourceLease{ID: "old-lease", Kind: store.WorkExecution, TaskID: a.TaskID, BotID: bot.ID, ProjectID: a.ProjectID, Pool: pool.Binding, RuntimeEpoch: 1}
		if err := w.AcquireResourceLease(lease, lim); err != nil {
			return err
		}
		cp := store.CopyLease{ID: a.CopyID, TaskID: a.TaskID, AgentID: a.ID, ProjectID: a.ProjectID, PhysicalKey: physicalKey, DirectoryEpoch: "dir-epoch", Mode: store.CopyIsolatedRW, State: "active", TargetRef: "refs/heads/main", SourceBaseOID: git.SourceBaseOID, BaseManifestDigest: "old-manifest", RuntimeEpoch: 1, CandidateRev: 1}
		if err := w.PutCopyLease(cp, 0); err != nil {
			return err
		}
		if err := w.PutAgent(a, 0); err != nil {
			return err
		}
		ck, err := w.RecordCheckpoint(store.Checkpoint{CopyID: cp.ID, RuntimeEpoch: 1, CandidateRev: 1, ManifestDigest: "old-checkpoint", Paths: []string{"result.txt"}, ObservedAt: now})
		if err != nil {
			return err
		}
		c := store.MergeCandidate{TaskID: a.TaskID, ProjectID: a.ProjectID, CopyID: cp.ID, Revision: 1, RuntimeEpoch: 1, TargetRef: cp.TargetRef, BranchRef: "refs/heads/sous/task", SourceBaseOID: cp.SourceBaseOID, CandidateOID: git.CandidateOID, SourceTreeOID: git.SourceTreeOID, ManifestDigest: git.ManifestDigest, SourceCheckpointSeq: ck, State: "branch_intended"}
		change := func(extra store.MergeQueueChange) error {
			q, err := w.MergeQueue(c.ProjectID)
			if err != nil {
				return err
			}
			extra.Entries = []store.MergeCandidate{c}
			if _, err = w.ApplyMergeQueueChange(c.ProjectID, q.Version, extra); err != nil {
				return err
			}
			c, err = w.MergeCandidate(c.TaskID, c.Revision)
			return err
		}
		if err := change(store.MergeQueueChange{}); err != nil {
			return err
		}
		c.State, c.ReadySeq = "queued", c.Version
		proof := store.PublishEvidence{TaskID: c.TaskID, CandidateRev: 1, RuntimeEpoch: 1, IntentSeq: c.Version, Kind: "branch", Outcome: "applied", ObservedResultOID: c.CandidateOID, ObservedResultTreeOID: c.SourceTreeOID, ManifestDigest: c.ManifestDigest, EvidenceID: "branch-proof", ObservedAt: now}
		if err := change(store.MergeQueueChange{Evidence: &proof}); err != nil {
			return err
		}
		c.State = "reviewing"
		if err := change(store.MergeQueueChange{}); err != nil {
			return err
		}
		c.State = "blocked"
		if err := change(store.MergeQueueChange{Todo: &store.MergeTodo{TaskID: c.TaskID, Revision: 1, Code: "review_failed"}}); err != nil {
			return err
		}
		a, err = w.Agent(a.ID)
		if err != nil {
			return err
		}
		a.State = "ended"
		if err := w.PutAgent(a, a.Version); err != nil {
			return err
		}
		oldExit := fmt.Sprintf("vm-fence:%s:%d:%s", a.ID, a.RuntimeEpoch, lease.ID)
		if err := w.ReleaseResourceLease(store.LeaseRelease{LeaseID: lease.ID, RuntimeEpoch: 1, Kind: "exited", EvidenceID: oldExit}); err != nil {
			return err
		}
		if _, err := w.Tx().Exec(`UPDATE auto_work SET state='done' WHERE id=?`, a.TaskID); err != nil {
			return err
		}
		if approvalFixture {
			done := event.New(event.TaskStatus, event.ActorSupervisor, main.ThreadID, event.TaskStatusPayload{From: event.TaskPlanned, To: event.TaskDone})
			done.TaskID = a.TaskID
			if err := appendEvent(done); err != nil {
				return err
			}
		}
		a, err = w.Agent(a.ID)
		if err != nil {
			return err
		}
		cp, err = w.CopyLease(cp.ID)
		if err != nil {
			return err
		}
		cp.State = "retained"
		if err := w.PutCopyLease(cp, cp.Version); err != nil {
			return err
		}
		cp, err = w.CopyLease(cp.ID)
		if err != nil {
			return err
		}
		r := store.BotReworkRequest{TaskID: a.TaskID, LeadBotID: bot.ID, SourceRev: 1, SourceVersion: c.Version, TurnNo: 1, ToolStepKey: "step", RequestHash: "request-hash", TargetOID: target, Instruction: "fix this candidate", SourceSeq: c.Version, PriorLeaseID: lease.ID, DrainEvidenceID: oldExit, ExpectedAgentVersion: a.Version, ExpectedCopyVersion: cp.Version}
		if ownerAdmission != nil {
			i, err = ownerAdmission(w, r, c, main)
		} else {
			i, _, err = w.AcceptBotRework(r, now)
		}
		if err != nil {
			return err
		}
		lease.ID, lease.AgentID, lease.RuntimeEpoch = "new-lease", a.ID, 2
		i, err = w.ClaimBotRework(i.TaskID, i.IntentSeq, i.Version, lease, lim)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return agentReworkClaim{IntentSeq: i.IntentSeq, NextRev: i.NextRev, PreviousEpoch: i.SourceEpoch, Epoch: i.RuntimeEpoch, Incarnation: i.SessionIncarnation, AgentID: i.AgentID, SessionID: a.ACPSessionID, LeaseID: i.LeaseID, DirectoryIdentity: "directory", DirectoryEpoch: i.DirectoryEpoch, ScopeDigest: "scope", Instruction: i.Instruction, Deadline: deadline, Combination: autowork.ReworkCombination{HostRunner: "host", GuestRunner: "guest", Helper: "codex", Adapter: "fixture", CLI: "cli", Source: "source", Binding: "binding"},
		Pin: autowork.ReworkSourcePin{TaskID: i.TaskID, ProjectID: i.ProjectID, CopyID: i.CopyID, BranchRef: i.BranchRef, TargetRef: i.TargetRef, CandidateOID: i.SourceOID, ManifestDigest: i.SourceManifest, TargetOID: i.TargetOID, Revision: i.SourceRev, Version: i.SourceVersion, CheckpointSeq: i.SourceCheckpointSeq}}, i
}

func TestAgentReworkStoreActivationRollbackAndReplay(t *testing.T) {
	t.Run("processed ACP terminal", func(t *testing.T) { testAgentReworkStoreActivation(t, true) })
	t.Run("unprocessed terminal", func(t *testing.T) { testAgentReworkStoreActivation(t, false) })
}

func testAgentReworkStoreActivation(t *testing.T, processed bool) {
	t.Helper()
	ctx := t.Context()
	p := filepath.Join(t.TempDir(), "rework.db")
	st, err := store.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	log := eventlog.New(st, event.NewBus())
	c, i := seedAgentRework(t, log)
	scopeDigest := c.ScopeDigest
	ledger := storeAgentReworkLedger{log: log, authorize: func(_ context.Context, w *store.Writer, i store.BotReworkIntent, _ botchat.Stage) (autowork.ReworkJobAuthority, error) {
		a, err := w.Agent(i.AgentID)
		return autowork.ReworkJobAuthority{AgentJobAuthority: autowork.AgentJobAuthority{Identity: c.DirectoryIdentity, Epoch: c.DirectoryEpoch, ExpiresAt: c.Deadline, Agent: a}, ScopeDigest: scopeDigest}, err
	}}
	if err := ledger.Check(ctx, c, reworkPrepare); err != nil {
		t.Fatal(err)
	}
	f := &fakeRework{}
	prep, err := f.Prepare(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	session, err := f.Load(ctx, c, prep)
	if err != nil {
		t.Fatal(err)
	}
	proof := session.LoadProof()
	key := fmt.Sprintf("rework:%d", c.IntentSeq)
	// Store rejects this nonempty ID at AdvanceBotRework, after the copy and
	// agent writes. Exercise ReservePrompt itself so it must propagate the error.
	badProof := proof
	badProof.EvidenceID = "invalid evidence key"
	if ok, err := ledger.ReservePrompt(ctx, c, badProof); ok || !errors.Is(err, store.ErrBotConflict) {
		t.Fatalf("invalid evidence: fresh=%t, err=%v", ok, err)
	}
	if got, err := st.BotRework(ctx, i.TaskID, i.IntentSeq); err != nil || got != i {
		t.Fatalf("rollback retained change: %+v %v", got, err)
	}
	if got, err := st.CopyLease(ctx, c.Pin.CopyID); err != nil || got.RuntimeEpoch != c.PreviousEpoch || got.CheckpointSeq != c.Pin.CheckpointSeq {
		t.Fatalf("rollback changed copy: %+v %v", got, err)
	}
	if got, err := st.Agent(ctx, c.AgentID); err != nil || got.RuntimeEpoch != c.PreviousEpoch || got.Version != i.ExpectedAgentVersion || got.State != "ended" {
		t.Fatalf("rollback changed agent: %+v %v", got, err)
	}
	if state, err := ledger.PromptState(ctx, c, key); err != nil || state != reworkPromptAbsent {
		t.Fatalf("rollback left a prompt: %v %v", state, err)
	}
	if ok, err := ledger.ReservePrompt(ctx, c, proof); err != nil || !ok {
		t.Fatalf("reserve: %t %v", ok, err)
	}
	if got, err := st.CopyLease(ctx, c.Pin.CopyID); err != nil || got.RuntimeEpoch != c.Epoch || got.CandidateRev != c.NextRev || got.CheckpointSeq != 0 {
		t.Fatalf("activation copy: %+v %v", got, err)
	}
	if got, err := st.Agent(ctx, c.AgentID); err != nil || got.TaskID != i.TaskID || got.CopyID != i.CopyID || got.ACPSessionID != c.SessionID || got.SessionIncarnation != c.Incarnation || got.RuntimeEpoch != c.Epoch {
		t.Fatalf("activation changed agent identity: %+v %v", got, err)
	}
	if _, err := log.Write(ctx, func(w *store.Writer) error {
		src, err := w.MergeCandidate(i.TaskID, i.SourceRev)
		if err != nil || src.Version != i.SourceVersion || src.CandidateOID != i.SourceOID || src.SourceCheckpointSeq != i.SourceCheckpointSeq {
			return fmt.Errorf("activation changed source: %+v %v", src, err)
		}
		var digest string
		if err := w.Tx().QueryRowContext(ctx, `SELECT json_extract(record,'$.ManifestDigest') FROM bot_agent_checkpoints WHERE seq=? AND copy_id=?`, i.SourceCheckpointSeq, i.CopyID).Scan(&digest); err != nil || digest != "old-checkpoint" {
			return fmt.Errorf("activation lost old checkpoint: digest=%q err=%v", digest, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	st, err = store.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	ledger.log = eventlog.New(st, event.NewBus())
	if _, err := ledger.log.Write(ctx, func(w *store.Writer) error {
		if err := w.EnableBotChat(); err != nil {
			return err
		}
		return w.EnableBotAgents()
	}); err != nil {
		t.Fatal(err)
	}
	if err := runAgentRework(ctx, c, ledger, f, func(autowork.ReworkCombination) bool { return true }); !errors.Is(err, errReworkPromptUnknown) || f.sends != 0 || f.loads != 1 || f.prepares != 1 {
		t.Fatalf("reopen repeated external work: %v prepares=%d loads=%d sends=%d", err, f.prepares, f.loads, f.sends)
	}
	if ok, err := ledger.ReservePrompt(ctx, c, proof); err != nil || ok {
		t.Fatalf("reserved key granted twice: %t %v", ok, err)
	}
	if err := ledger.Check(ctx, c, reworkDispatch); err != nil {
		t.Fatal(err)
	}
	scopeDigest = "changed-scope"
	if err := ledger.Check(ctx, c, reworkDispatch); !errors.Is(err, botchat.ErrStaleVersion) {
		t.Fatalf("dispatch accepted changed scope: %v", err)
	}
	scopeDigest = c.ScopeDigest
	staleClaim := c
	staleClaim.Pin.Version--
	if err := ledger.Check(ctx, staleClaim, reworkDispatch); !errors.Is(err, botchat.ErrStaleVersion) {
		t.Fatalf("dispatch accepted stale source pin: %v", err)
	}
	if _, err := ledger.log.Write(ctx, func(w *store.Writer) error {
		p, err := w.AgentPromptByKey(c.AgentID, key)
		if err != nil {
			return err
		}
		if processed {
			return w.CompleteProcessedAgentPrompt(p)
		}
		return w.SetAgentPromptState(p.AgentID, p.TurnNo, p.RuntimeEpoch, p.Version, "done")
	}); err != nil {
		t.Fatal(err)
	}
	turn, err := st.AgentPromptByKey(ctx, c.AgentID, key)
	if err != nil {
		t.Fatal(err)
	}
	d := agentReworkDrain{IntentSeq: c.IntentSeq, Epoch: c.Epoch, Incarnation: c.Incarnation, DrainSeq: turn.Version, AgentID: c.AgentID, SessionID: c.SessionID, LeaseID: c.LeaseID}
	old := d
	old.Epoch = c.PreviousEpoch
	if err := ledger.RecordDrain(ctx, c, old); !errors.Is(err, botchat.ErrStaleVersion) {
		t.Fatalf("accepted old generation: %v", err)
	}
	wantState, wantErr := reworkPromptDrained, error(nil)
	if !processed {
		wantState, wantErr = reworkPromptReserved, errReworkPromptUnknown
	}
	if err := ledger.RecordDrain(ctx, c, d); !errors.Is(err, wantErr) {
		t.Fatalf("collect terminal: got %v, want %v", err, wantErr)
	}
	if state, err := ledger.PromptState(ctx, c, key); err != nil || state != wantState {
		t.Fatalf("terminal state: got %v, want %v; err=%v", state, wantState, err)
	}
	if got, err := st.BotRework(ctx, i.TaskID, i.IntentSeq); err != nil || got.State != store.BotReworkRunning {
		t.Fatalf("ACP terminal advanced past execution: %+v %v", got, err)
	}
}
