package store

import (
	"errors"
	"reflect"
	"testing"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
)

func TestBotManualMergeEnqueueValidatesCandidatePins(t *testing.T) {
	for _, tc := range []struct {
		name, target string
		dropPin      string
		wantOK       bool
	}{
		{name: "plain directory", wantOK: true},
		{name: "branch", target: "refs/heads/main", wantOK: true},
		{name: "detached", target: "HEAD"},
		{name: "tag", target: "refs/tags/v1"},
		{name: "unnamed branch", target: "refs/heads/"},
		{name: "Git missing target OID", target: "refs/heads/main", dropPin: "target"},
		{name: "Git missing tree OID", target: "refs/heads/main", dropPin: "tree"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAgentStoreFixture(t)
			a := f.task(t, "p", "manual-target", true)
			copy := CopyLease{ID: a.CopyID, TaskID: a.TaskID, AgentID: a.ID, ProjectID: a.ProjectID,
				PhysicalKey: "repo-p", DirectoryEpoch: "epoch", Mode: CopyIsolatedRW, State: "active",
				TargetRef: tc.target, SourceBaseOID: "base", BaseManifestDigest: "base-manifest", RuntimeEpoch: a.RuntimeEpoch, CandidateRev: 1}
			if tc.target == "" {
				copy.Mode, copy.SourceBaseOID = CopySerialRW, ""
			}
			botWrite(t, f.st, func(w *Writer) error {
				if err := w.AcquireResourceLease(f.lease(a, "lease-"+a.TaskID), f.limits()); err != nil {
					return err
				}
				return w.PutCopyLease(copy, 0)
			})
			var c MergeCandidate
			if tc.target == "" {
				botWrite(t, f.st, func(w *Writer) error {
					seq, err := w.RecordCheckpoint(Checkpoint{CopyID: copy.ID, RuntimeEpoch: a.RuntimeEpoch, CandidateRev: 1,
						ManifestDigest: "source-manifest", Paths: []string{"file.txt"}, ObservedAt: f.now})
					if err != nil {
						return err
					}
					review := event.New(event.TaskReviewed, event.ActorSupervisor, "", event.TaskReviewedPayload{Pass: true})
					review.TaskID = a.TaskID
					ready, err := w.Append(review)
					if err != nil {
						return err
					}
					return w.PutMergeCandidate(MergeCandidate{TaskID: a.TaskID, ProjectID: a.ProjectID, CopyID: copy.ID, Revision: 1,
						RuntimeEpoch: a.RuntimeEpoch, SourceCheckpointSeq: seq, ReadySeq: ready.Seq, ManifestDigest: "candidate-manifest", State: "blocked"}, 0)
				})
			} else {
				c = f.deliveryCandidate(t, a)
				switch {
				case tc.target == "HEAD":
					c.State = "blocked"
					botWrite(t, f.st, func(w *Writer) error { return w.PutMergeCandidate(c, c.Version) })
				default:
					c = f.blockForManualMergeApproval(t, c)
				}
				if tc.dropPin != "" {
					// Requeue may clear an old pin; that does not make the remaining
					// half a complete approval pin for a new manual request.
					c.State = "queued"
					if tc.dropPin == "target" {
						c.ExpectedTargetOID = ""
					} else {
						c.CandidateTreeOID = ""
					}
					botWrite(t, f.st, func(w *Writer) error { return w.PutMergeCandidate(c, c.Version) })
				}
			}
			ctx := t.Context()
			before, err := f.st.MergeQueue(ctx, a.ProjectID)
			if err != nil || len(before.Entries) != 1 || before.Entries[0].ReadySeq == 0 {
				t.Fatalf("missing ready candidate: %+v %v", before, err)
			}
			c = before.Entries[0]
			intent := ManualMergeIntent{ID: "enqueue", ProjectID: c.ProjectID, TaskID: c.TaskID, Revision: c.Revision, RuntimeEpoch: c.RuntimeEpoch}
			counts := func() (events, intents int) {
				t.Helper()
				if err := f.st.db.QueryRow(`SELECT (SELECT count(*) FROM events), (SELECT count(*) FROM bot_merge_manual_intents)`).Scan(&events, &intents); err != nil {
					t.Fatal(err)
				}
				return
			}
			eventsBefore, intentsBefore := counts()
			botWrite(t, f.st, func(w *Writer) error {
				if tc.target == "" {
					approval := mergeApprovalFixture(c, f.now)
					approval.ID, approval.ManifestDigest = intent.ID, c.ManifestDigest
					if err := w.RecordManualMergeApproval(approval); err != nil {
						return err
					}
				}
				_, err := w.EnqueueManualMerge(intent, before.Version)
				if tc.wantOK {
					return err
				}
				if !errors.Is(err, ErrBotConflict) {
					t.Fatalf("enqueue accepted target %q or returned the wrong error: %v", tc.target, err)
				}
				return nil // Commit the outer writer to exercise the event savepoint.
			})
			after, err := f.st.MergeQueue(ctx, a.ProjectID)
			if err != nil {
				t.Fatal(err)
			}
			eventsAfter, intentsAfter := counts()
			if tc.wantOK {
				if len(after.Entries) != 1 || after.Entries[0].State != "queued" || eventsAfter <= eventsBefore || intentsAfter != intentsBefore+1 {
					t.Fatalf("branch was not queued: %+v events=%d intents=%d", after, eventsAfter, intentsAfter)
				}
			} else if !reflect.DeepEqual(after, before) || eventsAfter != eventsBefore || intentsAfter != intentsBefore {
				t.Fatalf("rejected enqueue mutated state: %+v -> %+v, events %d -> %d, intents %d -> %d", before, after, eventsBefore, eventsAfter, intentsBefore, intentsAfter)
			}
		})
	}
}
