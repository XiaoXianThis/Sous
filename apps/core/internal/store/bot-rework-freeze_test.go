package store

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
)

func (f agentStoreFixture) reworkApprovalSource(t *testing.T, historical bool) (BotReworkRequest, MergeCandidate, ManualMergeApproval) {
	t.Helper()
	a := f.start(t, f.task(t, "p", "rework", true))
	c := f.deliveryCandidate(t, a)
	var old ManualMergeApproval
	if historical {
		c = f.blockForManualMergeApproval(t, c)
		old = mergeApprovalFixture(c, f.now)
		botWrite(t, f.st, func(w *Writer) error {
			if err := w.RecordManualMergeApproval(old); err != nil {
				return err
			}
			q, err := w.MergeQueue(c.ProjectID)
			if err != nil {
				return err
			}
			if _, err := w.EnqueueManualMerge(reworkManualIntent(c, old.ID), q.Version); err != nil {
				return err
			}
			c, err = w.MergeCandidate(c.TaskID, c.Revision)
			return err
		})
	}
	_, r := f.finishReworkSource(t, a, f.reviewForMergePins(t, c), mergeReviewRequired)
	botWrite(t, f.st, func(w *Writer) error { var err error; c, err = w.MergeCandidate(r.TaskID, r.SourceRev); return err })
	return r, c, old
}

func reworkManualIntent(c MergeCandidate, id string) ManualMergeIntent {
	return ManualMergeIntent{ID: id, ProjectID: c.ProjectID, TaskID: c.TaskID, Revision: c.Revision, RuntimeEpoch: c.RuntimeEpoch}
}

func TestBotReworkFreezeSurvivesBlockedAndReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "freeze.db")
	f := newAgentStoreFixtureAt(t, path)
	r, c, old := f.reworkApprovalSource(t, true)
	i := acceptRework(t, f, r)
	botWrite(t, f.st, func(w *Writer) error {
		_, err := w.AdvanceBotRework(i.TaskID, i.IntentSeq, i.Version, BotReworkBlocked, "preparation-failed", f.now)
		return err
	})
	f.st = messagingStoreReopen(t, f.st, path)
	a := mergeApprovalFixture(c, f.now)
	a.ID = "new-approval"
	for name, apply := range map[string]func(*Writer) error{
		"create approval":             func(w *Writer) error { return w.RecordManualMergeApproval(a) },
		"consume historical approval": func(w *Writer) error { return w.ConsumeManualMergeApproval(old.ID, "apply-entry") },
		"enqueue new": func(w *Writer) error {
			_, err := w.EnqueueManualMerge(reworkManualIntent(c, a.ID), c.Version)
			return err
		},
		"replay prior enqueue": func(w *Writer) error {
			_, err := w.EnqueueManualMerge(reworkManualIntent(c, old.ID), c.Version)
			return err
		},
		"discard": func(w *Writer) error { _, err := w.ApplyDeliveryAction(c.TaskID, "discard", c.Revision); return err },
		"queue projection": func(w *Writer) error {
			queued := c
			queued.State = "queued"
			queued.ExpectedTargetOID, queued.CandidateTreeOID = "", ""
			return writeMergePinChange(w, queued, nil, nil)
		},
	} {
		t.Run(name, func(t *testing.T) { agentWriteError(t, f.st, ErrBotConflict, apply) })
	}
	botWrite(t, f.st, func(w *Writer) error {
		got, err := w.MergeCandidate(c.TaskID, c.Revision)
		if err != nil || got.Version != c.Version || got.State != c.State {
			t.Fatalf("frozen candidate changed: %+v %v", got, err)
		}
		if got, err := w.ManualMergeApproval(old.ID); err != nil || got != old {
			t.Fatalf("historical approval changed: %+v %v", got, err)
		}
		if _, err := w.ManualMergeApproval(a.ID); !errors.Is(err, ErrNotFound) {
			t.Fatalf("failed approval was recorded: %v", err)
		}
		return nil
	})
}

func (f agentStoreFixture) reworkRetrySource(t *testing.T, code string) (BotReworkRequest, MergeCandidate) {
	t.Helper()
	a := f.start(t, f.task(t, "p", "rework", true))
	c := f.reviewForMergePins(t, f.deliveryCandidateWithOID(t, a, strings.Repeat("a", 40)))
	botWrite(t, f.st, func(w *Writer) error {
		if _, err := w.tx.Exec(`INSERT INTO auto_work_grants(project_id,directory,identity,model,epoch,since_seq) VALUES(?,?,?,?,?,?)`, c.ProjectID, "fixture", "fixture", "model", "epoch", c.Version); err != nil {
			return err
		}
		if code != "review_failed" {
			return nil
		}
		verdict := event.New(event.TaskReviewed, event.ActorSupervisor, "", map[string]any{
			"candidate": map[string]any{
				"TaskID": c.TaskID, "ProjectID": c.ProjectID, "Revision": c.Revision,
				"ManifestDigest": c.ManifestDigest, "TargetRef": c.TargetRef, "CandidateOID": c.CandidateOID,
				"TargetOID": "fixture-target", "CandidateTreeOID": "fixture-tree",
			},
			"policy_version": 1, "hard_gate_ok": true, "verified": true,
			"require_independent": true, "independent_ok": false, "pass": false,
		})
		verdict.TaskID = c.TaskID
		e, err := w.Append(verdict)
		c.ReviewSeq = e.Seq
		return err
	})
	_, r := f.finishReworkSource(t, a, c, code)
	botWrite(t, f.st, func(w *Writer) error { var err error; c, err = w.MergeCandidate(r.TaskID, r.SourceRev); return err })
	return r, c
}

func TestBotReworkFreezeCompetesWithOrdinaryDelivery(t *testing.T) {
	for _, action := range []string{"approval", "approval_and_enqueue", "retry_review"} {
		t.Run(action, func(t *testing.T) {
			f := newAgentStoreFixture(t)
			var r BotReworkRequest
			var c MergeCandidate
			if action != "retry_review" {
				r, c, _ = f.reworkApprovalSource(t, false)
			} else {
				r, c = f.reworkRetrySource(t, "review_failed")
			}
			start := make(chan struct{})
			result := make(chan error, 2)
			for _, apply := range []func(*Writer) error{
				func(w *Writer) error { _, _, err := w.AcceptBotRework(r, f.now); return err },
				func(w *Writer) error {
					if action == "retry_review" {
						_, err := w.RetryDeliveryReview(c.TaskID, c.Revision, c.CandidateOID, c.Version)
						return err
					}
					a := mergeApprovalFixture(c, f.now)
					if err := w.RecordManualMergeApproval(a); err != nil || action == "approval" {
						return err
					}
					q, err := w.MergeQueue(c.ProjectID)
					if err != nil {
						return err
					}
					_, err = w.EnqueueManualMerge(reworkManualIntent(c, a.ID), q.Version)
					return err
				},
			} {
				go func() {
					<-start
					_, _, err := f.st.Write(t.Context(), apply)
					result <- err
				}()
			}
			close(start)
			wins := 0
			for range 2 {
				if err := <-result; err == nil {
					wins++
				} else if !errors.Is(err, ErrBotConflict) {
					t.Fatal(err)
				}
			}
			if wins != 1 {
				t.Fatalf("got %d winners, want one", wins)
			}
		})
	}
}

func TestBotReworkFreezePreservesUnfrozenSameRevisionActions(t *testing.T) {
	for _, tc := range []struct {
		code, action string
		frozen       bool
	}{
		{"review_failed", "retry_review", true},
		{"review_failed", "retry_review", false},
		{"target_moved", "requeue", false},
	} {
		name := tc.action + "/unfrozen"
		if tc.frozen {
			name = tc.action + "/frozen"
		}
		t.Run(name, func(t *testing.T) {
			f := newAgentStoreFixture(t)
			r, c := f.reworkRetrySource(t, tc.code)
			if tc.frozen {
				acceptRework(t, f, r)
			}
			apply := func(w *Writer) error {
				var seq int64
				var err error
				if tc.action == "retry_review" {
					seq, err = w.RetryDeliveryReview(c.TaskID, c.Revision, c.CandidateOID, c.Version)
				} else {
					seq, err = w.ApplyDeliveryAction(c.TaskID, "requeue", c.Revision)
				}
				if err != nil {
					return err
				}
				got, err := w.MergeCandidate(c.TaskID, c.Revision)
				if err != nil || got.Revision != c.Revision || got.CandidateOID != c.CandidateOID || got.State != "queued" || got.ManualReviewAfter != seq || (got.RetryReviewAfter == seq) != (tc.action == "retry_review") {
					t.Fatalf("same revision action changed its semantics: %+v %v", got, err)
				}
				return nil
			}
			if tc.frozen {
				agentWriteError(t, f.st, ErrBotConflict, apply)
			} else {
				botWrite(t, f.st, apply)
			}
		})
	}
}
