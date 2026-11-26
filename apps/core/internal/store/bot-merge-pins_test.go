package store

import (
	"context"
	"errors"
	"testing"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
)

func writeMergePinChange(w *Writer, c MergeCandidate, proof *PublishEvidence, todo *MergeTodo) error {
	q, err := w.MergeQueue(c.ProjectID)
	if err != nil {
		return err
	}
	_, err = w.ApplyMergeQueueChange(c.ProjectID, q.Version, MergeQueueChange{Entries: []MergeCandidate{c}, Evidence: proof, Todo: todo})
	return err
}

func (f agentStoreFixture) reviewForMergePins(t *testing.T, c MergeCandidate) MergeCandidate {
	t.Helper()
	botWrite(t, f.st, func(w *Writer) error {
		c.State = "reviewing"
		if err := writeMergePinChange(w, c, nil, nil); err != nil {
			return err
		}
		var err error
		c, err = w.MergeCandidate(c.TaskID, c.Revision)
		return err
	})
	return c
}

func putMergeApplyPins(w *Writer, c MergeCandidate) error {
	review := event.New(event.TaskReviewed, event.ActorSupervisor, "", event.TaskReviewedPayload{Pass: true})
	review.TaskID = c.TaskID
	stored, err := w.Append(review)
	if err != nil {
		return err
	}
	c.State, c.ReviewSeq, c.PolicyVersion = "apply_intended", stored.Seq, 1
	c.CandidateTreeOID, c.ExpectedTargetOID, c.ExpectedResultOID = "prepared-tree", "target", "prepared-commit"
	return writeMergePinChange(w, c, nil, nil)
}

func TestBotMergeApprovalPinsOnlyFromNeedsReview(t *testing.T) {
	f := newAgentStoreFixture(t)
	a := f.start(t, f.task(t, "p", "review-pins", true))
	assertPending := func(want bool) {
		t.Helper()
		if got, err := f.st.MergeReviewPending(context.Background(), a.TaskID); err != nil || got != want {
			t.Fatalf("merge review pending = %t, want %t (%v)", got, want, err)
		}
	}
	assertPending(false) // No candidate yet.
	c := f.reviewForMergePins(t, f.deliveryCandidate(t, a))
	assertPending(true)
	blocked := c
	blocked.State, blocked.CandidateTreeOID, blocked.ExpectedTargetOID = "blocked", "displayed-tree", "pinned-target"
	for _, tc := range []struct {
		name, state, tree, target, code, reason string
	}{
		{"conflict", "conflict", blocked.CandidateTreeOID, blocked.ExpectedTargetOID, "merge_conflict", "conflict"},
		{"target moved", "blocked", blocked.CandidateTreeOID, blocked.ExpectedTargetOID, "target_moved", "ref_moved"},
		{"mismatched reason", "blocked", blocked.CandidateTreeOID, blocked.ExpectedTargetOID, "review_required", "ref_moved"},
		{"missing tree", "blocked", "", blocked.ExpectedTargetOID, "review_required", "needs_review"},
		{"missing target", "blocked", blocked.CandidateTreeOID, "", "review_required", "needs_review"},
		{"missing block code", "blocked", blocked.CandidateTreeOID, blocked.ExpectedTargetOID, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bad := blocked
			bad.State, bad.CandidateTreeOID, bad.ExpectedTargetOID = tc.state, tc.tree, tc.target
			botWrite(t, f.st, func(w *Writer) error {
				var todo *MergeTodo
				if tc.code != "" {
					todo = &MergeTodo{TaskID: c.TaskID, Revision: c.Revision, Code: tc.code, Reason: tc.reason}
				}
				if err := writeMergePinChange(w, bad, nil, todo); !errors.Is(err, ErrBotConflict) {
					t.Fatalf("bad approval pins accepted: %v", err)
				}
				if got, err := w.MergeCandidate(c.TaskID, c.Revision); err != nil || got.Version != c.Version || hasApprovalPins(got) {
					t.Fatalf("rejected change left approval pins: %+v %v", got, err)
				}
				return nil
			})
		})
	}
	botWrite(t, f.st, func(w *Writer) error {
		todo := MergeTodo{TaskID: c.TaskID, Revision: c.Revision, Code: "review_required", Reason: "needs_review"}
		if err := writeMergePinChange(w, blocked, nil, &todo); err != nil {
			return err
		}
		var err error
		c, err = w.MergeCandidate(c.TaskID, c.Revision)
		return err
	})
	if c.State != blocked.State || c.CandidateTreeOID != blocked.CandidateTreeOID || c.ExpectedTargetOID != blocked.ExpectedTargetOID || c.BlockedCode != "review_required" || c.Revision != blocked.Revision {
		t.Fatalf("needs_review did not save the pin pair: %+v", c)
	}
	assertPending(true)
	bad := c
	bad.State, bad.CandidateTreeOID = "queued", "different-tree"
	agentWriteError(t, f.st, ErrBotConflict, func(w *Writer) error { return writeMergePinChange(w, bad, nil, nil) })
	bad = c
	bad.State, bad.ExpectedTargetOID = "queued", "different-target"
	agentWriteError(t, f.st, ErrBotConflict, func(w *Writer) error { return writeMergePinChange(w, bad, nil, nil) })

	// The authenticated enqueue retains the displayed tree but doesn't turn
	// the queued projection into an approval or an apply intent.
	botWrite(t, f.st, func(w *Writer) error {
		a := mergeApprovalFixture(c, f.now)
		a.CandidateTreeOID = c.CandidateTreeOID
		if err := w.RecordManualMergeApproval(a); err != nil {
			return err
		}
		if _, err := w.EnqueueManualMerge(ManualMergeIntent{ID: a.ID, TaskID: c.TaskID, ProjectID: c.ProjectID, Revision: c.Revision, RuntimeEpoch: c.RuntimeEpoch}, c.Version); err != nil {
			return err
		}
		got, err := w.MergeCandidate(c.TaskID, c.Revision)
		if err != nil || got.State != "queued" || got.CandidateTreeOID != c.CandidateTreeOID || got.ExpectedTargetOID != "" || got.BlockedCode != "" || got.ReviewSeq != 0 || got.PolicyVersion != 0 {
			t.Fatalf("manual requeue lost the tree or carried over apply authority: %+v %v", got, err)
		}
		if got, err := w.ManualMergeApproval(a.ID); err != nil || got != a {
			t.Fatalf("manual requeue changed the approval fact: %+v %v", got, err)
		}
		return nil
	})
	assertPending(false)
}

func TestBotMergeClearingApplyPinsRequiresUnchangedEvidence(t *testing.T) {
	f := newAgentStoreFixture(t)
	a := f.start(t, f.task(t, "p", "clear-pins", true))
	c := f.reviewForMergePins(t, f.deliveryCandidate(t, a))
	botWrite(t, f.st, func(w *Writer) error {
		if err := putMergeApplyPins(w, c); err != nil {
			return err
		}
		var err error
		c, err = w.MergeCandidate(c.TaskID, c.Revision)
		return err
	})
	cleared := c
	cleared.State, cleared.ExpectedTargetOID, cleared.CandidateTreeOID, cleared.ExpectedResultOID = "blocked", "", "", ""
	todo := MergeTodo{TaskID: c.TaskID, Revision: c.Revision, Code: "target_moved", Reason: "ref_moved"}
	proof := PublishEvidence{TaskID: c.TaskID, CandidateRev: c.Revision, IntentSeq: c.Version, RuntimeEpoch: c.RuntimeEpoch,
		Kind: "merge", Outcome: "unchanged", ExpectedTargetOID: c.ExpectedTargetOID, ManifestDigest: c.ManifestDigest, EvidenceID: "observed-no-write", ObservedAt: f.now}
	conflict := proof
	conflict.Outcome = "conflict"
	wrongIntent := proof
	wrongIntent.IntentSeq--
	botWrite(t, f.st, func(w *Writer) error {
		for _, p := range []*PublishEvidence{nil, &conflict, &wrongIntent} {
			if err := writeMergePinChange(w, cleared, p, &todo); !errors.Is(err, ErrBotConflict) {
				t.Fatalf("cleared pins without exact unchanged evidence: %+v: %v", p, err)
			}
		}
		if got, err := w.MergeCandidate(c.TaskID, c.Revision); err != nil || got.Version != c.Version || got.CandidateTreeOID != c.CandidateTreeOID || got.ExpectedTargetOID != c.ExpectedTargetOID {
			t.Fatalf("rejected write changed the pinned intent: %+v %v", got, err)
		}
		if _, err := w.MergePublishEvidence(c.TaskID, c.Revision, c.Version); !errors.Is(err, ErrNotFound) {
			t.Fatalf("rejected write left evidence: %v", err)
		}
		if err := writeMergePinChange(w, cleared, &proof, &todo); err != nil {
			return err
		}
		got, err := w.MergeCandidate(c.TaskID, c.Revision)
		if err != nil || got.State != "blocked" || got.Version <= c.Version || hasApprovalPins(got) {
			t.Fatalf("unchanged observation did not clear pins: %+v %v", got, err)
		}
		if got, err := w.MergePublishEvidence(c.TaskID, c.Revision, c.Version); err != nil || got != proof {
			t.Fatalf("lost observation tied to the original intent: %+v %v", got, err)
		}
		return nil
	})
}

func TestBotMergeDetachedSentinelIsNotAnApprovalOrApplyTarget(t *testing.T) {
	f := newAgentStoreFixture(t)
	a := f.task(t, "p", "detached-merge", true)
	botWrite(t, f.st, func(w *Writer) error {
		if err := w.AcquireResourceLease(f.lease(a, "detached-lease"), f.limits()); err != nil {
			return err
		}
		return w.PutCopyLease(CopyLease{ID: a.CopyID, TaskID: a.TaskID, AgentID: a.ID, ProjectID: a.ProjectID,
			PhysicalKey: "detached-source", DirectoryEpoch: "epoch", Mode: CopyIsolatedRW, State: "active", TargetRef: "HEAD",
			SourceBaseOID: "detached-base", BaseManifestDigest: "base-manifest", RuntimeEpoch: a.RuntimeEpoch, CandidateRev: 1}, 0)
	})
	c := f.reviewForMergePins(t, f.deliveryCandidate(t, a))
	approval := mergeApprovalFixture(c, f.now)
	approval.TargetOID, approval.CandidateTreeOID = "detached-base", "detached-result-tree"
	agentWriteError(t, f.st, ErrBotConflict, func(w *Writer) error { return w.RecordManualMergeApproval(approval) })
	agentWriteError(t, f.st, ErrBotConflict, func(w *Writer) error { return putMergeApplyPins(w, c) })
	botWrite(t, f.st, func(w *Writer) error {
		if _, err := w.ManualMergeApproval(approval.ID); !errors.Is(err, ErrNotFound) {
			t.Fatalf("detached approval was persisted: %v", err)
		}
		return nil
	})
}
