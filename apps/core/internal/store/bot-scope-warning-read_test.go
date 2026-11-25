package store

import (
	"slices"
	"strings"
	"testing"
)

func TestScopeWarningsForWorkRetainsActiveAndCurrentPairHistory(t *testing.T) {
	f := newAgentStoreFixture(t)
	for _, id := range []string{"a", "b", "c", "d"} {
		f.task(t, "p", id, true)
	}
	f.task(t, "other", "e", true)
	f.task(t, "other", "f", true)
	put := func(project, id, lo, hi, kind string, active bool) {
		t.Helper()
		botWrite(t, f.st, func(w *Writer) error {
			x := ScopeWarning{ID: id, ProjectID: project, TaskLo: lo, TaskHi: hi, Kind: kind,
				Paths: []string{"src/file.go"}, PathCount: 1, PathDigest: strings.Repeat("a", 64), Active: true}
			if err := w.PutScopeWarning(x, 0); err != nil || active {
				return err
			}
			row, err := agentRecord[scopeWarningRecord](w.ctx, w.tx, `SELECT record FROM bot_scope_warnings WHERE id=?`, x.ID)
			if err != nil {
				return err
			}
			x.Active = false
			return w.PutScopeWarning(x, row.Version)
		})
	}
	put("p", "current-pair", "a", "b", "declared_overlap", false)
	put("p", "closed-history", "a", "c", "declared_overlap", false)
	put("p", "active-other-pair", "c", "d", "declared_overlap", true)
	put("p", "merge-conflict", "a", "a", "merge_conflict", true)
	put("other", "other-project", "e", "f", "declared_overlap", true)
	botWrite(t, f.st, func(w *Writer) error {
		rows, err := w.ScopeWarningsForWork("p", []string{"a", "b"}, 4)
		if err != nil {
			return err
		}
		var ids []string
		for _, x := range rows {
			ids = append(ids, x.ID)
			if x.PathDigest != strings.Repeat("a", 64) || x.PathTotal != 1 || x.Active != (x.ID == "active-other-pair") || x.Version <= 0 {
				t.Errorf("lost evidence or lifecycle in %+v", x)
			}
		}
		if !slices.Equal(ids, []string{"active-other-pair", "current-pair"}) {
			t.Errorf("reconciliation snapshot contains unexpected rows: %v", ids)
		}
		return nil
	})
}
