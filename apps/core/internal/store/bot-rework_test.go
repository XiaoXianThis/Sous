package store

import (
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
)

func (f agentStoreFixture) reworkSource(t *testing.T) (AgentRef, BotReworkRequest) {
	t.Helper()
	a := f.start(t, f.task(t, "p", "rework", true))
	c := f.reviewForMergePins(t, f.deliveryCandidate(t, a))
	return f.finishReworkSource(t, a, c, "review_failed")
}

func (f agentStoreFixture) finishReworkSource(t *testing.T, a AgentRef, c MergeCandidate, code string) (AgentRef, BotReworkRequest) {
	t.Helper()
	r := BotReworkRequest{TaskID: a.TaskID, LeadBotID: a.BotID, SourceRev: c.Revision,
		TurnNo: 1, ToolStepKey: "rework-step", RequestHash: "request-digest", TargetOID: "target",
		Instruction: "Correct the current candidate", PriorLeaseID: "lease-" + a.TaskID, DrainEvidenceID: "old-process-exited"}
	botWrite(t, f.st, func(w *Writer) error {
		c.State = "blocked"
		if code == mergeReviewRequired {
			c.ExpectedTargetOID, c.CandidateTreeOID = "newly-displayed-target", "newly-displayed-tree"
		}
		todo := MergeTodo{TaskID: a.TaskID, Revision: c.Revision, Code: code}
		if code == "review_failed" && c.ReviewSeq > 0 {
			todo.Reason = "review_failed"
		}
		if err := writeMergePinChange(w, c, nil, &todo); err != nil {
			return err
		}
		if err := w.ReleaseResourceLease(LeaseRelease{LeaseID: r.PriorLeaseID, RuntimeEpoch: a.RuntimeEpoch, Kind: "exited", EvidenceID: r.DrainEvidenceID}); err != nil {
			return err
		}
		copy, err := w.CopyLease(a.CopyID)
		if err != nil {
			return err
		}
		copy.State = "retained"
		if err := w.PutCopyLease(copy, copy.Version); err != nil {
			return err
		}
		a.State = "ended"
		if err := w.PutAgent(a, a.Version); err != nil {
			return err
		}
		if _, err := w.tx.Exec(`UPDATE auto_work SET state='done' WHERE id=?`, a.TaskID); err != nil {
			return err
		}
		if c, err = w.MergeCandidate(a.TaskID, c.Revision); err != nil {
			return err
		}
		if a, err = w.Agent(a.ID); err != nil {
			return err
		}
		if copy, err = w.CopyLease(a.CopyID); err != nil {
			return err
		}
		// Fixture only: A2 is responsible for authenticating the source event.
		r.SourceSeq, r.SourceVersion, r.ExpectedAgentVersion, r.ExpectedCopyVersion = c.Version, c.Version, a.Version, copy.Version
		return nil
	})
	return a, r
}

func acceptRework(t *testing.T, f agentStoreFixture, r BotReworkRequest) BotReworkIntent {
	t.Helper()
	var i BotReworkIntent
	botWrite(t, f.st, func(w *Writer) error {
		var fresh bool
		var err error
		i, fresh, err = w.AcceptBotRework(r, f.now)
		if err == nil && (!fresh || i.State != BotReworkAccepted || i.IntentSeq != i.Version || i.NextRev != r.SourceRev+1) {
			return fmt.Errorf("wrong new intent: %+v fresh=%t", i, fresh)
		}
		return err
	})
	return i
}

func (f agentStoreFixture) reworkLease(a AgentRef, id string) ResourceLease {
	l := f.lease(a, id)
	l.AgentID, l.RuntimeEpoch = a.ID, a.RuntimeEpoch+1
	return l
}

func readReworkLease(t *testing.T, st *Store, id string) (ResourceLease, error) {
	t.Helper()
	r, err := agentRecord[resourceLeaseRecord](t.Context(), st.db, `SELECT record FROM bot_work_leases WHERE id=?`, id)
	return r.ResourceLease, err
}

func TestBotReworkReopenAndFence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rework.db")
	f := newAgentStoreFixtureAt(t, path)
	a, r := f.reworkSource(t)
	bad := r
	bad.DrainEvidenceID = "wrong-drain"
	agentWriteError(t, f.st, ErrBotConflict, func(w *Writer) error {
		_, _, err := w.AcceptBotRework(bad, f.now)
		return err
	})
	if frozen, err := f.st.BotReworkFrozen(t.Context(), r.TaskID, r.SourceRev); err != nil || frozen {
		t.Fatalf("rejected request froze source: %t %v", frozen, err)
	}
	i := acceptRework(t, f, r)
	f.st = messagingStoreReopen(t, f.st, path)
	if got, err := f.st.BotRework(t.Context(), r.TaskID, i.IntentSeq); err != nil || got != i {
		t.Fatalf("reopen intent = %+v, %v", got, err)
	}
	old := f.reworkLease(a, "wrong-epoch")
	old.RuntimeEpoch--
	l := f.reworkLease(a, "replacement")
	var claimed BotReworkIntent
	evs := botWrite(t, f.st, func(w *Writer) error {
		if _, err := w.ClaimBotRework(r.TaskID, i.IntentSeq, i.Version, old, f.limits()); !errors.Is(err, ErrBotConflict) {
			return fmt.Errorf("old epoch claim = %v", err)
		}
		if _, err := w.ResourceLease(old.ID); !errors.Is(err, ErrNotFound) {
			return fmt.Errorf("rejected claim left a lease: %v", err)
		}
		var err error
		claimed, err = w.ClaimBotRework(r.TaskID, i.IntentSeq, i.Version, l, f.limits())
		return err
	})
	if claimed.State != BotReworkPreparing || claimed.Version <= i.Version || claimed.LeaseID != l.ID || claimed.RuntimeEpoch != l.RuntimeEpoch || len(evs) == 0 {
		t.Fatalf("claim = %+v, events=%d", claimed, len(evs))
	}
	agentWriteError(t, f.st, ErrBotConflict, func(w *Writer) error {
		_, err := w.AdvanceBotRework(r.TaskID, i.IntentSeq, i.Version, BotReworkBlocked, "stale", f.now)
		return err
	})
	agentWriteError(t, f.st, ErrBotConflict, func(w *Writer) error {
		_, err := w.AdvanceBotRework(r.TaskID, i.IntentSeq, claimed.Version, BotReworkRunning, "unproven-generation", f.now)
		return err
	})
	var blocked BotReworkIntent
	botWrite(t, f.st, func(w *Writer) error {
		var err error
		blocked, err = w.AdvanceBotRework(r.TaskID, i.IntentSeq, claimed.Version, BotReworkBlocked, "unknown-host-effect", f.now)
		return err
	})
	f.st = messagingStoreReopen(t, f.st, path)
	botWrite(t, f.st, func(w *Writer) error {
		got, fresh, err := w.AcceptBotRework(r, f.now)
		if err != nil || fresh || got != blocked || got.BlockedFrom != BotReworkPreparing || got.State != BotReworkBlocked {
			return fmt.Errorf("blocked replay = %+v %t %v", got, fresh, err)
		}
		if frozen, err := w.BotReworkFrozen(r.TaskID, r.SourceRev); err != nil || !frozen {
			return fmt.Errorf("source freeze lost: %t %v", frozen, err)
		}
		if frozen, err := w.BotReworkFrozen(r.TaskID, i.NextRev); err != nil || frozen {
			return fmt.Errorf("source freeze leaked to next generation: %t %v", frozen, err)
		}
		return nil
	})
	if lease, err := readReworkLease(t, f.st, l.ID); err != nil || lease.State != "active" {
		t.Fatalf("blocking inferred lease settlement: %+v %v", lease, err)
	}
}

func TestBotReworkConcurrentAcceptAndClaim(t *testing.T) {
	f := newAgentStoreFixture(t)
	a, r := f.reworkSource(t)
	var intents [2]BotReworkIntent
	race := func(apply func(int, *Writer) error) int {
		t.Helper()
		start := make(chan struct{})
		var wg sync.WaitGroup
		var errs [2]error
		for n := range errs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				_, _, errs[n] = f.st.Write(t.Context(), func(w *Writer) error { return apply(n, w) })
			}()
		}
		close(start)
		wg.Wait()
		switch {
		case errs[0] == nil && errors.Is(errs[1], ErrBotConflict):
			return 0
		case errs[1] == nil && errors.Is(errs[0], ErrBotConflict):
			return 1
		default:
			t.Fatalf("wanted one winner and one conflict, got %v", errs)
			return -1
		}
	}
	winner := race(func(n int, w *Writer) error {
		req := r
		req.ToolStepKey = fmt.Sprintf("step-%d", n)
		var fresh bool
		var err error
		intents[n], fresh, err = w.AcceptBotRework(req, f.now)
		if err == nil && !fresh {
			return errors.New("distinct request was treated as replay")
		}
		return err
	})
	i := intents[winner]
	agentWriteError(t, f.st, ErrBotConflict, func(w *Writer) error {
		req := i.BotReworkRequest
		req.Instruction += " with a different payload"
		_, _, err := w.AcceptBotRework(req, f.now)
		return err
	})
	leases := [2]ResourceLease{f.reworkLease(a, "race-one"), f.reworkLease(a, "race-two")}
	winner = race(func(n int, w *Writer) error {
		_, err := w.ClaimBotRework(r.TaskID, i.IntentSeq, i.Version, leases[n], f.limits())
		return err
	})
	if got, err := f.st.BotRework(t.Context(), r.TaskID, i.IntentSeq); err != nil || got.LeaseID != leases[winner].ID || got.State != BotReworkPreparing {
		t.Fatalf("winning claim = %+v %v", got, err)
	}
	if _, err := readReworkLease(t, f.st, leases[1-winner].ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("losing lease exists: %v", err)
	}
}

func TestBotReworkNewRevisionHandoff(t *testing.T) {
	path := filepath.Join(t.TempDir(), "handoff.db")
	f := newAgentStoreFixtureAt(t, path)
	a, r := f.reworkSource(t)
	i := acceptRework(t, f, r)
	l := f.reworkLease(a, "new-generation")
	advance := func(w *Writer, next BotReworkState, evidence string) error {
		out, err := w.AdvanceBotRework(i.TaskID, i.IntentSeq, i.Version, next, evidence, f.now)
		if err == nil {
			i = out
		}
		return err
	}
	botWrite(t, f.st, func(w *Writer) error {
		var err error
		if i, err = w.ClaimBotRework(i.TaskID, i.IntentSeq, i.Version, l, f.limits()); err != nil {
			return err
		}
		copy, err := w.CopyLease(a.CopyID)
		if err != nil {
			return err
		}
		copy.State, copy.RuntimeEpoch, copy.CandidateRev, copy.SourceBaseOID = "active", i.RuntimeEpoch, i.NextRev, i.TargetOID
		copy.BaseManifestDigest = "new-base-manifest"
		if err := w.PutCopyLease(copy, copy.Version); err != nil {
			return err
		}
		a.State, a.RuntimeEpoch = "running", i.RuntimeEpoch
		if err := w.PutAgent(a, a.Version); err != nil {
			return err
		}
		return advance(w, BotReworkRunning, "loaded-original-session")
	})
	c := MergeCandidate{TaskID: i.TaskID, ProjectID: i.ProjectID, CopyID: i.CopyID, Revision: i.NextRev, RuntimeEpoch: i.RuntimeEpoch,
		BranchRef: i.BranchRef, TargetRef: i.TargetRef, SourceBaseOID: i.TargetOID, CandidateOID: "replacement-oid", SourceTreeOID: "replacement-tree",
		ManifestDigest: "replacement-manifest", State: "branch_intended"}
	botWrite(t, f.st, func(w *Writer) error {
		var err error
		if c.SourceCheckpointSeq, err = w.RecordCheckpoint(Checkpoint{CopyID: c.CopyID, RuntimeEpoch: c.RuntimeEpoch, CandidateRev: c.Revision,
			ManifestDigest: "replacement-checkpoint", Paths: []string{"src/file.go"}, ObservedAt: f.now}); err != nil {
			return err
		}
		if err := writeMergePinChange(w, c, nil, nil); err != nil {
			return err
		}
		if err := advance(w, BotReworkPublishPending, "before-drain"); !errors.Is(err, ErrBotConflict) {
			return fmt.Errorf("undrained publish = %v", err)
		}
		if a, err = w.Agent(a.ID); err != nil {
			return err
		}
		a.State = "ended"
		if err := w.PutAgent(a, a.Version); err != nil {
			return err
		}
		if err := w.ReleaseResourceLease(LeaseRelease{LeaseID: l.ID, RuntimeEpoch: i.RuntimeEpoch, Kind: "exited", EvidenceID: "new-process-exited"}); err != nil {
			return err
		}
		copy, err := w.CopyLease(a.CopyID)
		if err != nil {
			return err
		}
		copy.State = "retained"
		if err := w.PutCopyLease(copy, copy.Version); err != nil {
			return err
		}
		return advance(w, BotReworkPublishPending, "new-branch-intent")
	})
	fresh := i
	botWrite(t, f.st, func(w *Writer) error {
		var err error
		if c, err = w.MergeCandidate(i.TaskID, i.NextRev); err != nil {
			return err
		}
		if _, err := w.ReserveBotReworkBranchAttempt(i, c.Version+1, f.now); !errors.Is(err, ErrBotConflict) {
			return fmt.Errorf("wrong branch intent reservation = %v", err)
		}
		return nil
	})
	type reservation struct {
		intent BotReworkIntent
		err    error
	}
	start := make(chan struct{})
	results := make(chan reservation, 2)
	for range 2 {
		go func() {
			<-start
			var got BotReworkIntent
			_, _, err := f.st.Write(t.Context(), func(w *Writer) (err error) {
				got, err = w.ReserveBotReworkBranchAttempt(fresh, c.Version, f.now)
				return err
			})
			results <- reservation{got, err}
		}()
	}
	close(start)
	wins := 0
	for range 2 {
		got := <-results
		if got.err == nil {
			i = got.intent
			wins++
		} else if !errors.Is(got.err, ErrBotConflict) {
			t.Fatal(got.err)
		}
	}
	if wins != 1 || i.State != BotReworkPublishPending || i.BranchAttemptSeq != i.Version || i.BranchIntentSeq != c.Version {
		t.Fatalf("wrong reservation: wins=%d intent=%+v", wins, i)
	}
	f.st = messagingStoreReopen(t, f.st, path)
	botWrite(t, f.st, func(w *Writer) error {
		if err := w.EnableBotAgents(); err != nil {
			return err
		}
		live, err := w.BotRework(i.TaskID, i.IntentSeq)
		if err != nil || live != i {
			return fmt.Errorf("reservation did not survive reopen: %+v %v", live, err)
		}
		for _, pin := range []BotReworkIntent{fresh, live} {
			if _, err := w.ReserveBotReworkBranchAttempt(pin, c.Version, f.now); !errors.Is(err, ErrBotConflict) {
				return fmt.Errorf("publication replay = %v", err)
			}
		}
		return nil
	})
	botWrite(t, f.st, func(w *Writer) error {
		if err := advance(w, BotReworkReviewPending, "before-observation"); !errors.Is(err, ErrBotConflict) {
			return fmt.Errorf("unobserved branch queued = %v", err)
		}
		var err error
		if c, err = w.MergeCandidate(i.TaskID, i.NextRev); err != nil {
			return err
		}
		c.ReadySeq, c.State = c.Version, "queued"
		proof := PublishEvidence{TaskID: c.TaskID, CandidateRev: c.Revision, RuntimeEpoch: c.RuntimeEpoch, IntentSeq: c.ReadySeq,
			Kind: "branch", Outcome: "applied", ObservedResultOID: c.CandidateOID, ObservedResultTreeOID: c.SourceTreeOID,
			ManifestDigest: c.ManifestDigest, EvidenceID: "new-branch-observation", ObservedAt: f.now}
		if err := writeMergePinChange(w, c, &proof, nil); err != nil {
			return err
		}
		if c, err = w.MergeCandidate(i.TaskID, i.NextRev); err != nil {
			return err
		}
		return advance(w, BotReworkReviewPending, proof.EvidenceID)
	})
	c = f.reviewForMergePins(t, c)
	botWrite(t, f.st, func(w *Writer) error {
		c.State, c.ExpectedTargetOID, c.CandidateTreeOID, c.PolicyVersion = "blocked", i.TargetOID, "reviewed-result-tree", 1
		putReview := func(rev int64) error {
			ev := event.New(event.TaskReviewed, event.ActorSupervisor, "", map[string]any{
				"verified": true, "hard_gate_ok": true, "policy_version": c.PolicyVersion, "require_independent": true, "independent_ok": true,
				"candidate": map[string]any{"TaskID": c.TaskID, "ProjectID": c.ProjectID, "Revision": rev,
					"TargetRef": c.TargetRef, "TargetOID": c.ExpectedTargetOID, "CandidateOID": c.CandidateOID,
					"CandidateTreeOID": c.CandidateTreeOID, "ManifestDigest": c.ManifestDigest},
			})
			ev.TaskID = c.TaskID
			ev, err := w.Append(ev)
			if err != nil {
				return err
			}
			c.ReviewSeq = ev.Seq
			if err := writeMergePinChange(w, c, nil, &MergeTodo{TaskID: c.TaskID, Revision: c.Revision, Code: mergeReviewRequired, Reason: "needs_review"}); err != nil {
				return err
			}
			c, err = w.MergeCandidate(c.TaskID, c.Revision)
			return err
		}
		if err := putReview(i.SourceRev); err != nil {
			return err
		}
		if err := advance(w, BotReworkAwaitingApproval, "wrong-revision-review"); !errors.Is(err, ErrBotConflict) {
			return fmt.Errorf("accepted review from old revision: %v", err)
		}
		if err := putReview(i.NextRev); err != nil {
			return err
		}
		return advance(w, BotReworkAwaitingApproval, "new-revision-review")
	})
	botWrite(t, f.st, func(w *Writer) error {
		original, err := w.MergeCandidate(r.TaskID, r.SourceRev)
		if err != nil || original.Version != r.SourceVersion || original.CandidateOID != i.SourceOID {
			return fmt.Errorf("source changed: %+v %v", original, err)
		}
		if i.State != BotReworkAwaitingApproval || c.State != "blocked" {
			return fmt.Errorf("handoff is not awaiting approval: %v %v", i.State, c.State)
		}
		return nil
	})
}

func TestBotReworkClaimRollsBackAcquiredLease(t *testing.T) {
	f := newAgentStoreFixture(t)
	a, r := f.reworkSource(t)
	i := acceptRework(t, f, r)
	l := f.reworkLease(a, "rolled-back-lease")
	evs := botWrite(t, f.st, func(w *Writer) error {
		// Force failure after the nested lease acquisition has succeeded.
		if _, err := w.tx.Exec(`CREATE TEMP TRIGGER reject_rework_update BEFORE UPDATE ON bot_rework_intents
 BEGIN SELECT RAISE(ABORT,'test rejected ledger update'); END`); err != nil {
			return err
		}
		if _, err := w.ClaimBotRework(i.TaskID, i.IntentSeq, i.Version, l, f.limits()); !errors.Is(err, ErrBotConflict) {
			return fmt.Errorf("failed ledger update = %v", err)
		}
		_, err := w.tx.Exec(`DROP TRIGGER reject_rework_update`)
		return err
	})
	if len(evs) != 0 {
		t.Fatalf("rolled-back claim leaked events: %+v", evs)
	}
	if _, err := readReworkLease(t, f.st, l.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("rolled-back claim leaked lease: %v", err)
	}
	botWrite(t, f.st, func(w *Writer) error {
		_, err := w.ClaimBotRework(i.TaskID, i.IntentSeq, i.Version, l, f.limits())
		return err
	})
}

func TestBotReworkEffectAuthorityFencesAncestorChanges(t *testing.T) {
	f := newAgentStoreFixture(t)
	a, r := f.reworkSource(t)
	// Give this journal a multi-hop chain without changing the leaf during
	// the subsequent authority checks. SQL only seeds the ancestor fixture.
	botWrite(t, f.st, func(w *Writer) error {
		if _, err := w.tx.Exec(`INSERT INTO bot_delegations(id,message_id,issuer,assignee,bot_id,project_id,parent_id,source_kind,source_seq,task_index,scope,expires_at,revision,state,created_at)
 SELECT 'ancestor',?, 'bot:supervisor',issuer,bot_id,project_id,NULL,source_kind,source_seq,task_index,scope,expires_at,revision,state,created_at
 FROM bot_delegations WHERE id=?`, "root-"+a.TaskID, a.DelegationID); err != nil {
			return err
		}
		_, err := w.tx.Exec(`UPDATE bot_delegations SET parent_id='ancestor',source_kind='delegate' WHERE id=?`, a.DelegationID)
		return err
	})
	i := acceptRework(t, f, r)
	l := f.reworkLease(a, "effect-authority")
	var claimed BotReworkIntent
	var leaf BotDelegation
	botWrite(t, f.st, func(w *Writer) error {
		var err error
		if claimed, err = w.ClaimBotRework(r.TaskID, i.IntentSeq, i.Version, l, f.limits()); err != nil {
			return err
		}
		if _, err := w.CheckBotReworkAuthority(i, f.now); !errors.Is(err, ErrBotConflict) {
			return fmt.Errorf("stale generation = %v", err)
		}
		if _, err := w.CheckBotReworkAuthority(claimed, f.now); err != nil {
			return err
		}
		leaf, err = w.BotDelegation(a.DelegationID)
		return err
	})
	botWrite(t, f.st, func(w *Writer) error {
		parent, err := w.BotDelegation("ancestor")
		if err != nil {
			return err
		}
		parent.Revision++
		parent.Scope = []byte(`{"paths":["src/narrower"]}`)
		_, err = w.Append(botEvent(event.BotDelegationPut, event.ActorSystem, "", f.now, parent.BotDelegationPayload))
		return err
	})
	botWrite(t, f.st, func(w *Writer) error {
		current, err := w.BotDelegation(a.DelegationID)
		if err != nil || current.Revision != leaf.Revision || string(current.Scope) != string(leaf.Scope) {
			return fmt.Errorf("fixture changed the leaf: %+v %v", current, err)
		}
		if _, err := w.CheckBotReworkAuthority(claimed, f.now); !errors.Is(err, ErrBotConflict) {
			return fmt.Errorf("changed active ancestor = %v", err)
		}
		return nil
	})
}

func TestBotReworkClaimRejectsInvalidatedPins(t *testing.T) {
	for _, name := range []string{"authority-revision", "authority-expired", "todo", "copy"} {
		t.Run(name, func(t *testing.T) {
			f := newAgentStoreFixture(t)
			a, r := f.reworkSource(t)
			i := acceptRework(t, f, r)
			lim := f.limits()
			botWrite(t, f.st, func(w *Writer) error {
				switch name {
				case "authority-revision", "authority-expired":
					d, err := w.BotDelegation(i.DelegationID)
					if err != nil {
						return err
					}
					if name == "authority-expired" {
						lim.Now = d.ExpiresAt
						return nil
					}
					d.Revision++
					d.Scope = []byte(`{"paths":["src/narrower"]}`)
					_, err = w.Append(botEvent(event.BotDelegationPut, event.ActorSystem, "", f.now, d.BotDelegationPayload))
					return err
				case "todo":
					_, err := w.tx.Exec(`UPDATE bot_todos SET closed_at=? WHERE source_id=? AND kind='blocked_change'`, f.now, i.TaskID)
					return err
				default:
					copy, err := w.CopyLease(a.CopyID)
					if err != nil {
						return err
					}
					copy.State = "released"
					return w.PutCopyLease(copy, copy.Version)
				}
			})
			l := f.reworkLease(a, "never-acquired")
			// Handle the conflict in the writer and commit, as a scheduler does.
			botWrite(t, f.st, func(w *Writer) error {
				if _, err := w.ClaimBotRework(r.TaskID, i.IntentSeq, i.Version, l, lim); !errors.Is(err, ErrBotConflict) && !(name == "todo" && errors.Is(err, ErrNotFound)) {
					return fmt.Errorf("invalidated claim = %v", err)
				}
				return nil
			})
			if _, err := readReworkLease(t, f.st, l.ID); !errors.Is(err, ErrNotFound) {
				t.Fatalf("invalid claim left a lease: %v", err)
			}
			if got, err := f.st.BotRework(t.Context(), r.TaskID, i.IntentSeq); err != nil || got != i {
				t.Fatalf("invalid claim changed intent: %+v %v", got, err)
			}
		})
	}
}
