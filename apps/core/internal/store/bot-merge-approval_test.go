package store

import (
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
)

func mergeApprovalFixture(c MergeCandidate, at int64) ManualMergeApproval {
	return ManualMergeApproval{ID: "approval", ProjectID: c.ProjectID, TaskID: c.TaskID, Revision: c.Revision,
		TargetRef: c.TargetRef, TargetOID: c.ExpectedTargetOID, CandidateOID: c.CandidateOID, CandidateTreeOID: c.CandidateTreeOID, PolicyRev: 2, At: at}
}

func (f agentStoreFixture) blockForManualMergeApproval(t *testing.T, c MergeCandidate) MergeCandidate {
	t.Helper()
	c = f.reviewForMergePins(t, c)
	botWrite(t, f.st, func(w *Writer) error {
		c.State, c.CandidateTreeOID, c.ExpectedTargetOID = "blocked", "prepared-result-tree", "displayed-target"
		todo := MergeTodo{TaskID: c.TaskID, Revision: c.Revision, Code: "review_required", Reason: "needs_review"}
		if err := writeMergePinChange(w, c, nil, &todo); err != nil {
			return err
		}
		var err error
		c, err = w.MergeCandidate(c.TaskID, c.Revision)
		return err
	})
	return c
}

func TestBotManualMergeApprovalRequiresUserAndExactCandidate(t *testing.T) {
	f := newAgentStoreFixture(t)
	a := f.start(t, f.task(t, "p", "a", true))
	queued := f.deliveryCandidate(t, a)
	unblocked := mergeApprovalFixture(queued, f.now)
	unblocked.TargetOID, unblocked.CandidateTreeOID = "displayed-target", "prepared-result-tree"
	agentWriteError(t, f.st, ErrBotConflict, func(w *Writer) error { return w.RecordManualMergeApproval(unblocked) })
	c := f.blockForManualMergeApproval(t, queued)
	approved := mergeApprovalFixture(c, f.now)
	botWrite(t, f.st, func(w *Writer) error {
		ev := event.New(event.BotAgentMergeApproved, event.ActorSystem, "", approved)
		ev.TS, ev.TaskID = approved.At, approved.TaskID
		if _, err := w.Append(ev); !errors.Is(err, ErrBotConflict) {
			t.Fatalf("non-user approval: %v", err)
		}
		if _, err := w.ManualMergeApproval(approved.ID); !errors.Is(err, ErrNotFound) {
			t.Fatalf("rejected approval leaked: %v", err)
		}
		return nil
	})
	for _, tc := range []struct {
		name   string
		change func(*ManualMergeApproval)
	}{
		{"missing tree", func(a *ManualMergeApproval) { a.CandidateTreeOID = "" }},
		{"two result pins", func(a *ManualMergeApproval) { a.ManifestDigest = "manifest" }},
		{"wrong project", func(a *ManualMergeApproval) { a.ProjectID = "other" }},
		{"wrong revision", func(a *ManualMergeApproval) { a.Revision++ }},
		{"wrong commit", func(a *ManualMergeApproval) { a.CandidateOID = "other" }},
		{"wrong target", func(a *ManualMergeApproval) { a.TargetRef = "refs/heads/other" }},
		{"missing target tip", func(a *ManualMergeApproval) { a.TargetOID = "" }},
		{"different target tip with same tree", func(a *ManualMergeApproval) { a.TargetOID = "empty-commit-after-target" }},
		{"missing policy", func(a *ManualMergeApproval) { a.PolicyRev = 0 }},
		{"missing time", func(a *ManualMergeApproval) { a.At = 0 }},
		{"preconsumed", func(a *ManualMergeApproval) { a.ConsumedBy = "entry" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bad := approved
			tc.change(&bad)
			agentWriteError(t, f.st, ErrBotConflict, func(w *Writer) error { return w.RecordManualMergeApproval(bad) })
		})
	}
	if evs := botWrite(t, f.st, func(w *Writer) error { return w.RecordManualMergeApproval(approved) }); len(evs) != 1 || evs[0].Type != event.BotAgentMergeApproved || evs[0].Actor != event.ActorUser || evs[0].TS != approved.At {
		t.Fatalf("missing user approval audit: %+v", evs)
	}
	botWrite(t, f.st, func(w *Writer) error {
		changed := approved
		changed.PolicyRev++
		changed.CandidateTreeOID = "different-result-tree"
		for _, duplicate := range []ManualMergeApproval{approved, changed} {
			if err := w.RecordManualMergeApproval(duplicate); !errors.Is(err, ErrBotConflict) {
				t.Fatalf("reapproval can replace immutable decision: %v", err)
			}
		}
		if got, err := w.ManualMergeApproval(approved.ID); err != nil || got != approved {
			t.Fatalf("immutable approval changed: %+v %v", got, err)
		}
		return nil
	})
}

func TestBotManualMergeApprovalPinsPlainDirectoryManifest(t *testing.T) {
	f := newAgentStoreFixture(t)
	a := f.task(t, "p", "plain", true)
	c := MergeCandidate{TaskID: a.TaskID, ProjectID: a.ProjectID, CopyID: a.CopyID, Revision: 1,
		RuntimeEpoch: a.RuntimeEpoch, ManifestDigest: "plain-manifest", State: "queued"}
	botWrite(t, f.st, func(w *Writer) error {
		if err := w.AcquireResourceLease(f.lease(a, "plain-lease"), f.limits()); err != nil {
			return err
		}
		if err := w.PutCopyLease(CopyLease{ID: a.CopyID, TaskID: a.TaskID, AgentID: a.ID, ProjectID: a.ProjectID,
			PhysicalKey: "plain-source", DirectoryEpoch: "epoch", Mode: CopySerialRW, State: "active",
			BaseManifestDigest: "base-manifest", RuntimeEpoch: a.RuntimeEpoch, CandidateRev: c.Revision}, 0); err != nil {
			return err
		}
		var err error
		c.SourceCheckpointSeq, err = w.RecordCheckpoint(Checkpoint{CopyID: a.CopyID, RuntimeEpoch: a.RuntimeEpoch,
			CandidateRev: c.Revision, ManifestDigest: "plain-source", Paths: []string{"a.txt"}, ObservedAt: f.now})
		if err != nil {
			return err
		}
		return w.PutMergeCandidate(c, 0)
	})
	approval := mergeApprovalFixture(c, f.now)
	approval.ManifestDigest = c.ManifestDigest
	withTarget := approval
	withTarget.TargetOID = "git-target"
	agentWriteError(t, f.st, ErrBotConflict, func(w *Writer) error { return w.RecordManualMergeApproval(withTarget) })
	for _, digest := range []string{"", "different-manifest"} {
		bad := approval
		bad.ManifestDigest = digest
		agentWriteError(t, f.st, ErrBotConflict, func(w *Writer) error { return w.RecordManualMergeApproval(bad) })
	}
	botWrite(t, f.st, func(w *Writer) error {
		if err := w.RecordManualMergeApproval(approval); err != nil {
			return err
		}
		if got, err := w.ManualMergeApproval(approval.ID); err != nil || got != approval {
			t.Fatalf("plain directory approval not preserved: %+v %v", got, err)
		}
		return nil
	})
}

func TestPlainReviewRefreshConsumesOnlyExactInvalidation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "refresh.db")
	f := newAgentStoreFixtureAt(t, path)
	a := f.task(t, "p", "plain-refresh", true)
	c := MergeCandidate{TaskID: a.TaskID, ProjectID: a.ProjectID, CopyID: a.CopyID, Revision: 1, RuntimeEpoch: a.RuntimeEpoch, ManifestDigest: strings.Repeat("a", 64), State: "queued"}
	botWrite(t, f.st, func(w *Writer) error {
		if err := w.AcquireResourceLease(f.lease(a, "plain-refresh-lease"), f.limits()); err != nil {
			return err
		}
		if err := w.PutCopyLease(CopyLease{ID: a.CopyID, TaskID: a.TaskID, AgentID: a.ID, ProjectID: a.ProjectID, PhysicalKey: "plain-source", DirectoryEpoch: "epoch", Mode: CopySerialRW, State: "active", BaseManifestDigest: "base-manifest", RuntimeEpoch: a.RuntimeEpoch, CandidateRev: 1}, 0); err != nil {
			return err
		}
		var err error
		c.SourceCheckpointSeq, err = w.RecordCheckpoint(Checkpoint{CopyID: c.CopyID, RuntimeEpoch: c.RuntimeEpoch, CandidateRev: 1, ManifestDigest: "source-manifest", Paths: []string{"a.txt"}, ObservedAt: f.now})
		if err != nil {
			return err
		}
		c.ReadySeq = c.SourceCheckpointSeq
		if err := w.PutMergeCandidate(c, 0); err != nil {
			return err
		}
		if err := w.ReleaseResourceLease(LeaseRelease{LeaseID: "plain-refresh-lease", RuntimeEpoch: a.RuntimeEpoch, Kind: "exited", EvidenceID: "fixture-exit"}); err != nil {
			return err
		}
		copy, err := w.CopyLease(c.CopyID)
		if err != nil {
			return err
		}
		copy.State = "retained"
		if err := w.PutCopyLease(copy, copy.Version); err != nil {
			return err
		}
		if _, err := w.tx.Exec(`UPDATE tasks SET status='done' WHERE id=?`, c.TaskID); err != nil {
			return err
		}
		if _, err := w.tx.Exec(`UPDATE auto_work SET state='done',verify='' WHERE id=?`, c.TaskID); err != nil {
			return err
		}
		if _, err := w.tx.Exec(`INSERT INTO auto_work_grants(project_id,directory,identity,model,epoch,since_seq) VALUES(?,'fixture','identity','model','epoch',0)`, c.ProjectID); err != nil {
			return err
		}
		c, err = w.MergeCandidate(c.TaskID, c.Revision)
		return err
	})
	c = f.reviewForMergePins(t, c)
	var pin PlainReviewRefresh
	botWrite(t, f.st, func(w *Writer) error {
		bot, err := w.Bot(a.BotID)
		if err != nil {
			return err
		}
		ev := event.New(event.TaskReviewed, event.ActorSupervisor, "", map[string]any{"candidate": c, "policy_version": bot.PermVersion, "hard_gate_ok": true, "verified": true, "pass": true, "independent_ok": true})
		ev.TaskID = c.TaskID
		ev, err = w.Append(ev)
		if err != nil {
			return err
		}
		c.State, c.ReviewSeq, c.PolicyVersion = "blocked", ev.Seq, bot.PermVersion
		if err := writeMergePinChange(w, c, nil, &MergeTodo{TaskID: c.TaskID, Revision: c.Revision, Code: "review_required"}); err != nil {
			return err
		}
		c, err = w.MergeCandidate(c.TaskID, c.Revision)
		if err != nil {
			return err
		}
		if PlainReviewRefreshPin(c, bot.PermVersion) != nil {
			t.Fatal("current policy offered refresh")
		}
		if _, err := w.tx.Exec(`UPDATE bots SET perm_version=perm_version+1 WHERE id=?`, a.BotID); err != nil {
			return err
		}
		pin = *PlainReviewRefreshPin(c, bot.PermVersion+1)
		_, err = w.tx.Exec(`UPDATE auto_work SET verify='test -s a.txt' WHERE id=?`, c.TaskID)
		return err
	})
	try := func(w *Writer) error { _, err := w.RefreshPlainDeliveryReview(c.TaskID, pin); return err }
	agentWriteError(t, f.st, ErrPlainRefreshUnproven, try)
	botWrite(t, f.st, func(w *Writer) error {
		_, err := w.tx.Exec(`UPDATE auto_work SET verify='' WHERE id=?`, c.TaskID)
		return err
	})
	agentWriteError(t, f.st, ErrBotConflict, func(w *Writer) error {
		stale := pin
		stale.ManifestDigest = strings.Repeat("b", 64)
		_, err := w.RefreshPlainDeliveryReview(c.TaskID, stale)
		return err
	})
	evs := botWrite(t, f.st, try)
	if len(evs) != 3 || evs[0].Type != event.BotAgentDeliveryAction || evs[2].Type != event.BotTodoChanged {
		t.Fatalf("unexpected refresh transaction: %+v", evs)
	}
	botWrite(t, f.st, func(w *Writer) error {
		got, err := w.MergeCandidate(c.TaskID, c.Revision)
		if err != nil {
			return err
		}
		if got.State != "queued" || got.ManifestDigest != c.ManifestDigest || got.ReviewSeq != 0 || got.PolicyVersion != 0 || got.ManualReviewAfter != evs[0].Seq {
			t.Fatalf("unexpected candidate: %+v", got)
		}
		return nil
	})
	if err := f.st.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	botWrite(t, reopened, func(w *Writer) error {
		if err := w.EnableBotChat(); err != nil {
			return err
		}
		return w.EnableBotAgents()
	})
	agentWriteError(t, reopened, ErrBotConflict, try)
	f.st = reopened
	checkPending := func(w *Writer, c MergeCandidate, want string) {
		t.Helper()
		if got, err := PlainReviewRefreshPending(t.Context(), w.Tx(), c); err != nil || got != want {
			t.Fatalf("pending = %q, want %q (err=%v)", got, want, err)
		}
	}
	botWrite(t, reopened, func(w *Writer) error {
		var err error
		c, err = w.MergeCandidate(c.TaskID, c.Revision)
		if err != nil {
			return err
		}
		checkPending(w, c, "queued")
		ordinary := c
		ordinary.ManualReviewAfter = 0
		checkPending(w, ordinary, "")
		otherManifest := c
		otherManifest.ManifestDigest = strings.Repeat("b", 64)
		checkPending(w, otherManifest, "")
		return nil
	})
	c = f.reviewForMergePins(t, c)
	publish := func(w *Writer, policy int64) error {
		ev := event.New(event.TaskReviewed, event.ActorSupervisor, "", map[string]any{"candidate": c, "policy_version": policy, "pass": true, "hard_gate_ok": true, "verified": true, "independent_ok": true})
		ev.TaskID = c.TaskID
		ev, err := w.Append(ev)
		if err != nil {
			return err
		}
		blocked := c
		blocked.State, blocked.ReviewSeq, blocked.PolicyVersion = "blocked", ev.Seq, policy
		return writeMergePinChange(w, blocked, nil, &MergeTodo{TaskID: c.TaskID, Revision: c.Revision, Code: "review_required"})
	}
	botWrite(t, reopened, func(w *Writer) error {
		b, err := w.Bot(a.BotID)
		if err != nil {
			return err
		}
		if err := publish(w, b.PermVersion-1); !errors.Is(err, ErrPlainRefreshPolicyChanged) {
			t.Fatalf("stale publication: %v", err)
		}
		checkPending(w, c, "reviewing")
		if err := publish(w, b.PermVersion); err != nil {
			return err
		}
		blocked, err := w.MergeCandidate(c.TaskID, c.Revision)
		if err != nil {
			return err
		}
		checkPending(w, blocked, "")
		approval := mergeApprovalFixture(blocked, f.now)
		approval.PolicyRev = b.PermVersion
		approval.ManifestDigest = blocked.ManifestDigest
		if err := w.RecordManualMergeApproval(approval); err != nil {
			return err
		}
		q, err := w.MergeQueue(c.ProjectID)
		if err != nil {
			return err
		}
		if _, err := w.EnqueueManualMerge(ManualMergeIntent{ID: approval.ID, TaskID: c.TaskID, ProjectID: c.ProjectID, Revision: c.Revision, RuntimeEpoch: c.RuntimeEpoch}, q.Version); err != nil {
			return err
		}
		queued, err := w.MergeCandidate(c.TaskID, c.Revision)
		if err != nil {
			return err
		}
		if queued.State != "queued" {
			t.Fatalf("manual merge did not queue: %+v", queued)
		}
		checkPending(w, queued, "")
		return nil
	})
}

func TestBotManualMergeApprovalAndEnqueueShareTransaction(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hub.db")
	f := newAgentStoreFixtureAt(t, path)
	a := f.start(t, f.task(t, "p", "a", true))
	c := f.blockForManualMergeApproval(t, f.deliveryCandidate(t, a))
	approved := mergeApprovalFixture(c, f.now)
	intent := ManualMergeIntent{ID: "enqueue", ProjectID: c.ProjectID, TaskID: c.TaskID, Revision: c.Revision, RuntimeEpoch: c.RuntimeEpoch}
	abort := errors.New("rollback the user transaction")
	apply := func(w *Writer) error {
		if err := w.RecordManualMergeApproval(approved); err != nil {
			return err
		}
		if got, err := w.ManualMergeApproval(approved.ID); err != nil || got != approved {
			t.Fatalf("approval not visible in originating writer: %+v %v", got, err)
		}
		if _, err := w.EnqueueManualMerge(intent, c.Version); err != nil {
			return err
		}
		if got, err := w.MergeCandidate(c.TaskID, c.Revision); err != nil || got.State != "queued" || hasApprovalPins(got) {
			t.Fatalf("intent without its own approval kept blocked pins: %+v %v", got, err)
		}
		return nil
	}
	agentWriteError(t, f.st, abort, func(w *Writer) error {
		if err := apply(w); err != nil {
			return err
		}
		if err := w.ConsumeManualMergeApproval(approved.ID, "rolled-back-entry"); err != nil {
			return err
		}
		return abort
	})
	botWrite(t, f.st, func(w *Writer) error {
		if _, err := w.ManualMergeApproval(approved.ID); !errors.Is(err, ErrNotFound) {
			t.Fatalf("rollback left approval: %v", err)
		}
		if _, err := w.LatestManualMergeIntent(intent.TaskID, intent.Revision); !errors.Is(err, ErrNotFound) {
			t.Fatalf("rollback left enqueue: %v", err)
		}
		if q, err := w.MergeQueue(c.ProjectID); err != nil || q.Version != c.Version {
			t.Fatalf("rollback changed queue: %+v %v", q, err)
		}
		return nil
	})
	recorded := botWrite(t, f.st, apply)
	if len(recorded) < 2 || recorded[0].Type != event.BotAgentMergeApproved || recorded[1].Type != event.BotAgentManualMerge {
		t.Fatalf("approval and enqueue not journaled separately: %+v", recorded)
	}
	agentWriteError(t, f.st, abort, func(w *Writer) error {
		if err := w.ConsumeManualMergeApproval(approved.ID, "failed-final-writer"); err != nil {
			return err
		}
		return abort
	})
	const entry = "merge-entry"
	used := botWrite(t, f.st, func(w *Writer) error {
		if _, err := w.ManualMergeApproval(intent.ID); !errors.Is(err, ErrNotFound) {
			t.Fatalf("enqueue id was accepted as approval: %v", err)
		}
		if err := w.ConsumeManualMergeApproval(approved.ID, entry); err != nil {
			return err
		}
		for _, id := range []string{entry, "other-entry"} {
			if err := w.ConsumeManualMergeApproval(approved.ID, id); !errors.Is(err, ErrBotConflict) {
				t.Fatalf("repeat consumption with %q: %v", id, err)
			}
		}
		return nil
	})
	if len(used) != 1 || used[0].Type != event.BotAgentMergeApprovalUsed || used[0].Actor != event.ActorSystem {
		t.Fatalf("consumption was not journaled exactly once: %+v", used)
	}
	st := messagingStoreReopen(t, f.st, path)
	botWrite(t, st, func(w *Writer) error {
		want := approved
		want.ConsumedBy = entry
		if got, err := w.ManualMergeApproval(approved.ID); err != nil || got != want {
			t.Fatalf("saved consumption changed immutable fields: %+v %v", got, err)
		}
		if got, err := w.LatestManualMergeIntent(intent.TaskID, intent.Revision); err != nil || got.ID != intent.ID {
			t.Fatalf("enqueue did not survive reopen: %+v %v", got, err)
		}
		return nil
	})
	if evs, err := st.EventsSince(t.Context(), recorded[0].Seq-1, 100); err != nil || slices.ContainsFunc(evs, func(ev event.Event) bool {
		return ev.Type == event.BotAgentMergeApproved || ev.Type == event.BotAgentMergeApprovalUsed
	}) {
		t.Fatalf("private approval journal leaked into public replay: %+v %v", evs, err)
	}
}

func TestBotMergeTodoApprovalWordingFollowsCandidatePins(t *testing.T) {
	// A caller can't claim approval for a candidate without pins.
	f := newAgentStoreFixture(t)
	a := f.start(t, f.task(t, "p", "a", true))
	c := f.deliveryCandidate(t, a)
	c.State = "blocked"
	botWrite(t, f.st, func(w *Writer) error { return w.PutMergeCandidate(c, c.Version) })
	forged := MergeTodo{TaskID: a.TaskID, Revision: c.Revision, Code: "review_required", Reason: "needs_review", Approval: true}
	if made := putMergeTodoFixture(t, f, forged); made.MergeTodo == nil || made.MergeTodo.Approval ||
		mergeTodoText(*made.MergeTodo) != "等待审查" {
		t.Fatalf("unpinned candidate read as approval: %+v", made.MergeTodo)
	}

	// A reviewed, pinned result waits only for the user.
	f = newAgentStoreFixture(t)
	a = f.start(t, f.task(t, "p", "a", true))
	c = f.deliveryCandidate(t, a)
	botWrite(t, f.st, func(w *Writer) error {
		review := event.New(event.TaskReviewed, event.ActorSupervisor, "", map[string]any{"candidate": map[string]any{"TaskID": c.TaskID, "ProjectID": c.ProjectID, "Revision": c.Revision, "ManifestDigest": c.ManifestDigest, "TargetRef": c.TargetRef, "CandidateOID": c.CandidateOID, "TargetOID": "displayed-target", "CandidateTreeOID": "prepared-result-tree"}, "policy_version": 1, "hard_gate_ok": true, "verified": true, "pass": true, "independent_ok": true})
		review.TaskID = c.TaskID
		stored, err := w.Append(review)
		if err != nil {
			return err
		}
		c.State, c.ReviewSeq, c.PolicyVersion = "reviewing", stored.Seq, 1
		if err := writeMergePinChange(w, c, nil, nil); err != nil {
			return err
		}
		if c, err = w.MergeCandidate(c.TaskID, c.Revision); err != nil {
			return err
		}
		c.State, c.CandidateTreeOID, c.ExpectedTargetOID = "blocked", "prepared-result-tree", "displayed-target"
		todo := MergeTodo{TaskID: c.TaskID, Revision: c.Revision, Code: "review_required", Reason: "needs_review"}
		return writeMergePinChange(w, c, nil, &todo)
	})
	rows, err := f.st.BotTodos(t.Context(), mergeTodoKind, a.BotID, 10)
	if err != nil || len(rows) != 1 || rows[0].MergeTodo == nil || !rows[0].MergeTodo.Approval ||
		mergeTodoText(*rows[0].MergeTodo) != "审查已通过，等你确认合并" {
		t.Fatalf("pinned candidate missing approval wording: %+v %v", rows, err)
	}
	var body, notice string
	var hasSummary bool
	err = f.st.DB().QueryRowContext(t.Context(), `SELECT m.content,json_extract(b.flags,'$.report_notice'),json_type(b.flags,'$.summary') IS NOT NULL
	 FROM bot_messages b JOIN messages m ON m.id=b.id WHERE b.kind='report' AND b.conversation_id=?`, rows[0].ConversationID).Scan(&body, &notice, &hasSummary)
	if err != nil || body != "审查已通过，等你确认合并" || notice != TaskReportReviewNotice || hasSummary {
		t.Fatalf("approval report: body=%q notice=%q hasSummary=%v (%v)", body, notice, hasSummary, err)
	}
	botWrite(t, f.st, func(w *Writer) error {
		c, err := w.MergeCandidate(c.TaskID, c.Revision)
		if err != nil {
			return err
		}
		pin := map[string]any{"TaskID": c.TaskID, "ProjectID": c.ProjectID, "Revision": c.Revision, "ManifestDigest": c.ManifestDigest,
			"TargetRef": c.TargetRef, "CandidateOID": c.CandidateOID, "TargetOID": c.ExpectedTargetOID, "CandidateTreeOID": c.CandidateTreeOID}
		review := event.New(event.TaskReviewed, event.ActorSupervisor, "", map[string]any{"candidate": pin, "policy_version": c.PolicyVersion,
			"hard_gate_ok": true, "verified": true, "pass": false, "independent_ok": false, "reason": "fixture rejection"})
		review.TaskID = c.TaskID
		if _, err := w.Append(review); err != nil {
			return err
		}
		out, err := w.PutMergeTodo(MergeTodo{TaskID: c.TaskID, Revision: c.Revision, Code: "review_required", Approval: true})
		if err == nil && (out.MergeTodo.Approval || out.MergeTodo.Reason != "review_failed" || out.MergeTodo.ReviewReason != "fixture rejection") {
			t.Fatalf("negative verdict kept an approval: %+v", out.MergeTodo)
		}
		return err
	})
	var reports int
	if err := f.st.DB().QueryRowContext(t.Context(), `SELECT count(*) FROM bot_messages WHERE kind='report' AND conversation_id=?`, rows[0].ConversationID).Scan(&reports); err != nil || reports != 1 {
		t.Fatalf("rejection emitted another approval report: %d (%v)", reports, err)
	}
}
