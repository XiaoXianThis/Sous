//go:build cgo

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
	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/eventlog"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

var errFixtureLostWritebackSettlement = errors.New("fixture: process stopped before settling target writeback")

type cutWritebackStore struct{ agentMergeStore }

func (d cutWritebackStore) WriteMergeQueue(ctx context.Context, project string, version int64, change autowork.DeliveryQueueChange) (int64, error) {
	if len(change.Entries) == 1 && (change.Entries[0].State == autowork.MergeApplied || change.Entries[0].State == autowork.MergeUncertain) {
		return 0, errFixtureLostWritebackSettlement
	}
	return d.agentMergeStore.WriteMergeQueue(ctx, project, version, change)
}

type cutWritebackHost struct {
	autowork.DeliveryBackend
	applyGit bool
	calls    int
}

func (h *cutWritebackHost) ApplyDelivery(ctx context.Context, e autowork.DeliveryEntry, p autowork.PreparedDelivery) error {
	h.calls++
	if !h.applyGit {
		// Invoked by the second authority Writer, after consumption has
		// committed in the first Writer, but without mutating any Git state.
		return errFixtureLostWritebackSettlement
	}
	return h.DeliveryBackend.ApplyDelivery(ctx, e, p)
}

const recoveryNoticeAgent = "recovery-recipient"

func assertReworkWritebackRecovery(t *testing.T, log *eventlog.Log, i store.BotReworkIntent, a store.ManualMergeApproval, home, before string,
	git func(...string) string, newHost func(*eventlog.Log) autowork.DeliveryBackend, host autowork.DeliveryBackend, applyGit bool) {
	t.Helper()
	ctx := t.Context()
	if _, err := log.Write(ctx, func(w *store.Writer) error { return seedRecoveryNoticeAgent(ctx, w, i) }); err != nil {
		t.Fatal(err)
	}
	crashHost := &cutWritebackHost{DeliveryBackend: host, applyGit: applyGit}
	crashed := autowork.NewMergeQueue(cutWritebackStore{agentMergeStore{log: log}}, crashHost)
	if ran, err := crashed.RunNext(ctx, i.ProjectID); !ran || !errors.Is(err, errFixtureLostWritebackSettlement) || crashHost.calls != 1 {
		t.Fatalf("target writeback crash cut: ran=%v err=%v calls=%d", ran, err, crashHost.calls)
	}
	view, err := log.Store.MergeQueue(ctx, i.ProjectID)
	if err != nil || len(view.Entries) != 1 || view.Entries[0].State != autowork.MergeApplying {
		t.Fatalf("did not persist the pre-effect apply intent: %+v %v", view, err)
	}
	intent := view.Entries[0]
	wantTip, wantReflog := i.TargetOID, before
	if applyGit {
		wantTip, wantReflog = intent.ExpectedResultOID, intent.ExpectedResultOID+"\n"+before
	}
	assertGit := func() {
		t.Helper()
		if git("rev-parse", i.TargetRef) != wantTip || git("reflog", "show", "--format=%H", i.TargetRef) != wantReflog {
			t.Fatal("target ref or reflog disagrees with the one allowed effect")
		}
	}
	assertFacts := func(log *eventlog.Log, settled bool) {
		t.Helper()
		_, err := log.Write(ctx, func(w *store.Writer) error {
			used, err := w.ManualMergeApproval(a.ID)
			if err != nil || used.ConsumedBy != fmt.Sprintf("%s:%d", i.TaskID, i.NextRev) {
				return fmt.Errorf("approval was not durably consumed: %+v %v", used, err)
			}
			proof, err := w.MergePublishEvidence(i.TaskID, i.NextRev, intent.Version)
			if settled && applyGit {
				if err != nil || proof.ObservedResultOID != wantTip || proof.ObservedResultTreeOID != intent.CandidateTreeOID || proof.Outcome != "applied" {
					return fmt.Errorf("missing exact target observation: %+v %v", proof, err)
				}
			} else if !errors.Is(err, store.ErrNotFound) {
				return fmt.Errorf("unexpected writeback receipt: %+v %v", proof, err)
			}
			counts := []struct {
				typ  event.Type
				want int
			}{{event.BotAgentMergeApprovalUsed, 1}, {event.BotAgentMergeNotified, 0}}
			if settled && applyGit {
				counts[1].want = 1
			}
			for _, c := range counts {
				var count int
				if err := w.Tx().QueryRowContext(ctx, `SELECT COUNT(*) FROM events WHERE task_id=? AND type=?`, i.TaskID, c.typ).Scan(&count); err != nil || count != c.want {
					return fmt.Errorf("%s events=%d want=%d (%v)", c.typ, count, c.want, err)
				}
			}
			var count int
			if err := w.Tx().QueryRowContext(ctx, `SELECT COUNT(*) FROM events WHERE task_id=? AND type=? AND json_extract(payload,'$.IntentSeq')=?`, i.TaskID, event.BotAgentPublishSeen, intent.Version).Scan(&count); err != nil || count != counts[1].want {
				return fmt.Errorf("target receipts=%d want=%d (%v)", count, counts[1].want, err)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		id, err := log.Store.MergeAgentNotice(ctx, i.TaskID, i.NextRev, recoveryNoticeAgent)
		if settled && applyGit {
			if err != nil || id == "" {
				t.Fatalf("missing recipient notification: %s %v", id, err)
			}
		} else if !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("unexpected recipient notification: %s %v", id, err)
		}
	}
	assertGit()
	assertFacts(log, false)
	if err := log.Store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := store.Open(filepath.Join(home, "rework.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	freshLog := eventlog.New(reopened, event.NewBus())
	if _, err := freshLog.Write(ctx, func(w *store.Writer) error {
		if err := w.EnableBotChat(); err != nil {
			return err
		}
		return w.EnableBotAgents()
	}); err != nil {
		t.Fatal(err)
	}
	assertFacts(freshLog, false)
	recoveryHost := &cutWritebackHost{DeliveryBackend: newHost(freshLog)}
	queue := autowork.NewMergeQueue(agentMergeStore{log: freshLog}, recoveryHost)
	if err := queue.RecoverProject(ctx, i.ProjectID); err != nil {
		t.Fatal(err)
	}
	assertGit()
	assertFacts(freshLog, true)
	wantState := autowork.MergeUncertain
	if applyGit {
		wantState = autowork.MergeApplied
	}
	view, err = reopened.MergeQueue(ctx, i.ProjectID)
	if err != nil || len(view.Entries) != 1 || view.Entries[0].State != wantState {
		t.Fatalf("recovered state: %+v %v", view, err)
	}
	last, err := reopened.LastSeq(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := queue.RecoverProject(ctx, i.ProjectID); err != nil {
		t.Fatal(err)
	}
	if ran, err := queue.RunNext(ctx, i.ProjectID); ran || err != nil || recoveryHost.calls != 0 {
		t.Fatalf("recovery permitted an apply replay: %v %v calls=%d", ran, err, recoveryHost.calls)
	}
	if after, err := reopened.LastSeq(ctx); err != nil || after != last {
		t.Fatalf("repeated recovery appended events: %d -> %d (%v)", last, after, err)
	}
	assertGit()
	assertFacts(freshLog, true)
}

func seedRecoveryNoticeAgent(ctx context.Context, w *store.Writer, i store.BotReworkIntent) error {
	source, err := w.Agent(i.AgentID)
	if err != nil {
		return err
	}
	pool, err := w.QuotaPool(source.Pool.PoolID)
	if err != nil {
		return err
	}
	lead, err := w.BotMainConversation(source.BotID)
	if err != nil {
		return err
	}
	const task, thread, conv, copyID = "recovery-sibling", "recovery-sibling-thread", "recovery-sibling-conv", "recovery-sibling-copy"
	appendEvent := func(e event.Event) error { _, err := w.Append(e); return err }
	e := event.New(event.TaskCreated, event.ActorSupervisor, lead.ThreadID, event.TaskCreatedPayload{ProjectID: i.ProjectID, Title: "Sibling receiver", Kind: event.TaskKindCode, Status: event.TaskPlanned})
	e.TaskID = task
	if err := appendEvent(e); err != nil {
		return err
	}
	now := time.Now().UnixMilli()
	// This fixture seeds the pre-existing auto_work row the same way as the
	// producer fixture. Agent, lease, conversation and notices use Writers.
	if _, err := w.Tx().ExecContext(ctx, `INSERT INTO auto_work(id,project_id,thread_id,topic_id,first_seq,goal,verify,epoch,model,state,created_at,helper) VALUES(?,?,?,'',?,'goal','verify',?,'model','queued',?,?)`, task, i.ProjectID, lead.ThreadID, i.SourceSeq, i.DirectoryEpoch, now, source.HelperID); err != nil {
		return err
	}
	original, err := w.BotDelegation(source.DelegationID)
	if err != nil {
		return err
	}
	const delegationID, messageID = "recovery-sibling-delegation", "recovery-sibling-brief"
	if _, _, err := w.AppendBotMessage(event.New(event.MessageAssistant, event.ActorSupervisor, lead.ThreadID, event.MessagePayload{MessageID: messageID, Content: "Sibling brief"}), event.BotMessageRoutedPayload{ConversationID: lead.ID, MessageID: messageID, From: "bot:" + source.BotID, Origin: "bot", Kind: "delegate"}); err != nil {
		return err
	}
	delegation := original.BotDelegationPayload
	delegation.DelegationID, delegation.MessageID, delegation.Revision = delegationID, messageID, 1
	if err := appendEvent(event.New(event.BotDelegationPut, event.ActorSystem, lead.ThreadID, delegation)); err != nil {
		return err
	}
	if err := appendEvent(event.New(event.BotAutoWorkAssigned, event.ActorSystem, lead.ThreadID, event.BotAutoWorkAssignedPayload{TaskID: task, BotID: source.BotID, DelegationID: delegationID, Policy: json.RawMessage(`{}`)})); err != nil {
		return err
	}
	if err := w.MarkBotAgentWork(task); err != nil {
		return err
	}
	if err := appendEvent(event.New(event.ThreadCreated, event.ActorSystem, thread, event.ThreadCreatedPayload{Title: "Sibling receiver", Kind: event.KindBotAgent, ProjectID: i.ProjectID})); err != nil {
		return err
	}
	if err := appendEvent(event.New(event.BotConversationPut, event.ActorSystem, thread, event.BotConversationPutPayload{ConversationID: conv, BotID: source.BotID, Kind: "agent", ParentID: lead.ID, SubjectID: task, Members: []string{"agent:" + recoveryNoticeAgent, "bot:" + source.BotID, "user"}})); err != nil {
		return err
	}
	lease := store.ResourceLease{ID: "recovery-sibling-lease", Kind: store.WorkExecution, TaskID: task, BotID: source.BotID, ProjectID: i.ProjectID, Pool: pool.Binding, RuntimeEpoch: 1}
	if err := w.AcquireResourceLease(lease, store.ResourceLimits{MachineSlots: 2, BotMaxParallel: 2, PoolVersion: pool.Version, Now: now}); err != nil {
		return err
	}
	if err := w.PutCopyLease(store.CopyLease{ID: copyID, TaskID: task, AgentID: recoveryNoticeAgent, ProjectID: i.ProjectID, PhysicalKey: "recovery-peer", DirectoryEpoch: i.DirectoryEpoch, Mode: store.CopySharedRO, State: "active", BaseManifestDigest: "peer-manifest", RuntimeEpoch: 1}, 0); err != nil {
		return err
	}
	return w.PutAgent(store.AgentRef{ID: recoveryNoticeAgent, TaskID: task, ProjectID: i.ProjectID, CopyID: copyID, ConversationID: conv, DelegationID: delegationID, HelperID: source.HelperID, BotID: source.BotID, AdapterVersion: "fixture", Pool: pool.Binding, ACPSessionID: "sibling-session", RuntimeEpoch: 1, SessionIncarnation: 1, State: "ready"}, 0)
}
