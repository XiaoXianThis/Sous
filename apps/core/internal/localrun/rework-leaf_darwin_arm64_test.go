//go:build cgo

package localrun

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

// Qualification only: these fixtures use flat, small ordinary files. Refuse
// anything else before modifying the managed leaf; do not treat this as a
// general tree installer or a delivery checkpoint.
func reworkLeafFiles(ctx context.Context, path string) (map[string]agentFile, error) {
	entries, err := os.ReadDir(path)
	if err != nil {
		return nil, err
	}
	if len(entries) > 32 {
		return nil, errors.New("canary leaf entry limit")
	}
	for _, e := range entries {
		info, err := e.Info()
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() || info.Sys().(*syscall.Stat_t).Nlink != 1 || info.Size() > 1<<20 {
			return nil, errors.New("unsupported canary leaf entry")
		}
	}
	files, skipped, err := hashAgentTree(ctx, path, false)
	if err != nil || skipped != 0 || len(files) != len(entries) {
		return nil, errors.Join(errors.New("incomplete canary leaf inventory"), err)
	}
	return files, nil
}

type reworkLeafIntent struct {
	Identity  string
	Old, Next map[string]agentFile
}

func observeReworkLeaf(ctx context.Context, path, journal string) string {
	raw, err := os.ReadFile(journal)
	var p reworkLeafIntent
	if err != nil || json.Unmarshal(raw, &p) != nil || reflect.DeepEqual(p.Old, p.Next) {
		return "blocked"
	}
	id, err := IdentifySource(path)
	if err != nil || id != p.Identity {
		return "blocked"
	}
	got, err := reworkLeafFiles(ctx, path)
	if err != nil {
		return "blocked"
	}
	switch {
	case reflect.DeepEqual(got, p.Old):
		return "old"
	case reflect.DeepEqual(got, p.Next):
		return "new_unreceipted"
	default:
		return "blocked"
	}
}

// Caller keeps the real project and copy locks, with the original UID drained
// if a Guest exists. Reuse the exported leaf inode; never rename over it or
// alter the old receipt/baseline. The observer never replays a partial switch.
func switchReworkLeaf(ctx context.Context, a AgentCopy, staged, journal, cut string) error {
	if err := a.checkWorkIdentity(); err != nil {
		return err
	}
	old, err := reworkLeafFiles(ctx, a.work)
	if err != nil {
		return err
	}
	next, err := reworkLeafFiles(ctx, staged)
	if err != nil {
		return err
	}
	if len(old) == 0 || len(next) == 0 || reflect.DeepEqual(old, next) {
		return errors.New("need distinct nonempty test trees")
	}
	f, err := os.OpenFile(journal, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	if err = errors.Join(json.NewEncoder(f).Encode(reworkLeafIntent{a.manifest.WorkIdentity, old, next}), f.Sync(), f.Close(), syncRuntimeDir(filepath.Dir(journal))); err != nil {
		return err
	}
	if cut == "before" {
		return nil
	}
	root, err := os.OpenRoot(a.work)
	if err != nil {
		return err
	}
	defer root.Close()
	incoming, err := os.OpenRoot(staged)
	if err != nil {
		return err
	}
	defer incoming.Close()
	for name := range old {
		if err := root.Remove(name); err != nil {
			return err
		}
	}
	if cut == "midway" {
		return syncRuntimeDir(a.work)
	}
	for name := range next {
		rf, err := incoming.Open(name)
		if err != nil {
			return err
		}
		st, err := rf.Stat()
		if err != nil {
			_ = rf.Close()
			return err
		}
		wf, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, st.Mode().Perm())
		if err != nil {
			_ = rf.Close()
			return err
		}
		_, err = io.Copy(wf, rf)
		if err = errors.Join(err, rf.Close(), wf.Chmod(st.Mode().Perm()), wf.Sync(), wf.Close()); err != nil {
			return err
		}
	}
	return syncRuntimeDir(a.work)
}

// Generate an independently pinned rework input through actual Git and the
// private stage builder. Old a.txt is unchanged; a target-only file distinguishes
// the new inputs without smuggling the ACP witness into the workspace.
func stageReworkCanary(t *testing.T, ctx context.Context, a AgentCopy) string {
	t.Helper()
	s := a.spec
	point, err := a.Checkpoint(ctx)
	if err != nil {
		t.Fatal(err)
	}
	agentCopyGit(t, s.Source, "switch", "-c", "rework-canary-candidate")
	putCopyFile(t, s.Source, "candidate.txt", "candidate\n")
	agentCopyGit(t, s.Source, "add", "candidate.txt")
	agentCopyGit(t, s.Source, "commit", "-qm", "canary candidate")
	candidate := agentCopyGit(t, s.Source, "rev-parse", "HEAD")
	agentCopyGit(t, s.Source, "switch", "main")
	putCopyFile(t, s.Source, "next.txt", "new input\n")
	agentCopyGit(t, s.Source, "add", "next.txt")
	agentCopyGit(t, s.Source, "commit", "-qm", "canary target")
	target := agentCopyGit(t, s.Source, "rev-parse", "HEAD")
	tree := agentCopyGit(t, s.Source, "merge-tree", "--write-tree", target, candidate)
	input := agentCopyGit(t, s.Source, "commit-tree", tree, "-p", target, "-p", candidate, "-m", "canary rework input")
	pin := AgentReworkCopyPin{IntentSeq: 1, RuntimeEpoch: 2, LeaseID: "canary-next", OldBaseline: a.Baseline(), OldCheckpointDigest: point.ManifestDigest, TargetOID: target, SourceCandidateOID: candidate, InputOID: input, InputTreeOID: tree}
	_, where, err := reworkCopyPaths(s, pin)
	if err != nil {
		t.Fatal(err)
	}
	receipt, err := StageAgentReworkCopy(ctx, s, pin)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := ObserveAgentReworkCopy(ctx, s, pin); err != nil || got != receipt {
		t.Fatalf("stage not proven: %v", err)
	}
	return filepath.Join(where, "work")
}

func TestReworkManagedLeafSwitch(t *testing.T) {
	for _, tc := range []struct{ cut, want string }{{"before", "old"}, {"midway", "blocked"}, {"synced", "new_unreceipted"}} {
		t.Run(tc.cut, func(t *testing.T) {
			ctx := t.Context()
			spec := agentCopyTestRepo(t)
			a, err := PrepareAgentCopy(ctx, spec)
			if err != nil {
				t.Fatal(err)
			}
			a.spec.PhysicalKey = a.Baseline().PhysicalKey
			lock, err := lockWorkspacePhysical(ctx, spec.Home, a.spec.PhysicalKey, unix.LOCK_EX)
			if err != nil {
				t.Fatal(err)
			}
			defer lock.Close()
			copyLock, err := lockFile(spec.Home, ".ws-agent-"+agentGuestUser(spec.Project, spec.Agent)+".lock")
			if err != nil {
				t.Fatal(err)
			}
			defer copyLock.Close()
			if err := unix.Flock(int(copyLock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
				t.Fatal(err)
			}
			staged := stageReworkCanary(t, ctx, a)
			journal := filepath.Join(t.TempDir(), "switch.json")
			if err := switchReworkLeaf(ctx, a, staged, journal, tc.cut); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if got := observeReworkLeaf(ctx, a.work, journal); got != tc.want {
					t.Fatalf("switch state=%s want=%s", got, tc.want)
				}
			}
			if got := observeReworkLeaf(ctx, staged, journal); got != "blocked" {
				t.Fatal("identical bytes on a different inode qualified")
			}
			reopened, err := OpenAgentCopy(a.spec, a.Baseline())
			if err != nil || reopened.work != a.work || reopened.writableGuestPath() != a.writableGuestPath() {
				t.Fatal(fmt.Errorf("cannot reopen same managed leaf and guest path: %w", err))
			}
		})
	}
}
