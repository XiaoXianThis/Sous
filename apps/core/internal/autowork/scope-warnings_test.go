package autowork

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

type fakeScopeWarnings struct {
	warnings []store.ScopeWarning
	changes  int
}

func (s *fakeScopeWarnings) ScopeWarnings(_ context.Context, _ string, _ bool, _ int) ([]store.ScopeWarning, error) {
	return slices.Clone(s.warnings), nil
}
func (s *fakeScopeWarnings) SaveScopeWarning(_ context.Context, w store.ScopeWarning, prev int64) error {
	i := slices.IndexFunc(s.warnings, func(p store.ScopeWarning) bool { return p.ID == w.ID })
	if i < 0 && prev != 0 || i >= 0 && s.warnings[i].Version != prev {
		return ErrQueueChanged
	}
	s.changes++
	w.Version = int64(s.changes)
	if i < 0 {
		s.warnings = append(s.warnings, w)
	} else {
		s.warnings[i] = w
	}
	return nil
}

func TestScopeWarningsSourcesAndIdempotentResolution(t *testing.T) {
	f := &fakeScopeWarnings{}
	active := []ScopeWork{
		{TaskID: "b", CopyID: "cb", RuntimeEpoch: 2, Declared: []string{"src/café/test.go"}, Checkpoint: store.Checkpoint{Seq: 20, CopyID: "cb", RuntimeEpoch: 1, Paths: []string{"common.go"}}},
		{TaskID: "a", CopyID: "ca", RuntimeEpoch: 1, Declared: []string{"Src/Café"}, Checkpoint: store.Checkpoint{Seq: 21, CopyID: "ca", RuntimeEpoch: 1, Paths: []string{"common.go"}}},
	}
	sync := func() {
		t.Helper()
		if err := SyncScopeWarnings(t.Context(), f, "p", active); err != nil {
			t.Fatal(err)
		}
	}
	sync()
	if f.changes != 1 || f.warnings[0].Kind != "declared_overlap" || f.warnings[0].TaskLo != "a" {
		t.Fatalf("warning: %+v", f.warnings)
	}
	active[0].Checkpoint.RuntimeEpoch = 2
	sync()
	if f.changes != 2 || f.warnings[1].Kind != "observed_overlap" {
		t.Fatalf("warning: %+v", f.warnings)
	}
	active[0].Checkpoint.Seq++
	sync()
	if f.changes != 2 {
		t.Fatal("unchanged observations produced a second warning")
	}
	active = active[1:]
	sync()
	sync()
	if f.changes != 4 || f.warnings[0].Active || f.warnings[1].Active {
		t.Fatalf("warnings not resolved once: %+v", f.warnings)
	}
}

func TestScopeDigestUsesFullNormalizedSet(t *testing.T) {
	if lhs, rhs := scopePathDigest([]string{"src/z.go", "Src/Café"}), scopePathDigest([]string{"src/café", "src/CAFÉ", "src/Z.go"}); lhs == "" || lhs != rhs {
		t.Fatalf("same normalized set produced different digests: %q %q", lhs, rhs)
	}
	paths := make([]string, maxWarningPaths+1)
	for i := range paths {
		paths[i] = fmt.Sprintf("src/f%03d.go", i)
	}
	f := &fakeScopeWarnings{}
	active := []ScopeWork{
		{TaskID: "a", CopyID: "ca", RuntimeEpoch: 1, Checkpoint: store.Checkpoint{CopyID: "ca", RuntimeEpoch: 1, Seq: 1, Paths: paths}},
		{TaskID: "b", CopyID: "cb", RuntimeEpoch: 1, Checkpoint: store.Checkpoint{CopyID: "cb", RuntimeEpoch: 1, Seq: 2, Paths: paths}},
	}
	sync := func() {
		t.Helper()
		if err := SyncScopeWarnings(t.Context(), f, "p", active); err != nil {
			t.Fatal(err)
		}
	}
	sync()
	first := f.warnings[0]
	if f.changes != 1 || len(first.Paths) != 100 || first.PathCount != 101 || len(first.PathDigest) != 64 {
		t.Fatalf("wrong display or digest: %+v", first)
	}
	active[0].Checkpoint.Seq++
	sync()
	if f.changes != 1 {
		t.Fatal("new checkpoint with the same complete set emitted a second notice")
	}
	paths[len(paths)-1] = "src/zz-tail.go"
	active[1].Checkpoint.Seq++
	sync()
	second := f.warnings[0]
	if f.changes != 2 || second.PathDigest == first.PathDigest || second.PathCount != first.PathCount || !slices.Equal(second.Paths, first.Paths) {
		t.Fatal("a change beyond the display cap was lost")
	}

	// A legacy truncated row still uses the display prefix and checkpoint
	// sequence when it does not carry a persisted digest.
	f.warnings[0].PathDigest = ""
	f.warnings[0].Paths = f.warnings[0].Paths[:64]
	sync()
	if f.changes != 2 {
		t.Fatal("unchanged legacy row was reissued")
	}
	active[0].Checkpoint.Seq++
	sync()
	if f.changes != 3 || f.warnings[0].PathDigest != second.PathDigest {
		t.Fatal("legacy truncated row did not use the conservative fallback")
	}
}

func TestNormalizeScopeRejectsUnsafeAndUsesComponentBoundaries(t *testing.T) {
	for _, p := range []string{"/x", "../x", ".git/x", ".gitmodules", "src/GIT~1/config", "a//b", "sub\\file", "C:drive", "sub/x. "} {
		if _, err := NormalizeScope([]string{p}); err == nil {
			t.Fatalf("accepted %q", p)
		}
	}
	if p, err := NormalizeScope(nil); err != nil || len(p) != 0 {
		t.Fatalf("unknown scope: %v %v", p, err)
	}
	if hit := overlappingPaths([]string{"src/a"}, []string{"src/ab/file"}, true); len(hit) != 0 {
		t.Fatalf("non-component match: %v", hit)
	}
}
