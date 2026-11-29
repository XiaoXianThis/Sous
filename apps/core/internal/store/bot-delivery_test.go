package store

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"testing"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
)

func (f agentStoreFixture) deliveryCandidate(t *testing.T, a AgentRef) MergeCandidate {
	t.Helper()
	return f.deliveryCandidateWithOID(t, a, "commit-"+a.TaskID)
}

func (f agentStoreFixture) deliveryCandidateWithOID(t *testing.T, a AgentRef, oid string) MergeCandidate {
	t.Helper()
	copy, err := f.st.CopyLease(t.Context(), a.CopyID)
	if err != nil {
		t.Fatal(err)
	}
	c := MergeCandidate{TaskID: a.TaskID, ProjectID: a.ProjectID, CopyID: a.CopyID, Revision: 1, RuntimeEpoch: a.RuntimeEpoch,
		TargetRef: copy.TargetRef, BranchRef: "refs/heads/sous/" + a.TaskID, SourceBaseOID: copy.SourceBaseOID, CandidateOID: oid,
		SourceTreeOID: "source-tree-" + a.TaskID, ManifestDigest: "manifest-" + a.TaskID, State: "branch_intended"}
	botWrite(t, f.st, func(w *Writer) error {
		var err error
		c.SourceCheckpointSeq, err = w.RecordCheckpoint(Checkpoint{CopyID: c.CopyID, RuntimeEpoch: c.RuntimeEpoch, CandidateRev: c.Revision,
			ManifestDigest: "copy-tree-" + c.TaskID, Paths: []string{"src/file.go"}, ObservedAt: f.now})
		if err != nil {
			return err
		}
		q, err := w.MergeQueue(c.ProjectID)
		if err != nil {
			return err
		}
		_, err = w.ApplyMergeQueueChange(c.ProjectID, q.Version, MergeQueueChange{Entries: []MergeCandidate{c}})
		return err
	})
	branch, err := f.st.MergeBranchIntent(t.Context(), c.TaskID, c.Revision)
	if err != nil || branch.Version <= 0 || branch.BranchRef != c.BranchRef || branch.CandidateTreeOID != "" || branch.SourceTreeOID != c.SourceTreeOID || branch.SourceCheckpointSeq != c.SourceCheckpointSeq {
		t.Fatalf("wrong branch intent: %+v %v", branch, err)
	}
	if _, err := f.st.MergePublishEvidence(t.Context(), c.TaskID, c.Revision, branch.Version); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ref appeared published before observation: %v", err)
	}
	proof := PublishEvidence{TaskID: c.TaskID, CandidateRev: c.Revision, RuntimeEpoch: c.RuntimeEpoch, IntentSeq: branch.Version,
		Kind: "branch", Outcome: "applied", ObservedResultOID: c.CandidateOID, ObservedResultTreeOID: c.SourceTreeOID,
		ManifestDigest: c.ManifestDigest, EvidenceID: "branch-" + c.TaskID, ObservedAt: f.now}
	c.Version, c.State, c.ReadySeq = branch.Version, "queued", branch.Version
	botWrite(t, f.st, func(w *Writer) error {
		q, err := w.MergeQueue(c.ProjectID)
		if err != nil {
			return err
		}
		if _, err := w.ApplyMergeQueueChange(c.ProjectID, q.Version, MergeQueueChange{Entries: []MergeCandidate{c}, Evidence: &proof}); err != nil {
			return err
		}
		c, err = w.MergeCandidate(c.TaskID, c.Revision)
		return err
	})
	if got, err := f.st.MergeBranchIntent(t.Context(), c.TaskID, c.Revision); err != nil || got.Version != branch.Version || got.State != "branch_intended" {
		t.Fatalf("queue transition lost original branch intent: %+v %v", got, err)
	}
	if got, err := f.st.MergePublishEvidence(t.Context(), c.TaskID, c.Revision, branch.Version); err != nil || got != proof {
		t.Fatalf("lost branch publication evidence: %+v %v", got, err)
	}
	return c
}

func TestBotDeliveryQueueCASRankDependenciesAndManualIntent(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "hub.db")
	f := newAgentStoreFixtureAt(t, path)
	a := f.start(t, f.task(t, "p", "a", true))
	b := f.start(t, f.task(t, "p", "b", true))
	ca, cb := f.deliveryCandidate(t, a), f.deliveryCandidate(t, b)
	initial, err := f.st.MergeQueue(ctx, "p")
	if err != nil || initial.NextTaskID != a.TaskID {
		t.Fatalf("initial FIFO: %+v %v", initial, err)
	}
	cb.Rank = 1
	cb.Dependencies = []MergeDependency{{TaskID: ca.TaskID, Needs: "merged_base"}}
	step := MergeOrderStep{BotID: b.BotID, ProjectID: b.ProjectID, TaskID: b.TaskID, StepKey: "step", ArgsHash: "order-hash"}
	order := MergeQueueChange{Entries: []MergeCandidate{cb}, Order: &step}
	var orderVersion int64
	botWrite(t, f.st, func(w *Writer) error {
		var err error
		orderVersion, err = w.ApplyMergeQueueChange("p", initial.Version, order)
		return err
	})
	if evs := botWrite(t, f.st, func(w *Writer) error {
		n, err := w.ApplyMergeQueueChange("p", initial.Version, order)
		if err != nil || n != orderVersion {
			return fmt.Errorf("replay version %d: %w", n, err)
		}
		return nil
	}); len(evs) != 0 {
		t.Fatalf("order replay appended events: %+v", evs)
	}
	if r, found, err := f.st.ReplayMergeOrder(ctx, step); err != nil || !found || r.QueueVersion != orderVersion || r.MergeState != "queued" {
		t.Fatalf("order receipt: %+v %v %v", r, found, err)
	}
	drift := step
	drift.ArgsHash = "different-hash"
	if _, _, err := f.st.ReplayMergeOrder(ctx, drift); !errors.Is(err, ErrBotConflict) {
		t.Fatalf("reused step accepted different hash: %v", err)
	}
	after, err := f.st.MergeQueue(ctx, "p")
	if err != nil || after.Version != orderVersion || len(after.Entries) != 2 || after.Entries[0].TaskID != b.TaskID || after.NextTaskID != a.TaskID {
		t.Fatalf("rank bypassed a dependency or queue lost rank: %+v %v", after, err)
	}
	agentWriteError(t, f.st, ErrBotConflict, func(w *Writer) error {
		wrong := after.Entries[0]
		wrong.State = "reviewing"
		_, err := w.ApplyMergeQueueChange("p", after.Version, MergeQueueChange{Entries: []MergeCandidate{wrong}})
		return err
	})
	ca = f.blockForManualMergeApproval(t, ca)
	intent := ManualMergeIntent{ID: "owner-request", ProjectID: a.ProjectID, TaskID: a.TaskID, Revision: ca.Revision, RuntimeEpoch: ca.RuntimeEpoch}
	agentWriteError(t, f.st, ErrBotConflict, func(w *Writer) error { _, err := w.EnqueueManualMerge(intent, initial.Version); return err })
	evs := botWrite(t, f.st, func(w *Writer) error { _, err := w.EnqueueManualMerge(intent, ca.Version); return err })
	if len(evs) < 1 || evs[0].Type != event.BotAgentManualMerge || evs[0].Actor != event.ActorUser {
		t.Fatalf("manual intent was not recorded as the owner's action: %+v", evs)
	}
	if pending, err := f.st.LatestManualMergeIntent(ctx, ca.TaskID, ca.Revision); err != nil || pending.ID != intent.ID || pending.Version <= after.Version {
		t.Fatalf("manual entry: %+v %v", pending, err)
	}
	if err := f.st.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if got, err := reopened.MergeQueue(ctx, "p"); err != nil || got.Version != evs[0].Seq || got.NextTaskID != ca.TaskID ||
		len(got.Entries) != 2 || got.Entries[0].TaskID != b.TaskID || got.Entries[1].ReviewSeq != 0 {
		t.Fatalf("reopened queue lost its ordering, CAS or review gate: %+v %v", got, err)
	}
	if r, found, err := reopened.ReplayMergeOrder(ctx, step); err != nil || !found || r.QueueVersion != orderVersion {
		t.Fatalf("reopened queue lost the original order receipt: %+v %v %v", r, found, err)
	}
}

func TestBotDeliveryTreeProofAndNoticesAreAtomic(t *testing.T) {
	ctx := t.Context()
	f := newAgentStoreFixture(t)
	a := f.start(t, f.task(t, "p", "a", true))
	b := f.start(t, f.task(t, "p", "b", true))
	c := f.deliveryCandidate(t, a)
	apply := func(w *Writer, candidate MergeCandidate, evidence *PublishEvidence, todo *MergeTodo, targets ...string) error {
		q, err := w.MergeQueue("p")
		if err != nil {
			return err
		}
		_, err = w.ApplyMergeQueueChange("p", q.Version, MergeQueueChange{Entries: []MergeCandidate{candidate}, Evidence: evidence, Todo: todo, NoticeAgents: targets})
		return err
	}
	botWrite(t, f.st, func(w *Writer) error {
		c.State = "reviewing"
		if err := apply(w, c, nil, nil); err != nil {
			return err
		}
		var err error
		c, err = w.MergeCandidate(c.TaskID, c.Revision)
		return err
	})
	// A blocked transition must not survive a failed todo projection, even
	// when a caller handles the error and commits other work in that writer.
	botWrite(t, f.st, func(w *Writer) error {
		blocked := c
		blocked.State = "blocked"
		bad := MergeTodo{TaskID: c.TaskID, Revision: c.Revision, Code: "not-a-controlled-reason"}
		if err := apply(w, blocked, nil, &bad); !errors.Is(err, ErrBotConflict) {
			return fmt.Errorf("invalid todo error: %v", err)
		}
		current, err := w.MergeCandidate(c.TaskID, c.Revision)
		if err != nil || current.Version != c.Version {
			return fmt.Errorf("partial blocked transition: %+v %v", current, err)
		}
		return nil
	})
	botWrite(t, f.st, func(w *Writer) error {
		blocked := c
		blocked.State = "blocked"
		todo := MergeTodo{TaskID: c.TaskID, Revision: c.Revision, Code: "merge_conflict"}
		if err := apply(w, blocked, nil, &todo); err != nil {
			return err
		}
		var err error
		c, err = w.MergeCandidate(c.TaskID, c.Revision)
		return err
	})
	if rows, err := f.st.BotTodos(ctx, "blocked_change", a.BotID, 10); err != nil || len(rows) != 1 || rows[0].SourceID != a.TaskID || rows[0].MessageID == "" {
		t.Fatalf("no anchored user todo: %+v %v", rows, err)
	}
	botWrite(t, f.st, func(w *Writer) error {
		c.State = "queued"
		if err := apply(w, c, nil, nil); err != nil {
			return err
		}
		var err error
		c, err = w.MergeCandidate(c.TaskID, c.Revision)
		if err != nil {
			return err
		}
		c.State = "reviewing"
		if err := apply(w, c, nil, nil); err != nil {
			return err
		}
		c, err = w.MergeCandidate(c.TaskID, c.Revision)
		if err != nil {
			return err
		}
		review := event.New(event.TaskReviewed, event.ActorSupervisor, "", event.TaskReviewedPayload{Pass: true})
		review.TaskID = c.TaskID
		stored, err := w.Append(review)
		if err != nil {
			return err
		}
		c.ReviewSeq, c.PolicyVersion, c.State = stored.Seq, 1, "apply_intended"
		c.CandidateTreeOID, c.ExpectedTargetOID, c.ExpectedResultOID = "reviewed-merge-tree", "target", "reviewed-merge-result"
		if err := apply(w, c, nil, nil); err != nil {
			return err
		}
		c, err = w.MergeCandidate(c.TaskID, c.Revision)
		return err
	})
	proof := PublishEvidence{TaskID: c.TaskID, CandidateRev: c.Revision, RuntimeEpoch: c.RuntimeEpoch, IntentSeq: c.Version,
		Kind: "merge", Outcome: "applied", ExpectedTargetOID: c.ExpectedTargetOID, ObservedResultOID: c.ExpectedResultOID,
		ObservedResultTreeOID: c.CandidateTreeOID, EvidenceID: "host-proof", ManifestDigest: c.ManifestDigest, ObservedAt: f.now}
	c.State = "merged"
	for _, bad := range []PublishEvidence{
		func() PublishEvidence { p := proof; p.ObservedResultTreeOID = c.SourceTreeOID; return p }(),
		func() PublishEvidence { p := proof; p.RuntimeEpoch++; return p }(),
	} {
		agentWriteError(t, f.st, ErrBotConflict, func(w *Writer) error { return apply(w, c, &bad, nil) })
	}
	botWrite(t, f.st, func(w *Writer) error {
		if err := apply(w, c, &proof, nil, b.ID, a.ID); !errors.Is(err, ErrBotConflict) {
			return fmt.Errorf("source agent was notified: %v", err)
		}
		if _, err := w.MergePublishEvidence(c.TaskID, c.Revision, proof.IntentSeq); !errors.Is(err, ErrNotFound) {
			return fmt.Errorf("partial publication proof: %v", err)
		}
		return apply(w, c, &proof, nil, b.ID)
	})
	if rows, err := f.st.BotTodos(ctx, "blocked_change", a.BotID, 10); err != nil || len(rows) != 0 {
		t.Fatalf("verified merge left its blocked todo open: %+v %v", rows, err)
	}
	if r, err := f.st.CopyRetention(ctx, a.CopyID, f.now); err != nil || len(r.Evidence) != 0 {
		t.Fatalf("verified merge did not consume the source checkpoint: %+v %v", r, err)
	}
	id, err := f.st.MergeAgentNotice(ctx, c.TaskID, c.Revision, b.ID)
	if err != nil || id == "" {
		t.Fatalf("merge message missing: %q %v", id, err)
	}
	if routes, err := f.st.BotMessageRoutes(ctx, id); err != nil || len(routes) != 1 || routes[0].ConversationID != b.ConversationID || routes[0].Receipt.Authority != "data" {
		t.Fatalf("notice escaped its agent or carried authority: %+v %v", routes, err)
	}
	if evs := botWrite(t, f.st, func(w *Writer) error {
		got, created, err := w.PutMergeAgentNotice(c.TaskID, c.Revision, b.ID)
		if got != id || created || err != nil {
			return fmt.Errorf("notice replay: %q %v %v", got, created, err)
		}
		if rows, err := w.PendingAgentDeliveries(b.ID, DeliveryPiggyback, 10); err != nil || !slices.ContainsFunc(rows, func(d AgentDelivery) bool { return d.MessageID == id }) {
			return fmt.Errorf("notice missing from piggyback: %+v %v", rows, err)
		}
		if rows, err := w.PendingAgentPromptDeliveries(b.ID, 10); err != nil || len(rows) != 1 || rows[0].MessageID != id || !rows[0].Passive {
			return fmt.Errorf("notice was not marked passive: %+v %v", rows, err)
		}
		return nil
	}); len(evs) != 0 {
		t.Fatalf("notice replay appended events: %+v", evs)
	}
	f.message(t, b, "follow-up", "queue")
	botWrite(t, f.st, func(w *Writer) error {
		rows, err := w.PendingAgentPromptDeliveries(b.ID, 10)
		if err != nil || len(rows) != 2 || rows[0].MessageID != "follow-up" || rows[0].Passive || rows[1].MessageID != id || !rows[1].Passive {
			return fmt.Errorf("prompt should carry queued input and one passive notice: %+v %v", rows, err)
		}
		turn, err := w.BeginAgentPrompt(messagingPrompt(b, "follow-up", id, "follow-up"))
		if err != nil {
			return err
		}
		for _, messageID := range turn.InputIDs {
			if err := w.RecordAgentDelivery(DeliveryEvidence{AgentID: b.ID, MessageID: messageID,
				TurnNo: turn.TurnNo, RuntimeEpoch: b.RuntimeEpoch, SessionIncarnation: b.SessionIncarnation,
				EvidenceID: "prompt-proof", Kind: "prompt_accepted", ObservedAt: f.now + 1}); err != nil {
				return err
			}
		}
		if err := w.EndAgentDeliveries(turn, "cancelled"); err != nil {
			return err
		}
		if err := w.SetAgentPromptState(b.ID, turn.TurnNo, b.RuntimeEpoch, turn.Version, "cancelled"); err != nil {
			return err
		}
		for _, get := range []func() ([]AgentDelivery, error){
			func() ([]AgentDelivery, error) { return w.PendingAgentPromptDeliveries(b.ID, 10) },
			func() ([]AgentDelivery, error) { return w.PendingAgentDeliveries(b.ID, "", 10) },
		} {
			rows, err := get()
			if err != nil || len(rows) != 1 || rows[0].MessageID != "follow-up" || !rows[0].Replayed {
				return fmt.Errorf("cancelled user input should replay, but not the accepted notice: %+v %v", rows, err)
			}
		}
		return nil
	})
}

func TestBotDeliveryCopyRetentionIsScopedAndKeepsEvidence(t *testing.T) {
	ctx := t.Context()
	f := newAgentStoreFixture(t)
	a := f.start(t, f.task(t, "p", "a", true))
	b := f.start(t, f.task(t, "other", "b", true))
	f.message(t, a, "unconsumed", "queue")
	botWrite(t, f.st, func(w *Writer) error {
		_, err := w.RecordCheckpoint(Checkpoint{CopyID: a.CopyID, RuntimeEpoch: a.RuntimeEpoch, CandidateRev: 1,
			ManifestDigest: "checkpoint", ObservedAt: f.now})
		return err
	})
	if copies, err := f.st.CopyLeases(ctx, a.ProjectID, b.ID, 10); err != nil || len(copies) != 0 {
		t.Fatalf("filter allowed another project's copy: %+v %v", copies, err)
	}
	rows, err := f.st.CopyRetentions(ctx, "p", a.ID, f.now, 10)
	if err != nil || len(rows) != 1 || rows[0].Copy.ID != a.CopyID || rows[0].Copy.PhysicalKey == "" || len(rows[0].Delegations) != 1 ||
		len(rows[0].Evidence) != 2 || !slices.ContainsFunc(rows[0].Evidence, func(e CopyRetentionEvidence) bool { return e.Kind == "inbox" && e.ID == "unconsumed" }) {
		t.Fatalf("wrong retention snapshot: %+v %v", rows, err)
	}
	grant := rows[0].Delegations[0]
	after, err := f.st.CopyRetention(ctx, a.CopyID, grant.ExpiresAt)
	if err != nil || len(after.Delegations) != 0 || !slices.Equal(after.Evidence, rows[0].Evidence) {
		t.Fatalf("expiry consumed evidence: %+v %v", after, err)
	}
	botWrite(t, f.st, func(w *Writer) error {
		if err := w.ReleaseResourceLease(LeaseRelease{LeaseID: "lease-a", RuntimeEpoch: a.RuntimeEpoch, Kind: "exited", EvidenceID: "exit"}); err != nil {
			return err
		}
		if _, err := w.tx.Exec(`UPDATE auto_work SET state='done' WHERE id=?`, a.TaskID); err != nil {
			return err
		}
		copy := rows[0].Copy
		copy.State, copy.RetainUntil = "retained", f.now-1
		return w.PutCopyLease(copy, copy.Version)
	})
	agentWriteError(t, f.st, ErrBotConflict, func(w *Writer) error {
		copy, err := w.CopyRetention(a.CopyID, grant.ExpiresAt)
		if err != nil {
			return err
		}
		// Use a later event timestamp; retention and the grant have ended,
		// but the same evidence still fences deletion inside the writer.
		copy.Copy.State = "deleted"
		ev := event.New(event.BotAgentCopyPut, event.ActorSystem, "", agentChange[agentCopyRecord]{
			agentCopyRecord{copy.Copy, copy.Copy.PhysicalKey, copy.Copy.DirectoryEpoch}, copy.Copy.Version,
		})
		ev.TaskID, ev.TS = a.TaskID, grant.ExpiresAt+1
		_, err = w.Append(ev)
		return err
	})
}

func TestBotDeliveryCandidateRequiresOwnCommittedCheckpoint(t *testing.T) {
	f := newAgentStoreFixture(t)
	a := f.start(t, f.task(t, "p", "a", true))
	b := f.start(t, f.task(t, "p", "b", true))
	other := f.deliveryCandidate(t, b)
	for _, seq := range []int64{0, other.SourceCheckpointSeq, other.Version} {
		c := MergeCandidate{TaskID: a.TaskID, ProjectID: a.ProjectID, CopyID: a.CopyID, Revision: 1, RuntimeEpoch: a.RuntimeEpoch,
			TargetRef: "refs/heads/main", BranchRef: "refs/heads/sous/a", SourceBaseOID: "base", CandidateOID: "commit-a",
			SourceTreeOID: "tree-a", ManifestDigest: "report-a", State: "branch_intended", SourceCheckpointSeq: seq}
		agentWriteError(t, f.st, ErrBotConflict, func(w *Writer) error { return w.PutMergeCandidate(c, 0) })
	}
	f.deliveryCandidate(t, a)
}

func TestBotDeliveryCopyDeletionRequiresTerminalSourceCheckpoint(t *testing.T) {
	for _, scenario := range []string{"no-checkpoint", "pending-candidate", "newer-checkpoint", "revision-pointer-reset", "matches-and-drained"} {
		t.Run(scenario, func(t *testing.T) {
			f := newAgentStoreFixture(t)
			a := f.start(t, f.task(t, "p", "a", true))
			c := MergeCandidate{CopyID: a.CopyID, RuntimeEpoch: a.RuntimeEpoch}
			if scenario != "no-checkpoint" {
				c = f.deliveryCandidate(t, a)
			}
			latest := c.SourceCheckpointSeq
			if scenario == "newer-checkpoint" || scenario == "revision-pointer-reset" {
				botWrite(t, f.st, func(w *Writer) error {
					var err error
					// Even a coincidentally matching digest is not provenance.
					latest, err = w.RecordCheckpoint(Checkpoint{CopyID: c.CopyID, RuntimeEpoch: c.RuntimeEpoch, CandidateRev: c.Revision,
						ManifestDigest: c.ManifestDigest, Paths: []string{"after.go"}, ObservedAt: f.now + 1})
					return err
				})
				bad := c
				bad.State, bad.SourceCheckpointSeq = "rejected", latest
				agentWriteError(t, f.st, ErrBotConflict, func(w *Writer) error { return w.PutMergeCandidate(bad, c.Version) })
			}
			if scenario != "pending-candidate" && scenario != "no-checkpoint" {
				c.State = "rejected" // Explicitly recorded abandonment of this candidate.
				botWrite(t, f.st, func(w *Writer) error { return w.PutMergeCandidate(c, c.Version) })
			}
			if scenario == "revision-pointer-reset" {
				botWrite(t, f.st, func(w *Writer) error {
					copy, err := readCopyLease(w.ctx, w.tx, c.CopyID)
					if err != nil {
						return err
					}
					copy.CandidateRev++
					return w.PutCopyLease(copy, copy.Version)
				})
			}
			grant, err := f.st.BotDelegation(t.Context(), a.DelegationID)
			if err != nil {
				t.Fatal(err)
			}
			at := grant.ExpiresAt + 1
			updateCopy := func(w *Writer, state string) error {
				copy, err := readCopyLease(w.ctx, w.tx, c.CopyID)
				if err != nil {
					return err
				}
				copy.State, copy.RetainUntil = state, f.now-1
				_, err = w.appendAgentFact(event.BotAgentCopyPut, a.TaskID, at, agentChange[agentCopyRecord]{
					agentCopyRecord{copy, copy.PhysicalKey, copy.DirectoryEpoch}, copy.Version,
				})
				return err
			}
			botWrite(t, f.st, func(w *Writer) error { return w.DrainResourceLease("lease-a", c.RuntimeEpoch) })
			agentWriteError(t, f.st, ErrBotConflict, func(w *Writer) error { return updateCopy(w, "retained") })
			botWrite(t, f.st, func(w *Writer) error {
				if err := w.ReleaseResourceLease(LeaseRelease{LeaseID: "lease-a", RuntimeEpoch: c.RuntimeEpoch, Kind: "exited", EvidenceID: "exit"}); err != nil {
					return err
				}
				if _, err := w.tx.Exec(`UPDATE auto_work SET state='done' WHERE id=?`, a.TaskID); err != nil {
					return err
				}
				return updateCopy(w, "retained")
			})
			retained, err := f.st.CopyRetention(t.Context(), c.CopyID, at)
			if err != nil || len(retained.Delegations) != 0 {
				t.Fatalf("retention snapshot: %+v %v", retained, err)
			}
			remove := func(w *Writer) error { return updateCopy(w, "deleted") }
			if scenario != "matches-and-drained" {
				if latest != 0 && !slices.Contains(retained.Evidence, CopyRetentionEvidence{Kind: "checkpoint", ID: c.CopyID, Seq: latest}) {
					t.Fatalf("unconsumed last checkpoint was lost: %+v", retained)
				}
				agentWriteError(t, f.st, ErrBotConflict, remove)
				return
			}
			if len(retained.Evidence) != 0 {
				t.Fatalf("exact terminal source did not consume checkpoint evidence: %+v", retained)
			}
			botWrite(t, f.st, remove)
			if got, err := f.st.CopyLease(t.Context(), c.CopyID); err != nil || got.State != "deleted" {
				t.Fatalf("copy was not deleted: %+v %v", got, err)
			}
		})
	}
}
