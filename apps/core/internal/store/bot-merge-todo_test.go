package store

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
)

func putMergeTodoFixture(t *testing.T, f agentStoreFixture, todo MergeTodo) BotTodo {
	t.Helper()
	var out BotTodo
	botWrite(t, f.st, func(w *Writer) error {
		var err error
		out, err = w.PutMergeTodo(todo)
		return err
	})
	return out
}

func TestBotMergeTodoValidatesAllPathsBeforeClipping(t *testing.T) {
	f := newAgentStoreFixture(t)
	a := f.start(t, f.task(t, "p", "a", true))
	c := f.deliveryCandidate(t, a)
	c.State = "blocked"
	botWrite(t, f.st, func(w *Writer) error { return w.PutMergeCandidate(c, c.Version) })
	paths := make([]string, 105)
	for i := range paths {
		paths[i] = fmt.Sprintf("src/path-%03d.go", i)
	}
	todo := MergeTodo{TaskID: a.TaskID, Revision: c.Revision, Code: "apply_uncertain", Reason: "writeback_not_confirmed", Paths: paths}
	for _, badPath := range []string{"/absolute/path", "C:/absolute/path", "../outside", "src/../outside", "src/.. /outside"} {
		bad := todo
		bad.Paths = slices.Clone(paths)
		bad.Paths[104] = badPath // Even an undisplayed path must be safe.
		agentWriteError(t, f.st, ErrBotConflict, func(w *Writer) error {
			_, err := w.PutMergeTodo(bad)
			return err
		})
	}
	for _, bad := range []MergeTodo{
		{TaskID: a.TaskID, Revision: c.Revision, Code: todo.Code, Reason: "upstream: arbitrary detail"},
		{TaskID: a.TaskID, Revision: c.Revision, Code: todo.Code, Reason: "apply_uncertain"},
		{TaskID: a.TaskID, Revision: c.Revision, Code: todo.Code, Reason: todo.Reason, Paths: paths, PathCount: 100},
	} {
		agentWriteError(t, f.st, ErrBotConflict, func(w *Writer) error {
			_, err := w.PutMergeTodo(bad)
			return err
		})
	}
	if rows, err := f.st.BotTodos(t.Context(), mergeTodoKind, a.BotID, 10); err != nil || len(rows) != 0 {
		t.Fatalf("invalid data left a todo: %+v %v", rows, err)
	}
	made := putMergeTodoFixture(t, f, todo)
	if made.MergeTodo == nil || made.MergeTodo.Reason != todo.Reason || made.MergeTodo.PathCount != 105 || !slices.Equal(made.MergeTodo.Paths, paths[:100]) {
		t.Fatalf("wrong bounded path snapshot: %+v", made.MergeTodo)
	}
	m, err := f.st.ResolveMessage(t.Context(), made.ConversationID, made.MessageID)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(m.Content, paths[0]) {
		t.Fatalf("path data appeared in the body: %q", m.Content)
	}
	if data, err := readMergeTodoFlags(string(m.Flags)); err != nil || data == nil || data.PathCount != 105 || !slices.Equal(data.Paths, paths[:100]) {
		t.Fatalf("bounded data is absent from the actual anchor: %+v %v", data, err)
	}
	if evs := botWrite(t, f.st, func(w *Writer) error {
		_, err := w.PutMergeTodo(todo)
		return err
	}); len(evs) != 0 {
		t.Fatalf("retry wrote a second notice: %+v", evs)
	}
}

func TestBotMergeTodoWritebackReasonIsExplicit(t *testing.T) {
	f := newAgentStoreFixture(t)
	a := f.start(t, f.task(t, "p", "a", true))
	c := f.deliveryCandidate(t, a)
	c.State = "blocked"
	botWrite(t, f.st, func(w *Writer) error { return w.PutMergeCandidate(c, c.Version) })

	for _, tc := range []struct{ code, reason string }{
		{"apply_uncertain", "writeback_not_confirmed"},
		{"apply_uncertain", "recovery_evidence_incomplete"},
		{"apply_uncertain", ""},
		{"user_changes_overlap", ""},
		{"preflight_failed", ""},
	} {
		putMergeTodoFixture(t, f, MergeTodo{TaskID: a.TaskID, Revision: c.Revision, Code: tc.code, Reason: tc.reason})
		rows, err := f.st.BotTodos(t.Context(), mergeTodoKind, a.BotID, 10)
		if err != nil || len(rows) != 1 || rows[0].MergeTodo == nil || rows[0].MergeTodo.Code != tc.code || rows[0].MergeTodo.Reason != tc.reason {
			t.Fatalf("unexpected reason for %+v: %+v %v", tc, rows, err)
		}
	}
}

func TestBotMergeTodoAcceptsVerificationCodes(t *testing.T) {
	f := newAgentStoreFixture(t)
	a := f.start(t, f.task(t, "p", "verify-todo", true))
	c := f.reviewForMergePins(t, f.deliveryCandidate(t, a))
	var previous BotTodo
	for _, tc := range []struct{ code, reason, text string }{
		{"verify_failed", "", "检查未通过"},
		{"verify_unproven", "verify_unproven", "未取得检查回执"},
	} {
		c.State = "blocked"
		botWrite(t, f.st, func(w *Writer) error {
			todo := MergeTodo{TaskID: c.TaskID, Revision: c.Revision, Code: tc.code, Reason: tc.reason}
			if err := writeMergePinChange(w, c, nil, &todo); err != nil {
				return err
			}
			var err error
			c, err = w.MergeCandidate(c.TaskID, c.Revision)
			return err
		})
		rows, err := f.st.BotTodos(t.Context(), mergeTodoKind, a.BotID, 10)
		if err != nil || len(rows) != 1 || rows[0].MergeTodo == nil || rows[0].MergeTodo.Code != tc.code || rows[0].MergeTodo.Reason != tc.code || c.BlockedCode != tc.code {
			t.Fatalf("verification outcome not projected: %+v, candidate=%+v, %v", rows, c, err)
		}
		got := rows[0]
		if previous.ID != "" && (got.ID != previous.ID || got.MessageID == previous.MessageID) {
			t.Fatalf("updated verification outcome did not reanchor the same todo: %+v -> %+v", previous, got)
		}
		if m, err := f.st.ResolveMessage(t.Context(), got.ConversationID, got.MessageID); err != nil || !strings.Contains(m.Content, tc.text) {
			t.Fatalf("verification outcome has incorrect anchor text: %q %v", m.Content, err)
		}
		previous = got
	}
	for _, tc := range []struct{ code, reason string }{
		{"unknown_verification_code", "verify_failed"},
		{"verify_failed", "verify_unproven"},
		{"review_failed", "verify_failed"},
	} {
		agentWriteError(t, f.st, ErrBotConflict, func(w *Writer) error {
			return writeMergePinChange(w, c, nil, &MergeTodo{TaskID: c.TaskID, Revision: c.Revision, Code: tc.code, Reason: tc.reason})
		})
	}
	rows, err := f.st.BotTodos(t.Context(), mergeTodoKind, a.BotID, 10)
	if err != nil || len(rows) != 1 || rows[0].MessageID != previous.MessageID {
		t.Fatalf("rejected verification reason changed the todo: %+v %v", rows, err)
	}
}

func TestBotMergeTodoNewRevisionReanchorsExistingTodo(t *testing.T) {
	for _, tc := range []struct {
		name, code, reason, text string
		priorReview, same        bool
	}{
		{"target-moved", "target_moved", "ref_moved", "目标分支已移动", false, false},
		{"first-review", "review_required", "needs_review", "等待审查", false, false},
		{"unchanged-candidate", "review_required", "needs_review", "等待审查", true, true},
		{"changed-candidate", "review_required", "needs_review", "候选已更新，需要重新审查", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testMergeTodoRevision(t, tc.code, tc.reason, tc.text, tc.priorReview, tc.same)
		})
	}
}

func testMergeTodoRevision(t *testing.T, code, reason, text string, priorReview, same bool) {
	path := filepath.Join(t.TempDir(), "hub.db")
	f := newAgentStoreFixtureAt(t, path)
	a := f.start(t, f.task(t, "p", "a", true))
	first := f.deliveryCandidate(t, a)
	botWrite(t, f.st, func(w *Writer) error {
		c := first
		c.State = "reviewing"
		if err := w.PutMergeCandidate(c, c.Version); err != nil {
			return err
		}
		var err error
		first, err = w.MergeCandidate(c.TaskID, c.Revision)
		if err != nil {
			return err
		}
		first.State = "conflict"
		return w.PutMergeCandidate(first, first.Version)
	})
	firstData := MergeTodo{TaskID: a.TaskID, Revision: first.Revision, Code: "merge_conflict", Reason: "conflict", Paths: []string{"old.go"}}
	old := putMergeTodoFixture(t, f, firstData)
	oldMessage, err := f.st.ResolveMessage(t.Context(), old.ConversationID, old.MessageID)
	if err != nil {
		t.Fatal(err)
	}
	secondData := MergeTodo{TaskID: a.TaskID, Revision: first.Revision + 1, Code: code, Reason: reason, Paths: []string{"new.go"}, PathCount: 131}
	oid, digest := "new-commit", "new-manifest"
	if same {
		oid, digest = first.CandidateOID, first.ManifestDigest
	}
	if priorReview {
		botWrite(t, f.st, func(w *Writer) error {
			ev := event.New(event.TaskReviewed, event.ActorSupervisor, "", map[string]any{
				"pass": true, "verified": true,
				"candidate": map[string]any{"Revision": first.Revision, "CandidateOID": first.CandidateOID, "ManifestDigest": first.ManifestDigest},
			})
			ev.TaskID = first.TaskID
			_, err := w.Append(ev)
			return err
		})
	}
	f.st = messagingStoreReopen(t, f.st, path)
	var current BotTodo
	botWrite(t, f.st, func(w *Writer) error {
		copy, err := readCopyLease(w.ctx, w.tx, a.CopyID)
		if err != nil {
			return err
		}
		copy.CandidateRev = secondData.Revision
		if err := w.PutCopyLease(copy, copy.Version); err != nil {
			return err
		}
		seq, err := w.RecordCheckpoint(Checkpoint{CopyID: copy.ID, RuntimeEpoch: copy.RuntimeEpoch, CandidateRev: copy.CandidateRev,
			ManifestDigest: "new-copy-tree", Paths: secondData.Paths, ObservedAt: f.now + 1})
		if err != nil {
			return err
		}
		c := MergeCandidate{TaskID: a.TaskID, ProjectID: a.ProjectID, CopyID: copy.ID, Revision: copy.CandidateRev, RuntimeEpoch: copy.RuntimeEpoch,
			TargetRef: copy.TargetRef, BranchRef: first.BranchRef, SourceBaseOID: copy.SourceBaseOID, CandidateOID: oid,
			SourceTreeOID: "new-tree", ManifestDigest: digest, SourceCheckpointSeq: seq, State: "branch_intended"}
		if err := w.PutMergeCandidate(c, 0); err != nil {
			return err
		}
		c, err = w.MergeCandidate(c.TaskID, c.Revision)
		if err != nil {
			return err
		}
		proof := PublishEvidence{TaskID: c.TaskID, CandidateRev: c.Revision, RuntimeEpoch: c.RuntimeEpoch, IntentSeq: c.Version,
			Kind: "branch", Outcome: "unchanged", ManifestDigest: c.ManifestDigest, EvidenceID: "target-moved", ObservedAt: f.now + 1}
		if err := w.RecordPublishEvidence(proof); err != nil {
			return err
		}
		c.State = "blocked"
		if err := w.PutMergeCandidate(c, c.Version); err != nil {
			return err
		}
		current, err = w.PutMergeTodo(secondData)
		return err
	})
	if current.ID != old.ID || current.MessageID == old.MessageID || current.MergeTodo == nil || current.MergeTodo.Revision != secondData.Revision ||
		current.MergeTodo.Reason != reason || current.MergeTodo.PathCount != 131 || !slices.Equal(current.MergeTodo.Paths, []string{"new.go"}) {
		t.Fatalf("old=%+v current=%+v detail=%+v", old, current, current.MergeTodo)
	}
	if m, err := f.st.ResolveMessage(t.Context(), current.ConversationID, current.MessageID); err != nil || !strings.HasPrefix(m.Content, text) || code == "review_required" && m.Content != text || strings.Contains(m.Content, "new.go") {
		t.Fatalf("new anchor did not use the new controlled text: %q %v", m.Content, err)
	}
	if m, err := f.st.ResolveMessage(t.Context(), old.ConversationID, old.MessageID); err != nil || m.Content != oldMessage.Content {
		t.Fatalf("old history was changed: %q %v", m.Content, err)
	}
	agentWriteError(t, f.st, ErrBotConflict, func(w *Writer) error {
		_, err := w.PutMergeTodo(firstData)
		return err
	})
	agentWriteError(t, f.st, ErrBotConflict, func(w *Writer) error {
		_, err := w.Append(event.New(event.BotTodoChanged, event.ActorSystem, "", event.BotTodoChangedPayload{
			TodoID: old.ID, Kind: old.Kind, SourceID: old.SourceID, ConversationID: old.ConversationID, MessageID: old.MessageID, Action: "upsert",
		}))
		return err
	})
	st := messagingStoreReopen(t, f.st, path)
	rows, err := st.BotTodos(t.Context(), mergeTodoKind, a.BotID, 10)
	if err != nil || len(rows) != 1 || rows[0].ID != old.ID || rows[0].MessageID != current.MessageID || rows[0].MergeTodo == nil ||
		rows[0].MergeTodo.Reason != secondData.Reason || rows[0].MergeTodo.PathCount != secondData.PathCount || !slices.Equal(rows[0].MergeTodo.Paths, secondData.Paths) {
		t.Fatalf("new revision did not survive reopen: %+v %v", rows, err)
	}
}
