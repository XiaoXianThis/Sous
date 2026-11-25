package store

import (
	"errors"
	"testing"
)

func TestRecordCheckpointAfterOnlyReusesEvidenceAfterFence(t *testing.T) {
	f := newAgentStoreFixture(t)
	a := f.start(t, f.task(t, "p", "checkpoint-after", true))
	point := Checkpoint{CopyID: a.CopyID, RuntimeEpoch: a.RuntimeEpoch, CandidateRev: 1, ManifestDigest: "verified", Paths: []string{"src/file.go"}, ObservedAt: f.now}
	var first int64
	botWrite(t, f.st, func(w *Writer) error {
		var err error
		first, err = w.RecordCheckpoint(point)
		return err
	})
	botWrite(t, f.st, func(w *Writer) error {
		if got, err := w.RecordCheckpointAfter(point, first-1); err != nil || got != first {
			t.Fatalf("newer matching evidence was not reused: %d %v", got, err)
		}
		newSeq, err := w.RecordCheckpointAfter(point, first)
		if err != nil || newSeq <= first {
			t.Fatalf("checkpoint at the new fence was not sampled: %d %v", newSeq, err)
		}
		if got, err := w.RecordCheckpointAfter(point, first); err != nil || got != newSeq {
			t.Fatalf("new checkpoint was not reusable: %d want %d: %v", got, newSeq, err)
		}
		return nil
	})
	agentWriteError(t, f.st, ErrBotConflict, func(w *Writer) error {
		_, err := w.RecordCheckpointAfter(point, 1<<62)
		return err
	})
	agentWriteError(t, f.st, ErrBotConflict, func(w *Writer) error {
		_, err := w.RecordCheckpointAfter(point, -1)
		return err
	})
	if _, err := f.st.LatestCheckpoint(t.Context(), a.CopyID); errors.Is(err, ErrNotFound) {
		t.Fatal("checkpoint disappeared")
	}
}
