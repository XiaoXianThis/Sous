package store

import (
	"errors"
	"testing"
)

func TestWriterCopyLeaseReadsUncommittedReservation(t *testing.T) {
	f := newAgentStoreFixture(t)
	a := f.task(t, "p", "copy-writer", true)
	botWrite(t, f.st, func(w *Writer) error {
		if _, err := w.CopyLease(a.CopyID); !errors.Is(err, ErrNotFound) {
			t.Fatalf("copy before reservation: %v", err)
		}
		if err := w.AcquireResourceLease(f.lease(a, "lease-"+a.TaskID), f.limits()); err != nil {
			return err
		}
		want := CopyLease{ID: a.CopyID, TaskID: a.TaskID, AgentID: a.ID, ProjectID: a.ProjectID,
			PhysicalKey: "repo-p", DirectoryEpoch: "epoch", Mode: CopyIsolatedRW, State: "reserved",
			TargetRef: "refs/heads/main", SourceBaseOID: "base", RuntimeEpoch: a.RuntimeEpoch, CandidateRev: 1}
		if err := w.PutCopyLease(want, 0); err != nil {
			return err
		}
		got, err := w.CopyLease(want.ID)
		if err != nil || got.Version <= 0 {
			t.Fatalf("read in reservation writer: %+v, %v", got, err)
		}
		want.Version = got.Version
		if got != want {
			t.Fatalf("copy differs: got %+v, want %+v", got, want)
		}
		return nil
	})
}
