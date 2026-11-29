package autowork

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

type mergeAuthorityFixture struct {
	*botWorkFixture
	entry    DeliveryEntry
	lease    store.ResourceLease
	artifact guestwork.Result
}

func newMergeAuthorityFixture(t *testing.T, gitRepo bool) *mergeAuthorityFixture {
	t.Helper()
	f := newBotWorkFixture(t)
	var target, base string
	if gitRepo {
		gitT(t, f.dir, "init", "-q", "-b", "main")
		gitT(t, f.dir, "add", "a.txt")
		gitT(t, f.dir, "commit", "-qm", "init")
		target, base = "refs/heads/main", strings.TrimSpace(gitT(t, f.dir, "rev-parse", "HEAD"))
	}
	// Only directory identification is stubbed. The refs, index and working
	// tree below are real, and all approval/merge rows use the event writer.
	runner := filepath.Join(f.home, "identify-runner")
	if err := os.WriteFile(runner, []byte("#!/bin/sh\n[ \"$1\" = identify ] || exit 2\nprintf '\"1:2:3:4\"\\n'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	f.s.cfg.Runner = runner
	f.args.Scope.Operations = append(f.args.Scope.Operations, botchat.OpAutoMerge)
	r, err := f.delegate(f.args, f.turn)
	if err != nil {
		t.Fatal(err)
	}
	x := &mergeAuthorityFixture{botWorkFixture: f, entry: DeliveryEntry{
		MergeCandidate: store.MergeCandidate{TaskID: r.TaskID, ProjectID: "proj", CopyID: "merge-copy", RuntimeEpoch: 1,
			TargetRef: target, SourceBaseOID: base},
		PhysicalKey: "fixture-directory", DirectoryEpoch: "epoch",
	}}
	f.write(func(w *store.Writer) error {
		if _, err := w.Tx().Exec(`UPDATE auto_work_grants SET identity='1:2:3:4' WHERE project_id='proj'`); err != nil {
			return err
		}
		if err := w.EnableBotAgents(); err != nil {
			return err
		}
		if err := w.MarkBotAgentWork(r.TaskID); err != nil {
			return err
		}
		p, err := quotaPoolForBinding(w, store.PoolBinding{Source: store.PoolAccount, SourceRef: "fixture-merge", BindingRevision: 1}, "Fixture pool")
		if err != nil {
			return err
		}
		x.lease = store.ResourceLease{ID: "merge-execution", Kind: store.WorkExecution, TaskID: r.TaskID, BotID: f.turn.Policy.BotID,
			ProjectID: "proj", Pool: p.Binding, RuntimeEpoch: 1}
		return w.AcquireResourceLease(x.lease, store.ResourceLimits{MachineSlots: 1, BotMaxParallel: 1, PoolVersion: p.Version, Now: time.Now().UnixMilli()})
	})
	return x
}

func (f *mergeAuthorityFixture) candidateIntent(after string) DeliveryEntry {
	f.t.Helper()
	old := f.entry
	e := DeliveryEntry{MergeCandidate: store.MergeCandidate{TaskID: old.TaskID, ProjectID: old.ProjectID, CopyID: old.CopyID,
		RuntimeEpoch: old.RuntimeEpoch, TargetRef: old.TargetRef, SourceBaseOID: old.SourceBaseOID, Revision: old.Revision + 1},
		PhysicalKey: old.PhysicalKey, DirectoryEpoch: old.DirectoryEpoch}
	f.artifact = *f.fakeResult(map[string][2]string{"a.txt": {"broken\n", after}})
	mode := store.CopyIsolatedRW
	if e.TargetRef != "" {
		var err error
		e, err = f.s.BuildGitCandidate(f.ctx, f.dir, "Fix text", e, f.artifact)
		if err != nil {
			f.t.Fatal(err)
		}
	} else {
		mode = store.CopySerialRW
		p, err := f.s.PreparePlainDelivery(f.artifact)
		if err != nil {
			f.t.Fatal(err)
		}
		e.ManifestDigest, e.State = p.ManifestDigest(), MergeQueued
	}
	var copyVersion int64
	if old.Revision > 0 {
		copy, err := f.st.CopyLease(f.ctx, e.CopyID)
		if err != nil {
			f.t.Fatal(err)
		}
		copyVersion = copy.Version
	}
	f.write(func(w *store.Writer) error {
		if err := w.PutCopyLease(store.CopyLease{ID: e.CopyID, TaskID: e.TaskID, ProjectID: e.ProjectID, PhysicalKey: e.PhysicalKey,
			DirectoryEpoch: e.DirectoryEpoch, TargetRef: e.TargetRef, SourceBaseOID: e.SourceBaseOID, BaseManifestDigest: "base-manifest",
			Mode: mode, State: "ready", RuntimeEpoch: e.RuntimeEpoch, CandidateRev: e.Revision}, copyVersion); err != nil {
			return err
		}
		point := store.Checkpoint{CopyID: e.CopyID, RuntimeEpoch: e.RuntimeEpoch, CandidateRev: e.Revision,
			ManifestDigest: digestHex([]byte(after)), Paths: []string{"a.txt"}, ObservedAt: time.Now().UnixMilli()}
		var err error
		point.Seq, err = w.RecordCheckpoint(point)
		if err != nil {
			return err
		}
		if _, err = WriteStoreCandidateIntent(w, e, point); err != nil {
			return err
		}
		e.MergeCandidate, err = w.MergeCandidate(e.TaskID, e.Revision)
		if err == nil && e.SourceCheckpointSeq != point.Seq {
			f.t.Fatalf("persisted checkpoint sequence %d, want %d", e.SourceCheckpointSeq, point.Seq)
		}
		return err
	})
	return e
}

func (f *mergeAuthorityFixture) candidate(after string) DeliveryEntry {
	f.t.Helper()
	old := f.entry
	e := f.candidateIntent(after)
	if e.TargetRef == "" {
		e.ReadySeq = e.Version
		f.entry = f.project(e, nil, nil)
		return f.entry
	}
	if err := PublishGitCandidate(f.ctx, f.dir, e, old.CandidateOID); err != nil {
		f.t.Fatal(err)
	}
	proof := store.PublishEvidence{TaskID: e.TaskID, CandidateRev: e.Revision, RuntimeEpoch: e.RuntimeEpoch, IntentSeq: e.Version,
		Kind: "branch", Outcome: "applied", ObservedResultOID: e.CandidateOID, ObservedResultTreeOID: e.SourceTreeOID,
		ManifestDigest: e.ManifestDigest, EvidenceID: "branch-" + e.CandidateOID, ObservedAt: time.Now().UnixMilli()}
	e.State, e.ReadySeq = MergeQueued, e.Version
	f.entry = f.project(e, nil, &proof)
	return f.entry
}

func (f *mergeAuthorityFixture) project(e DeliveryEntry, notice *DeliveryNotice, proof *store.PublishEvidence) DeliveryEntry {
	f.t.Helper()
	f.write(func(w *store.Writer) error {
		q, err := w.MergeQueue(e.ProjectID)
		if err != nil {
			return err
		}
		if _, err = WriteDeliveryProjection(w, e.ProjectID, q.Version, DeliveryQueueChange{
			Entries: []DeliveryEntry{e}, Notice: notice, Evidence: proof,
		}, nil); err != nil {
			return err
		}
		e.MergeCandidate, err = w.MergeCandidate(e.TaskID, e.Revision)
		return err
	})
	return e
}

func (f *mergeAuthorityFixture) prepare(e DeliveryEntry) PreparedDelivery {
	f.t.Helper()
	p, err := PrepareGitDelivery(f.ctx, f.dir, e)
	if err != nil {
		f.t.Fatal(err)
	}
	return p
}

func (f *mergeAuthorityFixture) approve(e DeliveryEntry, p PreparedDelivery) (DeliveryEntry, store.ManualMergeApproval) {
	f.t.Helper()
	if e.State != MergeReviewing {
		e.State = MergeReviewing
		e = f.project(e, nil, nil)
	}
	e.State = MergeBlocked
	e.ExpectedTargetOID, e.CandidateTreeOID = p.TargetOID, p.ResultTreeOID
	e = f.project(e, &DeliveryNotice{Kind: "needs_user", Code: "review_required", Reason: "needs_review"}, nil)
	return e, f.recordApproval(e)
}

func (f *mergeAuthorityFixture) recordApproval(e DeliveryEntry) store.ManualMergeApproval {
	f.t.Helper()
	a := store.ManualMergeApproval{ID: "user-approval", ProjectID: e.ProjectID, TaskID: e.TaskID, Revision: e.Revision,
		TargetRef: e.TargetRef, TargetOID: e.ExpectedTargetOID, CandidateOID: e.CandidateOID, CandidateTreeOID: e.CandidateTreeOID,
		PolicyRev: f.turn.Policy.PermVersion, At: time.Now().UnixMilli()}
	f.write(func(w *store.Writer) error { return w.RecordManualMergeApproval(a) })
	return a
}

func (f *mergeAuthorityFixture) enqueueApproval(e DeliveryEntry, a store.ManualMergeApproval) DeliveryEntry {
	f.t.Helper()
	f.write(func(w *store.Writer) error {
		q, err := w.MergeQueue(e.ProjectID)
		if err != nil {
			return err
		}
		if _, err := w.EnqueueManualMerge(store.ManualMergeIntent{ID: a.ID, TaskID: a.TaskID, ProjectID: a.ProjectID,
			Revision: a.Revision, RuntimeEpoch: e.RuntimeEpoch}, q.Version); err != nil {
			return err
		}
		e.MergeCandidate, err = w.MergeCandidate(e.TaskID, e.Revision)
		if err == nil && (e.State != MergeQueued || e.ExpectedTargetOID != "" || e.CandidateTreeOID != a.CandidateTreeOID) {
			f.t.Fatalf("manual enqueue did not retain the exact displayed tree: %+v", e)
		}
		return err
	})
	e.ManualApprovalID, e.ManualApprovalTargetOID, e.ManualApprovalTreeOID = a.ID, a.TargetOID, a.CandidateTreeOID
	return e
}

func (f *mergeAuthorityFixture) finishForReview(e DeliveryEntry) {
	f.t.Helper()
	f.write(func(w *store.Writer) error {
		return w.ReleaseResourceLease(store.LeaseRelease{LeaseID: f.lease.ID, RuntimeEpoch: f.lease.RuntimeEpoch, Kind: "exited", EvidenceID: "fixture-drained"})
	})
	j, err := f.s.job(f.ctx, e.TaskID)
	if err != nil {
		f.t.Fatal(err)
	}
	if err := f.s.finishWork(f.ctx, j, StateDone, "fixture completed", nil, true); err != nil {
		f.t.Fatal(err)
	}
}

func (f *mergeAuthorityFixture) startReview(e DeliveryEntry) DeliveryEntry {
	f.t.Helper()
	f.finishForReview(e)
	e.State = MergeReviewing
	return f.project(e, nil, nil)
}

func (f *mergeAuthorityFixture) applyIntent(e DeliveryEntry, p PreparedDelivery) (DeliveryEntry, DeliveryReview) {
	f.t.Helper()
	e = f.startReview(e)
	e.State, e.PolicyVersion = MergeApplying, f.turn.Policy.PermVersion
	e.ExpectedTargetOID, e.ExpectedResultOID, e.CandidateTreeOID = p.TargetOID, p.ResultOID, p.ResultTreeOID
	f.write(func(w *store.Writer) error {
		ev := event.New(event.TaskReviewed, event.ActorSupervisor, "", event.TaskReviewedPayload{Pass: false})
		ev.TaskID = e.TaskID
		stored, err := w.Append(ev)
		e.ReviewSeq = stored.Seq
		return err
	})
	e = f.project(e, nil, nil)
	return e, DeliveryReview{Candidate: deliveryCandidatePin(e, p), Seq: e.ReviewSeq, PolicyVersion: e.PolicyVersion, HardGateOK: true, Verified: true, IndependentOK: true}
}

func TestBotManualMergeAuthorityReadsAndConsumesRealApproval(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the workstation identity fixture uses a POSIX runner")
	}
	for _, tc := range []struct {
		name string
		want error
	}{
		{"approved", nil},
		{"candidate-replaced", botchat.ErrManualMergeNeedsReview},
		{"target-moved", ErrDeliveryMoved},
		{"same-tree-new-target", botchat.ErrManualMergeNeedsReview},
		{"already-consumed", botchat.ErrManualMergeNeedsReview},
		{"source-frozen", store.ErrBotConflict},
		{"wrong-tree", botchat.ErrManualMergeNeedsReview},
		{"hard-gate-denied", botchat.ErrManualMergeNeedsReview},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMergeAuthorityFixture(t, true)
			e := f.candidate("approved spelling\n")
			p := f.prepare(e)
			approvedResult := p
			if tc.name == "wrong-tree" {
				approvedResult.ResultTreeOID = strings.TrimSpace(gitT(t, f.dir, "rev-parse", "HEAD^{tree}"))
			}
			e, a := f.approve(e, approvedResult)
			if tc.name == "candidate-replaced" {
				f.entry = e
				e = f.candidate("replacement spelling\n")
				p = f.prepare(e)
				if e.CandidateOID == a.CandidateOID || e.Revision == a.Revision {
					t.Fatal("fixture did not replace the approved candidate")
				}
			} else {
				e = f.enqueueApproval(e, a)
			}
			if tc.name == "same-tree-new-target" {
				gitT(t, f.dir, "commit", "--allow-empty", "-qm", "new tip, same tree")
				p = f.prepare(e)
				if p.TargetOID == a.TargetOID || p.ResultTreeOID != a.CandidateTreeOID {
					t.Fatal("fixture did not change only the target pin")
				}
			}
			e, review := f.applyIntent(e, p)
			if tc.name == "source-frozen" {
				// Normal admission excludes a live apply intent. Seed a freeze
				// over an otherwise valid apply to isolate the final writer guard.
				f.write(func(w *store.Writer) error {
					if _, err := w.Tx().Exec(`INSERT INTO bot_rework_intents(intent_seq,task_id,source_rev,state,record) VALUES(?,?,?,'accepted','{}')`, e.Version, e.TaskID, e.Revision); err != nil {
						return err
					}
					return nil
				})
			}
			// Even if the queue supplies current pins, the durable approval is
			// still for the original revision/tree and must be checked again.
			e.ManualApprovalID, e.ManualApprovalTargetOID, e.ManualApprovalTreeOID = a.ID, p.TargetOID, p.ResultTreeOID
			const mergeID = "merge-entry"
			wantConsumer := ""
			if tc.name == "already-consumed" {
				if err := f.bridge.WithManualMergeAuthority(f.ctx, e, p, review, mergeID, func() error { return ErrDeliveryUncertain }); !errors.Is(err, ErrDeliveryUncertain) {
					t.Fatalf("failed to simulate an uncertain attempt with a spent approval: %v", err)
				}
				wantConsumer = mergeID
			}
			if tc.name == "target-moved" {
				gitT(t, f.dir, "commit", "--allow-empty", "-qm", "target advanced after review")
			}
			if tc.name == "hard-gate-denied" {
				review.HardGateOK = false
			}
			read := func(name string) string {
				t.Helper()
				b, err := os.ReadFile(filepath.Join(f.dir, name))
				if err != nil {
					t.Fatal(err)
				}
				return string(b)
			}
			snapshot := func() []string {
				return []string{gitT(t, f.dir, "show-ref"), read(".git/index"), read("a.txt")}
			}
			before := snapshot()
			calls := 0
			err := f.bridge.WithManualMergeAuthority(f.ctx, e, p, review, mergeID, func() error {
				calls++
				return ApplyGitDelivery(f.ctx, f.dir, e, p)
			})
			if !errors.Is(err, tc.want) {
				t.Fatalf("authority returned %v, want %v", err, tc.want)
			}
			if tc.want == nil {
				wantConsumer = mergeID
				if got := strings.TrimSpace(gitT(t, f.dir, "rev-parse", e.TargetRef)); calls != 1 || got != p.ResultOID || read("a.txt") != "approved spelling\n" {
					t.Fatalf("approved result not applied exactly once: calls=%d target=%s", calls, got)
				}
			} else if calls != 0 || !slices.Equal(before, snapshot()) {
				t.Fatalf("refused approval changed original refs, index or bytes; apply calls=%d", calls)
			}
			var recorded store.ManualMergeApproval
			f.write(func(w *store.Writer) error {
				var err error
				recorded, err = w.ManualMergeApproval(a.ID)
				return err
			})
			a.ConsumedBy = wantConsumer
			if recorded != a {
				t.Fatalf("stored approval %+v, want %+v", recorded, a)
			}
		})
	}
}

func TestFrozenConflictFollowupDoesNotCreateWork(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the workstation identity fixture uses a POSIX runner")
	}
	f := newMergeAuthorityFixture(t, true)
	e := f.candidate("candidate\n")
	e.State = MergeReviewing
	e = f.project(e, nil, nil)
	e.State = MergeConflict
	e = f.project(e, &DeliveryNotice{Kind: "conflict", Code: "merge_conflict", Reason: "conflict"}, nil)
	f.write(func(w *store.Writer) error {
		// Model a stale conflict view over a frozen source. Admission itself
		// cannot freeze a conflict, and the projection cannot make it one.
		if _, err := w.Tx().Exec(`INSERT INTO bot_rework_intents(intent_seq,task_id,source_rev,state,record) VALUES(?,?,?,'accepted','{}')`, e.Version, e.TaskID, e.Revision); err != nil {
			return err
		}
		seq, task, err := f.bridge.ResolveConflict(f.ctx, w, e.TaskID, e.Revision)
		if seq != 0 || task != "" || !errors.Is(err, store.ErrBotConflict) {
			t.Fatalf("frozen conflict returned seq=%d task=%q err=%v", seq, task, err)
		}
		var count int
		if err := w.Tx().QueryRowContext(f.ctx, `SELECT COUNT(*) FROM auto_work`).Scan(&count); err != nil || count != 1 {
			t.Fatalf("blocked conflict created work: count=%d err=%v", count, err)
		}
		return nil // Intentionally commit to prove the caller need not roll back a partial follows.
	})
}

func TestDeliveryProjectionRefreshesStructuredMergeTodo(t *testing.T) {
	f := newMergeAuthorityFixture(t, true)
	e := f.candidate("first version\n")
	e.State = MergeReviewing
	e = f.project(e, nil, nil)
	e.State = MergeConflict
	f.project(e, &DeliveryNotice{Kind: "conflict", Code: "merge_conflict", Reason: "conflict", Paths: []string{"a.txt"}, PathCount: 1}, nil)
	read := func() store.BotTodo {
		t.Helper()
		rows, err := f.st.BotTodos(f.ctx, "blocked_change", f.turn.Policy.BotID, 10)
		if err != nil || len(rows) != 1 || rows[0].MergeTodo == nil || rows[0].MessageID == "" {
			t.Fatalf("expected one anchored merge todo: %+v %v", rows, err)
		}
		return rows[0]
	}
	old := read()
	if d := old.MergeTodo; d.Revision != 1 || d.Code != "merge_conflict" || d.Reason != "conflict" || d.PathCount != 1 || !slices.Equal(d.Paths, []string{"a.txt"}) {
		t.Fatalf("first projection lost conflict detail: %+v", d)
	}
	e = f.candidate("second version\n")
	e.State = MergeBlocked
	f.project(e, &DeliveryNotice{Kind: "needs_user", Code: "user_changes_overlap", Reason: "mixed_local_changes", Paths: []string{"b.txt", "c.txt"}, PathCount: 143}, nil)
	current := read()
	if d := current.MergeTodo; current.ID != old.ID || current.MessageID == old.MessageID || d.Revision != 2 || d.Code != "user_changes_overlap" || d.Reason != "mixed_local_changes" || d.PathCount != 143 || !slices.Equal(d.Paths, []string{"b.txt", "c.txt"}) {
		t.Fatalf("rework did not refresh the same todo with new anchored detail: old=%+v current=%+v detail=%+v", old, current, d)
	}
}
