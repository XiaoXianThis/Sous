package localrun

// Project copies for the workstation (decision 0037). Each project keeps a
// copy under SOUS_HOME/projects/<key> that is mounted, writable, into the
// workstation, and a host-only baseline under SOUS_HOME/project-base/<key>.
// Files are APFS clones of the source, so the copies take no extra space
// until they change.
//
// The work copy is written by the Guest. Host code never follows a link in
// it, never runs git in it and never trusts a name or type it finds there.

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

const (
	copyMaxFile    = 64 << 20
	copyMaxEntries = 50000
	collectMax     = 2048
	collectBytes   = 256 << 20
)

// ProjectCopy names the host directories of one project.
type ProjectCopy struct {
	Source   string // the user's project (absolute)
	Work     string // mounted into the workstation
	Base     string // host-only baseline
	Manifest string // host-only record of the baseline
}

// CopyFor lays out a project's copy under home (SOUS_HOME).
func CopyFor(home, key, source string) ProjectCopy {
	return ProjectCopy{Source: source, Work: filepath.Join(home, "projects", key), Base: filepath.Join(home, "project-base", key), Manifest: filepath.Join(home, "project-base", key+".json")}
}

type stamp struct {
	Ino   uint64 `json:"ino"`
	Size  int64  `json:"size"`
	Mtime int64  `json:"mtime"`
	Ctime int64  `json:"ctime"`
}

func stampOf(st unix.Stat_t) stamp {
	return stamp{Ino: st.Ino, Size: st.Size, Mtime: st.Mtim.Nano(), Ctime: st.Ctim.Nano()}
}

// workStamp leaves out ctime: the Guest's chown of synced files changes it
// without changing the content.
func workStamp(st unix.Stat_t) stamp {
	s := stampOf(st)
	s.Ctime = 0
	return s
}

type copyEntry struct {
	SHA    string `json:"sha256"`
	Size   int64  `json:"size"`
	Source stamp  `json:"source"`
	Work   stamp  `json:"work"`
}

type copyManifest struct {
	Version int                  `json:"version"`
	Files   map[string]copyEntry `json:"files"`
}

func (p ProjectCopy) load() copyManifest {
	m := copyManifest{Version: 1, Files: map[string]copyEntry{}}
	b, err := os.ReadFile(p.Manifest)
	if err != nil || json.Unmarshal(b, &m) != nil || m.Version != 1 || m.Files == nil {
		return copyManifest{Version: 1, Files: map[string]copyEntry{}}
	}
	return m
}

func (p ProjectCopy) save(m copyManifest) error {
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	tmp := p.Manifest + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, p.Manifest)
}

// privateDir makes dir (and parents under SOUS_HOME) a real 0700 directory.
func privateDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	st, err := os.Lstat(dir)
	if err != nil || !st.IsDir() || st.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("项目副本目录无效：%s", dir)
	}
	return os.Chmod(dir, 0o700)
}

// entryAt opens name in dir without following links. ok is false for
// links, hard links and special files, which copies skip.
func entryAt(dir int, name string) (f *os.File, st unix.Stat_t, ok bool, err error) {
	if err = unix.Fstatat(dir, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return nil, st, false, err
	}
	flags := safeOpen
	switch st.Mode & unix.S_IFMT {
	case unix.S_IFDIR:
		flags |= unix.O_DIRECTORY
	case unix.S_IFREG:
		if st.Nlink != 1 {
			return nil, st, false, nil
		}
	default:
		return nil, st, false, nil
	}
	fd, err := unix.Openat(dir, name, flags, 0)
	if err != nil {
		if errors.Is(err, unix.ELOOP) {
			return nil, st, false, nil // replaced by a link meanwhile
		}
		return nil, st, false, err
	}
	var now unix.Stat_t
	if err := unix.Fstat(fd, &now); err != nil || now.Ino != st.Ino || now.Dev != st.Dev || now.Mode&unix.S_IFMT != st.Mode&unix.S_IFMT {
		_ = unix.Close(fd)
		return nil, st, false, nil
	}
	return os.NewFile(uintptr(fd), name), now, true, nil
}

// guestSpecial reports a file the Guest made into a link, FIFO or device:
// on the mount it is a plain host file with the type in the override xattr.
func guestSpecial(f *os.File) bool {
	buf := make([]byte, 64)
	for _, name := range []string{"user.msb.override_stat", "user.containers.override_stat"} {
		n, err := unix.Fgetxattr(int(f.Fd()), name, buf)
		if err != nil {
			continue
		}
		if n < 16 {
			return true // unreadable override: treat as not a file
		}
		mode := binary.LittleEndian.Uint32(buf[12:16]) & unix.S_IFMT
		return mode != unix.S_IFREG && mode != unix.S_IFDIR
	}
	return false
}

type walked struct {
	rel string
	f   *os.File
	st  unix.Stat_t
}

// walkFiles visits regular files under root that the import rules allow.
// Directories the rules exclude (dependencies, VCS, secrets) are skipped.
func walkFiles(ctx context.Context, root *os.File, device int32, guest bool, visit func(walked) error) (skipped int, err error) {
	return walkCopyFiles(ctx, root, device, guest, false, visit)
}

func walkCopyFiles(ctx context.Context, root *os.File, device int32, guest, toolchains bool, visit func(walked) error) (skipped int, err error) {
	entries := 0
	var walk func(dir *os.File, prefix string, depth int) error
	walk = func(dir *os.File, prefix string, depth int) error {
		if depth > maxDepth {
			skipped++
			return nil
		}
		names, err := dir.Readdirnames(-1)
		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		slices.Sort(names)
		for _, name := range names {
			if err := ctx.Err(); err != nil {
				return err
			}
			if entries++; entries > copyMaxEntries {
				return fmt.Errorf("项目文件超过 %d 个，请缩小授权范围", copyMaxEntries)
			}
			rel := name
			if prefix != "" {
				rel = prefix + "/" + name
			}
			toolDir := toolchains && rel == ".sous"
			toolFile := toolchains && rel == ".sous/toolchains"
			if !toolDir && !toolFile && (excluded(name) || !relative(rel)) {
				skipped++
				continue
			}
			f, st, ok, err := entryAt(int(dir.Fd()), name)
			if err != nil {
				if errors.Is(err, unix.ENOENT) {
					continue
				}
				return err
			}
			if toolDir && (!ok || st.Mode&unix.S_IFMT != unix.S_IFDIR) || toolFile && (!ok || st.Mode&unix.S_IFMT != unix.S_IFREG || st.Size > 4096) {
				if f != nil {
					f.Close()
				}
				return errors.New("invalid private project toolchain declaration")
			}
			if !ok || st.Dev != device {
				if f != nil {
					f.Close()
				}
				skipped++
				continue
			}
			if guest && guestSpecial(f) {
				f.Close()
				skipped++
				continue
			}
			if st.Mode&unix.S_IFMT == unix.S_IFDIR {
				err = walk(f, rel, depth+1)
				f.Close()
			} else if st.Size > copyMaxFile {
				f.Close()
				skipped++
			} else {
				err = visit(walked{rel, f, st})
				f.Close()
			}
			if err != nil {
				return err
			}
		}
		return nil
	}
	return skipped, walk(root, "", 0)
}

func openDir(abs string) (*os.File, unix.Stat_t, error) {
	parent, name, err := openParent(abs)
	if err != nil {
		return nil, unix.Stat_t{}, err
	}
	defer parent.Close()
	f, st, ok, err := entryAt(int(parent.Fd()), name)
	if err == nil && (!ok || st.Mode&unix.S_IFMT != unix.S_IFDIR) {
		if f != nil {
			f.Close()
		}
		err = fmt.Errorf("不是目录：%s", abs)
	}
	return f, st, err
}

func hashFile(f *os.File) (string, error) {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	h := sha256.New()
	if _, err := io.Copy(h, io.LimitReader(f, copyMaxFile+1)); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// realDir returns a directory fd for rel inside root, replacing anything in
// the way (a link or file the Guest left) with a fresh directory.
func realDir(root *os.Root, rel string) (*os.File, error) {
	cur := ""
	if rel != "" && rel != "." {
		for _, part := range strings.Split(rel, "/") {
			cur = path.Join(cur, part)
			st, err := root.Lstat(cur)
			if err == nil && (!st.IsDir() || st.Mode()&os.ModeSymlink != 0) {
				if err := root.RemoveAll(cur); err != nil {
					return nil, err
				}
				err = os.ErrNotExist
			}
			if errors.Is(err, os.ErrNotExist) {
				if err := root.Mkdir(cur, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
					return nil, err
				}
			} else if err != nil {
				return nil, err
			}
		}
	} else {
		cur = "."
	}
	d, err := root.Open(cur)
	if err != nil {
		return nil, err
	}
	var st unix.Stat_t
	if err := unix.Fstat(int(d.Fd()), &st); err != nil || st.Mode&unix.S_IFMT != unix.S_IFDIR {
		d.Close()
		return nil, errors.New("副本目录被替换")
	}
	return d, nil
}

// place writes src as rel under root: an APFS clone when possible, a copy
// otherwise. Whatever was at rel is removed first.
func place(root *os.Root, rel string, src *os.File) (unix.Stat_t, error) {
	var st unix.Stat_t
	dir, err := realDir(root, path.Dir(rel))
	if err != nil {
		return st, err
	}
	defer dir.Close()
	name := path.Base(rel)
	if err := root.RemoveAll(rel); err != nil {
		return st, err
	}
	if err := unix.Fclonefileat(int(src.Fd()), int(dir.Fd()), name, unix.CLONE_NOFOLLOW); err != nil {
		if _, err := src.Seek(0, io.SeekStart); err != nil {
			return st, err
		}
		fd, err := unix.Openat(int(dir.Fd()), name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
		if err != nil {
			return st, err
		}
		out := os.NewFile(uintptr(fd), name)
		_, err = io.Copy(out, io.LimitReader(src, copyMaxFile+1))
		if err = errors.Join(err, out.Close()); err != nil {
			return st, err
		}
		var sst unix.Stat_t
		if unix.Fstat(int(src.Fd()), &sst) == nil && sst.Mode&0o111 != 0 {
			_ = unix.Fchmodat(int(dir.Fd()), name, 0o700, unix.AT_SYMLINK_NOFOLLOW)
		}
	}
	err = unix.Fstatat(int(dir.Fd()), name, &st, unix.AT_SYMLINK_NOFOLLOW)
	return st, err
}

func prune(ctx context.Context, root *os.Root, dir, prefix string, keep map[string]copyEntry, depth int) error {
	if depth > maxDepth {
		return nil
	}
	f, err := root.Open(dir)
	if err != nil {
		return nil
	}
	names, err := f.Readdirnames(-1)
	f.Close()
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return err
		}
		if excluded(name) {
			continue
		}
		rel := name
		if prefix != "" {
			rel = prefix + "/" + name
		}
		st, err := root.Lstat(rel)
		if err != nil {
			continue
		}
		if st.IsDir() && st.Mode()&os.ModeSymlink == 0 && relative(rel) {
			if err := prune(ctx, root, rel, rel, keep, depth+1); err != nil {
				return err
			}
			continue
		}
		if _, ok := keep[rel]; !ok || !st.Mode().IsRegular() {
			if err := root.RemoveAll(rel); err != nil {
				return err
			}
		}
	}
	return nil
}

// SyncResult is what a sync wrote.
type SyncResult struct {
	Paths   []string // files and their parent directories written to the work copy
	Files   int      // files in the copy's baseline
	Skipped int
}

// Sync makes the work copy and baseline match the source for every file the
// import rules allow. Files the rules exclude (node_modules, build output)
// stay in the work copy as the project's cache.
func (p ProjectCopy) Sync(ctx context.Context) (SyncResult, error) {
	var res SyncResult
	for _, d := range []string{filepath.Dir(p.Work), filepath.Dir(p.Base), p.Work, p.Base} {
		if err := privateDir(d); err != nil {
			return res, err
		}
	}
	src, srcSt, err := openDir(p.Source)
	if err != nil {
		return res, fmt.Errorf("无法打开项目目录：%w", err)
	}
	defer src.Close()
	work, err := os.OpenRoot(p.Work)
	if err != nil {
		return res, err
	}
	defer work.Close()
	base, err := os.OpenRoot(p.Base)
	if err != nil {
		return res, err
	}
	defer base.Close()
	old := p.load()
	next := copyManifest{Version: 1, Files: map[string]copyEntry{}}
	dirs := map[string]bool{}
	res.Skipped, err = walkFiles(ctx, src, srcSt.Dev, false, func(w walked) error {
		e, had := old.Files[w.rel]
		if had && e.Source == stampOf(w.st) {
			if st, err := work.Lstat(w.rel); err == nil {
				if sys, ok := st.Sys().(*syscall.Stat_t); ok && st.Mode().IsRegular() && (stamp{Ino: sys.Ino, Size: sys.Size, Mtime: sys.Mtimespec.Nano()}) == e.Work {
					next.Files[w.rel] = e
					return nil
				}
			}
		}
		sum, err := hashFile(w.f)
		if err != nil {
			return err
		}
		if _, err := place(base, w.rel, w.f); err != nil {
			return fmt.Errorf("无法写入项目基线：%w", err)
		}
		wst, err := place(work, w.rel, w.f)
		if err != nil {
			return fmt.Errorf("无法写入项目副本：%w", err)
		}
		next.Files[w.rel] = copyEntry{SHA: sum, Size: w.st.Size, Source: stampOf(w.st), Work: workStamp(wst)}
		res.Paths = append(res.Paths, w.rel)
		for d := path.Dir(w.rel); d != "."; d = path.Dir(d) {
			dirs[d] = true
		}
		return nil
	})
	if err != nil {
		return res, err
	}
	for rel := range old.Files {
		if _, ok := next.Files[rel]; !ok {
			_ = base.RemoveAll(rel)
		}
	}
	// Anything else at an importable path (an earlier task's new file, a
	// link) goes; excluded trees are the project's cache and stay.
	if err := prune(ctx, work, ".", "", next.Files, 0); err != nil {
		return res, err
	}
	for d := range dirs {
		res.Paths = append(res.Paths, d)
	}
	slices.Sort(res.Paths)
	res.Files = len(next.Files)
	return res, p.save(next)
}

// Collect compares the work copy with the baseline and returns the changed
// files as before/after snapshots for the report.
func (p ProjectCopy) Collect(ctx context.Context) (before, after snapshot, err error) {
	before, after = newSnapshot(), newSnapshot()
	man := p.load()
	work, workSt, err := openDir(p.Work)
	if err != nil {
		return before, after, err
	}
	defer work.Close()
	base, err := os.OpenRoot(p.Base)
	if err != nil {
		return before, after, err
	}
	defer base.Close()
	seen := map[string]bool{}
	total := 0
	add := func(s *snapshot, rel string, r io.Reader) error {
		if len(s.files) >= collectMax {
			return fmt.Errorf("改动的文件超过 %d 个", collectMax)
		}
		data, err := io.ReadAll(io.LimitReader(r, copyMaxFile+1))
		if err != nil {
			return err
		}
		if total += len(data); total > collectBytes {
			return errors.New("改动的总大小超过 256 MiB")
		}
		s.files[rel] = data
		return nil
	}
	readBase := func(rel string, e copyEntry) error {
		f, err := base.Open(rel)
		if err != nil {
			return fmt.Errorf("项目基线缺少 %q", rel)
		}
		defer f.Close()
		data, err := io.ReadAll(io.LimitReader(f, copyMaxFile+1))
		if err != nil || digest(data) != e.SHA {
			return fmt.Errorf("项目基线与记录不一致：%q", rel)
		}
		return add(&before, rel, strings.NewReader(string(data)))
	}
	_, err = walkFiles(ctx, work, workSt.Dev, true, func(w walked) error {
		seen[w.rel] = true
		e, had := man.Files[w.rel]
		if had && workStamp(w.st) == e.Work {
			return nil
		}
		sum, err := hashFile(w.f)
		if err != nil {
			return err
		}
		if had && sum == e.SHA {
			return nil
		}
		if had {
			if err := readBase(w.rel, e); err != nil {
				return err
			}
		}
		if _, err := w.f.Seek(0, io.SeekStart); err != nil {
			return err
		}
		return add(&after, w.rel, w.f)
	})
	if err != nil {
		return before, after, err
	}
	for rel, e := range man.Files {
		if !seen[rel] {
			if err := readBase(rel, e); err != nil {
				return before, after, err
			}
		}
	}
	return before, after, nil
}
