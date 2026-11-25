package autowork

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"slices"
	"strings"

	"github.com/XiaoXianThis/Sous/apps/core/internal/localrun"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

const (
	maxScopePaths   = 128
	maxWarningPaths = 100
)

// NormalizeScope validates advisory path components. Empty is unknown, not
// clearance to write anywhere. Preserve display spelling; match conservatively
// even when we don't know the filesystem's case/normalization behavior.
func NormalizeScope(paths []string) ([]string, error) {
	if len(paths) > maxScopePaths {
		return nil, errors.New("too many scope paths")
	}
	return scopePaths(paths)
}

func scopePaths(paths []string) ([]string, error) {
	out := make([]string, 0, len(paths))
	seen := map[string]bool{}
	for _, p := range paths {
		if !safeRepoPath(p) {
			return nil, errors.New("invalid project-relative scope path")
		}
		k := scopeKey(p)
		for part := range strings.SplitSeq(k, "/") {
			if strings.HasPrefix(part, "git~") || strings.HasPrefix(part, "gitmod~") || part == ".hg" || part == ".svn" || part == ".sous" {
				return nil, errors.New("metadata path in scope")
			}
		}
		if !seen[k] {
			seen[k] = true
			out = append(out, p)
		}
	}
	slices.Sort(out)
	return out, nil
}

func scopeKey(p string) string { return norm.NFC.String(cases.Fold().String(norm.NFC.String(p))) }

func pathContains(parent, child string) bool {
	return parent == child || strings.HasPrefix(child, parent+"/")
}

// ScopeWork is taken from the active-work snapshot, not from a model report.
// A checkpoint must be the latest trusted host observation for this copy and
// runtime epoch; no current checkpoint means observed scope is unknown.
type ScopeWork struct {
	TaskID, CopyID string
	RuntimeEpoch   int64
	Declared       []string
	Checkpoint     store.Checkpoint
}

// ScopeWarningStore commits each changed warning with its notifications in
// the same transaction. The adapter resolves tasks to authorized recipients,
// sending just once to a bot that owns both tasks. CAS handles concurrent
// refreshes; with the same warning version no second notice is emitted.
type ScopeWarningStore interface {
	ScopeWarnings(context.Context, string, bool, int) ([]store.ScopeWarning, error)
	SaveScopeWarning(context.Context, store.ScopeWarning, int64) error
}

// SyncScopeWarnings reconciles only overlap warnings. Merge conflicts belong
// to the queue and must remain visible until that entry is resolved.
func SyncScopeWarnings(ctx context.Context, db ScopeWarningStore, project string, active []ScopeWork) error {
	// P3 limits each project to its owner bot's ten working agents.
	if project == "" || len(active) > 10 {
		return errors.New("invalid active scope snapshot")
	}
	type checked struct {
		id                 string
		declared, observed []string
		seq                int64
	}
	works := make([]checked, 0, len(active))
	seen := map[string]bool{}
	for _, task := range active {
		if task.TaskID == "" || seen[task.TaskID] {
			return errors.New("duplicate or missing task in scope snapshot")
		}
		seen[task.TaskID] = true
		declared, err := NormalizeScope(task.Declared)
		if err != nil {
			return err
		}
		w := checked{id: task.TaskID, declared: declared}
		c := task.Checkpoint
		if c.Seq > 0 && c.CopyID != "" && c.CopyID == task.CopyID && c.RuntimeEpoch > 0 && c.RuntimeEpoch == task.RuntimeEpoch {
			if len(c.Paths) > localrun.ProjectCheckpointLimit {
				return errors.New("too many checkpoint paths")
			}
			w.observed, err = scopePaths(c.Paths)
			if err != nil {
				return err
			}
			w.seq = c.Seq
		}
		works = append(works, w)
	}
	slices.SortFunc(works, func(a, b checked) int { return strings.Compare(a.id, b.id) })
	old, err := db.ScopeWarnings(ctx, project, false, maxMergeQueueEntries+1)
	if err != nil {
		return err
	}
	if len(old) > maxMergeQueueEntries {
		return errors.New("scope warning view is truncated")
	}
	prior := map[string]store.ScopeWarning{}
	for _, warning := range old {
		if warning.ProjectID != project {
			return errors.New("invalid scope warning project")
		}
		prior[warning.ID] = warning
	}
	for i, a := range works {
		for _, b := range works[i+1:] {
			for _, kind := range []string{"declared_overlap", "observed_overlap"} {
				var paths []string
				var seqA, seqB int64
				if kind == "declared_overlap" {
					paths = overlappingPaths(a.declared, b.declared, true)
				} else {
					paths = overlappingPaths(a.observed, b.observed, false)
					seqA, seqB = a.seq, b.seq
				}
				if len(paths) == 0 {
					continue
				}
				id := scopeWarningID(project, a.id, b.id, kind)
				prev := prior[id]
				delete(prior, id)
				display := paths[:min(len(paths), maxWarningPaths)]
				digest := scopePathDigest(paths)
				if sameScopeWarning(prev, paths, digest, seqA, seqB) {
					continue
				}
				next := store.ScopeWarning{ID: id, ProjectID: project, TaskLo: a.id, TaskHi: b.id, Kind: kind,
					CheckpointLo: seqA, CheckpointHi: seqB, Paths: display, PathCount: len(paths), PathDigest: digest, Active: true, AnchorMessage: prev.AnchorMessage}
				if err := db.SaveScopeWarning(ctx, next, prev.Version); err != nil {
					return err
				}
			}
		}
	}
	for _, prev := range prior {
		if prev.Active && (prev.Kind == "declared_overlap" || prev.Kind == "observed_overlap") {
			prev.Active = false
			if err := db.SaveScopeWarning(ctx, prev, prev.Version); err != nil {
				return err
			}
		}
	}
	return nil
}

func scopePathDigest(paths []string) string {
	keys := make([]string, len(paths))
	for i, p := range paths {
		keys[i] = scopeKey(p)
	}
	slices.Sort(keys)
	h := sha256.Sum256([]byte(strings.Join(slices.Compact(keys), "\x00")))
	return hex.EncodeToString(h[:])
}

func sameScopeWarning(prev store.ScopeWarning, paths []string, digest string, seqA, seqB int64) bool {
	if !prev.Active || prev.PathCount != len(paths) {
		return false
	}
	if prev.PathDigest != "" {
		return prev.PathDigest == digest
	}
	// Old rows have only a display prefix, possibly from a smaller cap.
	// For a truncated row, a new checkpoint might have changed the tail.
	n := len(prev.Paths)
	return n > 0 && n <= len(paths) && slices.Equal(prev.Paths, paths[:n]) &&
		(n == len(paths) || prev.CheckpointLo == seqA && prev.CheckpointHi == seqB)
}

func scopeWarningID(project, a, b, kind string) string {
	h := sha256.Sum256([]byte(strings.Join([]string{project, a, b, kind}, "\x00")))
	return hex.EncodeToString(h[:16])
}

func overlappingPaths(a, b []string, prefixes bool) []string {
	left := map[string]string{}
	for _, p := range a {
		left[scopeKey(p)] = p
	}
	right := map[string]string{}
	for _, p := range b {
		right[scopeKey(p)] = p
	}
	hits := map[string]string{}
	match := func(paths, other map[string]string) {
		for k, p := range paths {
			for probe := k; ; {
				if q, ok := other[probe]; ok {
					if prev, hit := hits[k]; !hit || p < prev {
						hits[k] = p
					}
					if probe == k && q < hits[k] {
						hits[k] = q
					}
					break
				}
				i := strings.LastIndexByte(probe, '/')
				if !prefixes || i < 0 {
					break
				}
				probe = probe[:i]
			}
		}
	}
	match(left, right)
	if prefixes {
		match(right, left)
	}
	out := make([]string, 0, len(hits))
	for _, p := range hits {
		out = append(out, p)
	}
	slices.Sort(out)
	return out
}
