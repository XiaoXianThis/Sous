package store

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
)

func TestBotAgentsAskVersionAndRealAnswer(t *testing.T) {
	ctx := context.Background()
	f := newAgentStoreFixture(t)
	a := f.start(t, f.task(t, "p", "a", true))
	thread := a.ConversationID + "-thread"
	ask := AskState{AgentID: a.ID, MessageID: "question", Wait: true, Deadline: f.now + 60000, OnExpire: "close", State: "open"}
	open := func(w *Writer, q AskState) error {
		base := botEvent(event.MessageAssistant, event.ActorSystem, thread, f.now, event.MessagePayload{MessageID: q.MessageID, Content: "Question?"})
		if _, _, err := w.AppendBotMessage(base, event.BotMessageRoutedPayload{
			ConversationID: a.ConversationID, MessageID: q.MessageID, From: "agent:" + a.ID, Origin: "agent", Kind: "ask",
			Wait: q.Wait, Deadline: q.Deadline, ExpiresAction: q.OnExpire, Routes: []event.BotRoute{{Recipient: "user", Authority: "data"}},
		}); err != nil {
			return err
		}
		return w.PutAgentAsk(q, 0)
	}
	botWrite(t, f.st, func(w *Writer) error { return open(w, ask) })
	agentWriteError(t, f.st, ErrBotConflict, func(w *Writer) error {
		second := ask
		second.MessageID = "another-blocking-ask"
		return open(w, second)
	})
	if rows, err := f.st.BotMessageRoutes(ctx, "another-blocking-ask"); err != nil || len(rows) > 0 {
		t.Fatalf("rejected ask left a visible message: %+v %v", rows, err)
	}
	rows, err := f.st.OpenAgentAsks(ctx, a.ID, 10)
	if err != nil || len(rows) != 1 || rows[0].MessageID != ask.MessageID {
		t.Fatalf("open ask projection: %+v %v", rows, err)
	}
	ask = rows[0]
	answer := func(w *Writer, id, replyTo string) error {
		if _, _, err := w.AppendBotMessage(botMessage(thread, id, "answer", f.now+1), event.BotMessageRoutedPayload{
			ConversationID: a.ConversationID, MessageID: id, From: "user", Origin: "user", Kind: "chat", ReplyToID: replyTo, Delivery: "queue",
			Routes: []event.BotRoute{{Recipient: "agent:" + a.ID, Authority: "instruction"}},
		}); err != nil {
			return err
		}
		changed := ask
		changed.State, changed.AnswerMessageID = "answered", id
		return w.PutAgentAsk(changed, ask.Version)
	}
	agentWriteError(t, f.st, ErrBotConflict, func(w *Writer) error { return answer(w, "not-a-reply", "") })
	botWrite(t, f.st, func(w *Writer) error { return answer(w, "actual-answer", ask.MessageID) })
	agentWriteError(t, f.st, ErrBotConflict, func(w *Writer) error { return answer(w, "late-replay", ask.MessageID) })
	if got, err := f.st.AgentAsk(ctx, ask.MessageID); err != nil || got.State != "answered" || got.AnswerMessageID != "actual-answer" || got.AnswerSender != "user" || got.TerminalSeq != got.Version {
		t.Fatalf("wrong committed answer: %+v %v", got, err)
	}
}

func TestBotAgentsThrottleReplayAndLateSuccess(t *testing.T) {
	ctx := context.Background()
	f := newAgentStoreFixture(t)
	lease := ResourceLease{ID: "inference", Kind: WorkInference, Pool: f.pool.Binding, RuntimeEpoch: 1}
	botWrite(t, f.st, func(w *Writer) error { return w.AcquireResourceLease(lease, f.limits()) })
	obs := ThrottleObservation{ID: "throttle", LeaseID: lease.ID, PoolID: f.pool.Binding.PoolID, RuntimeEpoch: lease.RuntimeEpoch,
		Kind: "limited", ObservedAt: f.now, RetryAfterMS: 30000}
	next := f.pool
	next.Effective, next.ThrottleEpoch, next.CooldownUntil = 1, 1, f.now+30000
	botWrite(t, f.st, func(w *Writer) error {
		applied, err := w.RecordThrottleObservation(obs, next, f.pool.Version)
		if err != nil || !applied {
			return fmt.Errorf("unexpected throttle result: %v %v", applied, err)
		}
		return nil
	})
	if evs := botWrite(t, f.st, func(w *Writer) error {
		applied, err := w.RecordThrottleObservation(obs, next, f.pool.Version)
		if err != nil || applied {
			return fmt.Errorf("unexpected repeated observation: %v %v", applied, err)
		}
		return nil
	}); len(evs) != 0 {
		t.Fatalf("throttle replay appended events: %+v", evs)
	}
	cooled, err := f.st.QuotaPool(ctx, next.Binding.PoolID)
	if err != nil || cooled.Effective != 1 || cooled.ThrottleEpoch != 1 || cooled.CooldownUntil != next.CooldownUntil {
		t.Fatalf("quota projection %+v: %v", cooled, err)
	}
	late := obs
	late.ID, late.Kind, late.RetryAfterMS = "old-success", "success", 0
	botWrite(t, f.st, func(w *Writer) error {
		applied, err := w.RecordThrottleObservation(late, cooled, cooled.Version)
		if err != nil || !applied {
			return fmt.Errorf("late response should be durably noted without changing cooldown: %v %v", applied, err)
		}
		return nil
	})
	if got, err := f.st.QuotaPool(ctx, next.Binding.PoolID); err != nil || got != cooled {
		t.Fatalf("stale success changed current cooling: %+v %v", got, err)
	}
}

func TestBotAgentsScopeWarningsUseVerifiedLocalCheckpoints(t *testing.T) {
	ctx := context.Background()
	f := newAgentStoreFixture(t)
	a := f.start(t, f.task(t, "p", "a", true))
	b := f.start(t, f.task(t, "p", "b", true))
	var points []int64
	for _, ref := range []AgentRef{a, b} {
		botWrite(t, f.st, func(w *Writer) error {
			p := Checkpoint{CopyID: ref.CopyID, RuntimeEpoch: 1, CandidateRev: 1, ManifestDigest: "verified", Paths: []string{"src/file.go"}, ObservedAt: f.now}
			seq, err := w.RecordCheckpoint(p)
			if err != nil {
				return err
			}
			if again, err := w.RecordCheckpoint(p); err != nil || again != seq {
				return fmt.Errorf("duplicate checkpoint did not reuse the first seq: %d %v", again, err)
			}
			points = append(points, seq)
			return nil
		})
	}
	warning := ScopeWarning{ID: "overlap", ProjectID: "p", TaskLo: a.TaskID, TaskHi: b.TaskID, Kind: "observed_overlap",
		CheckpointLo: points[0], CheckpointHi: points[1], Paths: []string{"src/file.go"}, PathCount: 1, Active: true}
	agentWriteError(t, f.st, ErrBotConflict, func(w *Writer) error {
		bad := warning
		bad.CheckpointLo = warning.CheckpointHi
		return w.PutScopeWarning(bad, 0)
	})
	botWrite(t, f.st, func(w *Writer) error { return w.PutScopeWarning(warning, 0) })
	rows, err := f.st.ScopeWarnings(ctx, "p", true, 10)
	if err != nil || len(rows) != 1 || rows[0].CheckpointLo != warning.CheckpointLo {
		t.Fatalf("warning projection: %+v %v", rows, err)
	}
	warning = rows[0]
	warning.Active = false
	botWrite(t, f.st, func(w *Writer) error { return w.PutScopeWarning(warning, warning.Version) })
	if rows, err := f.st.ScopeWarnings(ctx, "p", true, 10); err != nil || len(rows) != 0 {
		t.Fatalf("resolved warning is still active: %+v %v", rows, err)
	}
}

func TestBotAgentsScopeWarningPathDigestIsPrivateAndDurable(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "hub.db")
	f := newAgentStoreFixtureAt(t, path)
	a := f.task(t, "p", "a", true)
	b := f.task(t, "p", "b", true)
	paths := make([]string, 101)
	for i := range paths {
		paths[i] = fmt.Sprintf("src/f%03d.go", i)
	}
	digest := func() string { return fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Join(paths, "\x00")))) }
	warning := ScopeWarning{ID: "truncated-overlap", ProjectID: "p", TaskLo: a.TaskID, TaskHi: b.TaskID, Kind: "declared_overlap",
		Paths: paths[:100], PathCount: len(paths), Active: true}
	botWrite(t, f.st, func(w *Writer) error { return w.PutScopeWarning(warning, 0) })
	rows, err := f.st.ScopeWarnings(ctx, "p", true, 10)
	if err != nil || len(rows) != 1 || rows[0].PathDigest != "" || rows[0].PathCount != 101 || rows[0].PathTotal != 101 {
		t.Fatalf("digest-free warning should retain its fallback data: %+v %v", rows, err)
	}
	warning = rows[0]
	for _, mutate := range []func(*ScopeWarning){
		func(x *ScopeWarning) { x.PathDigest = strings.Repeat("z", 64) },
		func(x *ScopeWarning) { x.PathTotal++ },
		func(x *ScopeWarning) { x.Paths = paths },
	} {
		bad := warning
		mutate(&bad)
		agentWriteError(t, f.st, ErrBotConflict, func(w *Writer) error { return w.PutScopeWarning(bad, bad.Version) })
	}
	paths[100] = "src/zzz.go"
	warning.PathDigest, warning.PathCount = digest(), 0 // New writers can supply only PathTotal.
	evs := botWrite(t, f.st, func(w *Writer) error { return w.PutScopeWarning(warning, warning.Version) })
	if len(evs) != 2 || evs[0].Type != event.BotAgentWarningPut || evs[1].Type != event.BotWorkWarningChanged ||
		!strings.Contains(string(evs[0].Payload), warning.PathDigest) || strings.Contains(string(evs[1].Payload), warning.PathDigest) {
		t.Fatalf("digest did not stay in the private warning fact: %+v", evs)
	}
	st := messagingStoreReopen(t, f.st, path)
	rows, err = st.ScopeWarnings(ctx, "p", true, 10)
	if err != nil || len(rows) != 1 || rows[0].PathDigest != warning.PathDigest || rows[0].PathTotal != warning.PathTotal || rows[0].PathCount != warning.PathTotal || !slices.Equal(rows[0].Paths, warning.Paths) {
		t.Fatalf("reopen lost the digest, display prefix, or total: %+v %v", rows, err)
	}
	data, err := json.Marshal(rows[0])
	if err != nil || strings.Contains(string(data), warning.PathDigest) {
		t.Fatalf("digest escaped the private record: %s %v", data, err)
	}
}

func TestBotAgentsMergeRequiresMatchedIntentAndLocksRepository(t *testing.T) {
	ctx := context.Background()
	f := newAgentStoreFixture(t)
	a := f.start(t, f.task(t, "p", "a", true))
	b := f.start(t, f.task(t, "p", "b", true))
	candidate := func(a AgentRef) MergeCandidate {
		var c MergeCandidate
		botWrite(t, f.st, func(w *Writer) error {
			var ready int64
			if err := w.tx.QueryRow(`SELECT seq FROM events WHERE task_id=? AND type=?`, a.TaskID, event.BotAgentCopyPut).Scan(&ready); err != nil {
				return err
			}
			c = MergeCandidate{TaskID: a.TaskID, ProjectID: a.ProjectID, CopyID: a.CopyID, Revision: 1, TargetRef: "refs/heads/main",
				SourceBaseOID: "base", CandidateOID: "candidate-" + a.ID, CandidateTreeOID: "tree-" + a.ID,
				ManifestDigest: "manifest-" + a.ID, ReadySeq: ready, State: "queued"}
			if err := w.PutMergeCandidate(c, 0); err != nil {
				return err
			}
			var err error
			c, err = w.MergeCandidate(a.TaskID, 1)
			return err
		})
		return c
	}
	ca, cb := candidate(a), candidate(b)
	ca.Dependencies = []MergeDependency{{TaskID: b.TaskID, Needs: "artifact_ready"}}
	botWrite(t, f.st, func(w *Writer) error { return w.PutMergeCandidate(ca, ca.Version) })
	agentWriteError(t, f.st, ErrBotConflict, func(w *Writer) error {
		bad := cb
		bad.Dependencies = []MergeDependency{{TaskID: a.TaskID, Needs: "merged_base"}}
		return w.PutMergeCandidate(bad, bad.Version)
	})
	prepare := func(c MergeCandidate) MergeCandidate {
		botWrite(t, f.st, func(w *Writer) error {
			var err error
			c, err = w.MergeCandidate(c.TaskID, c.Revision)
			if err != nil {
				return err
			}
			c.State = "reviewing"
			if err := w.PutMergeCandidate(c, c.Version); err != nil {
				return err
			}
			c, err = w.MergeCandidate(c.TaskID, c.Revision)
			if err != nil {
				return err
			}
			ev := event.New(event.TaskReviewed, event.ActorSupervisor, "", event.TaskReviewedPayload{Pass: true})
			ev.TaskID = c.TaskID
			ev, err = w.Append(ev)
			c.ReviewSeq, c.PolicyVersion, c.State, c.ExpectedTargetOID, c.ExpectedResultOID = ev.Seq, 1, "apply_intended", "target", "result-"+c.TaskID
			return err
		})
		return c
	}
	ca, cb = prepare(ca), prepare(cb)
	botWrite(t, f.st, func(w *Writer) error {
		if err := w.PutMergeCandidate(ca, ca.Version); err != nil {
			return err
		}
		var err error
		ca, err = w.MergeCandidate(ca.TaskID, ca.Revision)
		return err
	})
	agentWriteError(t, f.st, ErrBotConflict, func(w *Writer) error { return w.PutMergeCandidate(cb, cb.Version) })
	proof := PublishEvidence{TaskID: ca.TaskID, CandidateRev: 1, IntentSeq: ca.Version, Kind: "merge", Outcome: "applied",
		ExpectedTargetOID: ca.ExpectedTargetOID, ObservedResultOID: ca.ExpectedResultOID,
		ManifestDigest: ca.ManifestDigest, EvidenceID: "verified", ObservedAt: f.now + 10}
	ca.State = "merged"
	agentWriteError(t, f.st, ErrBotConflict, func(w *Writer) error { return w.PutMergeCandidate(ca, ca.Version) })
	botWrite(t, f.st, func(w *Writer) error {
		uncertain := ca
		uncertain.State = "uncertain"
		return w.PutMergeCandidate(uncertain, ca.Version)
	})
	agentWriteError(t, f.st, ErrBotConflict, func(w *Writer) error { return w.PutMergeCandidate(cb, cb.Version) })
	botWrite(t, f.st, func(w *Writer) error {
		wrong := proof
		wrong.ObservedResultOID = "wrong-commit"
		if err := w.RecordPublishEvidence(wrong); !errors.Is(err, ErrBotConflict) {
			return fmt.Errorf("accepted wrong commit: %v", err)
		}
		if err := w.RecordPublishEvidence(proof); err != nil {
			return err
		}
		current, err := w.MergeCandidate(ca.TaskID, ca.Revision)
		if err != nil {
			return err
		}
		return w.PutMergeCandidate(ca, current.Version)
	})
	if evs := botWrite(t, f.st, func(w *Writer) error { return w.RecordPublishEvidence(proof) }); len(evs) != 0 {
		t.Fatalf("duplicated publication evidence: %+v", evs)
	}
	botWrite(t, f.st, func(w *Writer) error { return w.PutMergeCandidate(cb, cb.Version) })
	all, err := f.st.MergeCandidates(ctx, a.ProjectID, 10)
	if err != nil || len(all) != 2 || all[0].TaskID != a.TaskID || all[0].State != "merged" || all[1].State != "apply_intended" {
		t.Fatalf("unexpected queue: %+v %v", all, err)
	}
}
