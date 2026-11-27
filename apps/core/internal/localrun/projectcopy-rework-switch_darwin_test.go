package localrun

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

// Toy-only: assumes a quiescent work leaf, not a live Guest or concurrent
// hostile host writer. Unlike a delivery checkpoint, this inventory does not
// filter ignored files, Git metadata, empty directories or anomalous entries.
type switchTestEntry struct {
	Path, Link string
	Mode       fs.FileMode
	Links      uint16
	Size       int64
	Digest     [32]byte
}

func switchTestInventory(root *os.Root) ([]switchTestEntry, error) {
	info, err := root.Lstat(".")
	if err != nil {
		return nil, err
	}
	dev := info.Sys().(*syscall.Stat_t).Dev
	var entries []switchTestEntry
	err = fs.WalkDir(root.FS(), ".", func(path string, _ fs.DirEntry, err error) error {
		if err != nil || path == "." {
			return err
		}
		if len(entries) >= 256 {
			return errors.New("toy path limit")
		}
		st, err := root.Lstat(path)
		if err != nil {
			return err
		}
		native := st.Sys().(*syscall.Stat_t)
		if native.Dev != dev {
			return errors.New("cross-device entry")
		}
		e := switchTestEntry{Path: path, Mode: st.Mode()}
		switch {
		case st.Mode()&os.ModeSymlink != 0:
			e.Link, err = root.Readlink(path)
		case st.Mode().IsRegular():
			e.Links = native.Nlink
			if e.Links != 1 {
				// An alias may refer to an inode outside this leaf. Inventory
				// its presence but never open it or fingerprint its contents.
				break
			}
			e.Size = st.Size()
			if st.Size() > 1<<20 {
				return errors.New("toy file limit")
			}
			f, openErr := root.Open(path)
			if openErr != nil {
				return openErr
			}
			defer f.Close()
			opened, statErr := f.Stat()
			if statErr != nil || !os.SameFile(st, opened) || opened.Mode() != st.Mode() {
				return errors.Join(errors.New("entry drift"), statErr)
			}
			h := sha256.New()
			n, readErr := io.Copy(h, io.LimitReader(f, 1<<20+1))
			if readErr != nil || n != st.Size() {
				return errors.Join(errors.New("file drift"), readErr)
			}
			copy(e.Digest[:], h.Sum(nil))
		}
		entries = append(entries, e)
		return err
	})
	return entries, err
}

type switchTestIntent struct {
	RootID    string
	Old, Next []switchTestEntry
}

// Classify from the persisted intent and on-disk bytes alone. This helper
// deliberately has no repair branch and never issues a success receipt.
func observeSwitchTest(work, journal string) string {
	var pin switchTestIntent
	data, err := os.ReadFile(journal)
	if err != nil || json.Unmarshal(data, &pin) != nil || reflect.DeepEqual(pin.Old, pin.Next) {
		return "blocked"
	}
	id, err := IdentifySource(work)
	if err != nil || id != pin.RootID {
		return "blocked"
	}
	root, err := os.OpenRoot(work)
	if err != nil {
		return "blocked"
	}
	defer root.Close()
	got, err := switchTestInventory(root)
	if err != nil {
		return "blocked"
	}
	switch {
	case reflect.DeepEqual(got, pin.Old):
		return "old"
	case reflect.DeepEqual(got, pin.Next):
		return "new_unreceipted"
	default:
		return "blocked"
	}
}

func TestReworkToySameLeafSwitchObservation(t *testing.T) {
	for _, tc := range []struct{ cut, want string }{{"before", "old"}, {"midway", "blocked"}, {"synced", "new_unreceipted"}} {
		t.Run(tc.cut, func(t *testing.T) {
			spec := agentCopyTestRepo(t)
			work, stage, outside := realTemp(t), realTemp(t), realTemp(t)
			putCopyFile(t, outside, "sentinel", "outside\n")
			putCopyFile(t, work, "a.txt", "old result\n")
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			must(os.Mkdir(filepath.Join(work, ".git"), 0o700))
			putCopyFile(t, work, ".git/config", "old metadata\n")
			must(os.Mkdir(filepath.Join(work, "empty"), 0o700))
			putCopyFile(t, work, ".ignored", "ignored by delivery\n")
			must(os.Symlink(outside, filepath.Join(work, "escape")))
			must(os.Link(filepath.Join(outside, "sentinel"), filepath.Join(work, "hard")))
			must(unix.Mkfifo(filepath.Join(work, "pipe"), 0o600))
			putCopyFile(t, spec.Source, "a.txt", "new result\n")
			putCopyFile(t, spec.Source, "new.txt", "target-only bytes\n")
			agentCopyGit(t, spec.Source, "add", "a.txt", "new.txt")
			agentCopyGit(t, spec.Source, "commit", "-qm", "next input")
			_, err := materializeGitBase(t.Context(), spec.Source, agentCopyGit(t, spec.Source, "rev-parse", "HEAD"), stage)
			must(err)
			id, err := IdentifySource(work)
			must(err)
			root, err := os.OpenRoot(work)
			must(err)
			incoming, err := os.OpenRoot(stage)
			must(err)
			defer incoming.Close()
			old, err := switchTestInventory(root)
			must(err)
			next, err := switchTestInventory(incoming)
			must(err)
			oldByPath := make(map[string]switchTestEntry)
			for _, e := range old {
				oldByPath[e.Path] = e
			}
			if len(old) != 8 || oldByPath["escape"].Link != outside || oldByPath["hard"].Links != 2 ||
				oldByPath["pipe"].Mode&os.ModeNamedPipe == 0 || oldByPath[".git/config"].Size == 0 || oldByPath[".ignored"].Size == 0 {
				t.Fatalf("incomplete old inventory: %+v", old)
			}
			// This prototype only installs a flat, ordinary Git materialization.
			// Validate the entire input before the first mutation.
			for _, e := range next {
				if !e.Mode.IsRegular() || e.Links != 1 || strings.Contains(e.Path, "/") {
					t.Fatalf("unsupported staged entry: %+v", e)
				}
			}
			journal := filepath.Join(realTemp(t), "intent.json")
			f, err := os.OpenFile(journal, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
			must(err)
			must(json.NewEncoder(f).Encode(switchTestIntent{RootID: id, Old: old, Next: next}))
			must(f.Sync())
			must(f.Close())
			must(syncRuntimeDir(filepath.Dir(journal)))
			if tc.cut != "before" {
				// Remove entries, never truncate an inode supplied by the old
				// tree. RemoveAll removes symlinks themselves, not their targets.
				must(root.Remove("a.txt"))
				if tc.cut == "synced" {
					for _, e := range old {
						if e.Path != "a.txt" && !strings.Contains(e.Path, "/") {
							must(root.RemoveAll(e.Path))
						}
					}
					for _, e := range next {
						data, err := incoming.ReadFile(e.Path)
						must(err)
						f, err := root.OpenFile(e.Path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, e.Mode.Perm())
						must(err)
						_, err = f.Write(data)
						must(errors.Join(err, f.Chmod(e.Mode.Perm()), f.Sync(), f.Close()))
					}
				}
				must(syncRuntimeDir(work))
			}
			must(root.Close()) // observation reopens both persisted inputs
			for i := 0; i < 2; i++ {
				if got := observeSwitchTest(work, journal); got != tc.want {
					t.Fatalf("observation=%s, want %s", got, tc.want)
				}
			}
			gotID, err := IdentifySource(work)
			if err != nil || gotID != id {
				t.Fatalf("work root identity changed: %s (%v)", gotID, err)
			}
			data, err := os.ReadFile(filepath.Join(outside, "sentinel"))
			if err != nil || string(data) != "outside\n" {
				t.Fatalf("escaped write: %q (%v)", data, err)
			}
			if tc.cut == "midway" {
				if _, err := os.Lstat(filepath.Join(work, "a.txt")); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("observer replayed the update")
				}
			}
			if got := observeSwitchTest(stage, journal); got != "blocked" {
				t.Fatalf("identical content on wrong leaf was accepted: %s", got)
			}
		})
	}
}
