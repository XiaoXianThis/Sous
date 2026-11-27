package store

import (
	"slices"
	"testing"
	"time"
)

func TestProjectMergeStatus(t *testing.T) {
	f := newAgentStoreFixture(t)
	untouched := f.task(t, "p", "no-candidate", false)
	foreign := f.deliveryCandidate(t, f.start(t, f.task(t, "other", "foreign", true)))
	c := f.deliveryCandidate(t, f.start(t, f.task(t, "p", "local", true)))
	lookup := func(project, by, value string) []MergeStatusMatch {
		t.Helper()
		var result MergeStatusResult
		botWrite(t, f.st, func(w *Writer) error {
			var err error
			result, err = w.ProjectMergeStatus(project, by, value)
			return err
		})
		return result.Matches
	}
	for _, selector := range [][2]string{{"task_id", foreign.TaskID}, {"task_id", "unknown"}, {"candidate", foreign.BranchRef}, {"path", "file.go"}} {
		if got := lookup("p", selector[0], selector[1]); len(got) != 0 {
			t.Fatalf("selector %v disclosed out-of-scope or unknown facts: %+v", selector, got)
		}
	}
	if got := lookup("p", "task_id", untouched.TaskID); len(got) != 1 || got[0].Candidate != nil || got[0].TaskState == "" {
		t.Fatalf("task without candidate: %+v", got)
	}
	for _, selector := range [][2]string{{"task_id", c.TaskID}, {"candidate", c.TaskID + ":1"}, {"candidate", c.BranchRef}, {"path", "src/file.go"}} {
		if got := lookup("p", selector[0], selector[1]); len(got) != 1 || got[0].TaskID != c.TaskID || got[0].Candidate == nil || got[0].Candidate.State != "pending" ||
			got[0].Candidate.TargetBranch != "main" || !slices.Equal(got[0].Candidate.Files, []string{"src/file.go"}) || got[0].Candidate.MergeCommit != "" || got[0].Candidate.MergedAt != "" {
			t.Fatalf("selector %v returned wrong pending facts: %+v", selector, got)
		}
	}
	c = f.reviewForMergePins(t, c)
	botWrite(t, f.st, func(w *Writer) error {
		if err := putMergeApplyPins(w, c); err != nil {
			return err
		}
		var err error
		c, err = w.MergeCandidate(c.TaskID, c.Revision)
		return err
	})
	if got := lookup("p", "task_id", c.TaskID)[0].Candidate; got.State != "approved" || got.MergeCommit != "" || got.MergedAt != "" {
		t.Fatalf("apply intent is not a merge: %+v", got)
	}
	proof := PublishEvidence{TaskID: c.TaskID, CandidateRev: c.Revision, RuntimeEpoch: c.RuntimeEpoch, IntentSeq: c.Version,
		Kind: "merge", Outcome: "applied", ExpectedTargetOID: c.ExpectedTargetOID, ObservedResultOID: c.ExpectedResultOID,
		ObservedResultTreeOID: c.CandidateTreeOID, ManifestDigest: c.ManifestDigest, EvidenceID: "applied-local", ObservedAt: f.now}
	c.State = "merged"
	botWrite(t, f.st, func(w *Writer) error { return writeMergePinChange(w, c, &proof, nil) })
	if got := lookup("p", "candidate", c.TaskID+":1")[0].Candidate; got.State != "merged" || got.MergedAt != time.UnixMilli(f.now).UTC().Format(time.RFC3339Nano) {
		t.Fatalf("wrong observed merge facts: %+v", got)
	}

}

func TestProjectMergeStatusTerminalCandidates(t *testing.T) {
	for _, state := range []string{"superseded", "rejected"} {
		t.Run(state, func(t *testing.T) {
			f := newAgentStoreFixture(t)
			c := f.deliveryCandidate(t, f.start(t, f.task(t, "p", state, true)))
			c.State = state
			botWrite(t, f.st, func(w *Writer) error { return writeMergePinChange(w, c, nil, nil) })
			botWrite(t, f.st, func(w *Writer) error {
				got, err := w.ProjectMergeStatus("p", "task_id", c.TaskID)
				if err != nil {
					return err
				}
				if len(got.Matches) != 1 || got.Matches[0].Candidate == nil || got.Matches[0].Candidate.State != state ||
					got.Matches[0].Candidate.MergeCommit != "" || got.Matches[0].Candidate.MergedAt != "" {
					t.Fatalf("wrong %s facts: %+v", state, got)
				}
				return nil
			})
		})
	}
}
