package localrun

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"golang.org/x/sys/unix"
	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

var gitOIDPattern = regexp.MustCompile(`^(?:[a-f0-9]{40}|[a-f0-9]{64})$`)

type agentFile struct {
	SHA        string `json:"sha256"`
	Executable bool   `json:"executable,omitempty"`
}

type agentCopyManifest struct {
	Baseline       AgentCopyBaseline    `json:"baseline"`
	Mode           AgentCopyMode        `json:"mode"`
	SourceIdentity string               `json:"source_identity"`
	WorkIdentity   string               `json:"work_identity,omitempty"`
	Files          map[string]agentFile `json:"files"`
	Skipped        int                  `json:"skipped"`
}

type AgentCopy struct {
	spec                   AgentCopySpec
	projectPath, agentPath string
	// The work directory is the only writable host material visible to this
	// agent. The baseline and receipt directories are never mounted writable.
	work, base, readOnly, receipt string
	manifest                      agentCopyManifest
}

func agentCopyLayout(s AgentCopySpec) (AgentCopy, error) {
	project, agent := guestwork.PrivateCopySegment(s.Project), guestwork.PrivateCopySegment(s.Agent)
	if !filepath.IsAbs(s.Home) || filepath.Clean(s.Home) != s.Home || project == "" || agent == "" {
		return AgentCopy{}, errors.New("invalid private copy identifiers")
	}
	p := AgentCopy{spec: s, projectPath: project, agentPath: agent,
		work:    filepath.Join(s.Home, "projects", guestwork.PrivateCopyTree, project, agent),
		receipt: filepath.Join(s.Home, "project-base", guestwork.PrivateCopyTree, project, "agents", agent+".json")}
	return p, nil
}

func (a AgentCopy) writableGuestPath() string {
	return guestwork.ProjectRoot + "/" + guestwork.PrivateCopyTree + "/" + a.projectPath + "/" + a.agentPath
}

func (a AgentCopy) Baseline() AgentCopyBaseline { return a.manifest.Baseline }

func copyGitCommand(ctx context.Context, dir string, args ...string) *exec.Cmd {
	prefix := []string{"-c", "core.hooksPath=" + os.DevNull, "-c", "core.fsmonitor=false", "-c", "protocol.allow=never"}
	cmd := exec.CommandContext(ctx, "git", append(prefix, args...)...)
	cmd.Dir = dir
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_NO_REPLACE_OBJECTS=1", "GIT_NO_LAZY_FETCH=1", "GIT_OPTIONAL_LOCKS=0", "GIT_TERMINAL_PROMPT=0", "LANG=C"}
	return cmd
}

func copyGitValue(ctx context.Context, dir string, args ...string) (string, error) {
	out, err := copyGitCommand(ctx, dir, args...).Output()
	return strings.TrimSuffix(string(out), "\n"), err
}

// ProjectPhysicalKey collapses aliases and linked Git worktrees using the
// verified inode identity of the source or of its Git common directory.
func ProjectPhysicalKey(ctx context.Context, source, identity string) (key string, git bool, err error) {
	actual, err := IdentifySource(source)
	if err != nil || identity == "" || actual != identity {
		return "", false, errors.New("project directory grant no longer matches")
	}
	top, topErr := copyGitValue(ctx, source, "rev-parse", "--show-toplevel")
	if topErr != nil {
		// Git metadata that exists but cannot be read is not a plain folder.
		if _, e := os.Lstat(filepath.Join(source, ".git")); !errors.Is(e, os.ErrNotExist) {
			return "", false, errors.New("cannot verify project Git metadata")
		}
		return digest([]byte("dir:" + actual)), false, nil
	}
	top, err = filepath.EvalSymlinks(top)
	if err != nil || top != source {
		return "", false, errors.New("project must be the root of its Git worktree")
	}
	common, err := copyGitValue(ctx, source, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil || !filepath.IsAbs(common) {
		return "", false, errors.New("cannot verify Git common directory")
	}
	common, err = filepath.EvalSymlinks(common)
	if err != nil {
		return "", false, err
	}
	id, err := IdentifySource(common)
	if err != nil {
		return "", false, err
	}
	return digest([]byte("git:" + id)), true, nil
}

func checkedOutCopyRef(ctx context.Context, source string) (string, error) {
	ref, err := copyGitValue(ctx, source, "symbolic-ref", "-q", "--no-recurse", "HEAD")
	if err == nil {
		return ref, nil
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return "", ErrAgentDetachedHead
	}
	return "", err
}

// AgentCheckoutHeadFile resolves the worktree-specific HEAD location at
// preflight, including for linked worktrees and separate Git directories.
func AgentCheckoutHeadFile(ctx context.Context, source string) (string, error) {
	file, err := copyGitValue(ctx, source, "rev-parse", "--path-format=absolute", "--git-path", "HEAD")
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(file) || filepath.Base(file) != "HEAD" {
		return "", ErrAgentCopyPinDrift
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(file))
	if err != nil {
		return "", err
	}
	return filepath.Join(parent, "HEAD"), nil
}

// CheckAgentCheckoutHead samples the pinned worktree's small, regular HEAD
// file without reading repository contents. Reftable has a sentinel file
// instead of a real HEAD, so only for that backend consult Git directly.
// The runner must still verify the full copy pin before publication.
func CheckAgentCheckoutHead(ctx context.Context, source, file string) error {
	parent, name, err := openParent(file)
	if err != nil {
		return err
	}
	defer parent.Close()
	f, st, err := openChecked(int(parent.Fd()), name)
	if err != nil {
		return err
	}
	defer f.Close()
	const maxHead = 4096
	if st.Mode&unix.S_IFMT != unix.S_IFREG || st.Size > maxHead {
		return ErrAgentCopyPinDrift
	}
	b, err := io.ReadAll(io.LimitReader(f, maxHead+1))
	if err != nil {
		return err
	}
	head := strings.TrimSpace(string(b))
	if head == "ref: refs/heads/.invalid" {
		ctx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		_, err := checkedOutCopyRef(ctx, source)
		return err
	}
	if gitOIDPattern.MatchString(head) {
		return ErrAgentDetachedHead
	}
	if len(b) > maxHead || !strings.HasPrefix(head, "ref: refs/") || strings.ContainsAny(strings.TrimPrefix(head, "ref: "), "\x00\r\n\t ") {
		return ErrAgentCopyPinDrift
	}
	return nil
}

func pinnedCopyRef(ctx context.Context, source, ref string) (string, error) {
	if ref == AgentCopyDetachedTarget {
		return "", ErrAgentDetachedHead
	}
	if _, err := checkedOutCopyRef(ctx, source); err != nil {
		return "", err
	}
	if !strings.HasPrefix(ref, "refs/heads/") || strings.HasPrefix(ref, "refs/heads/sous/") {
		return "", errors.New("explicit target ref required")
	}
	if _, err := copyGitValue(ctx, source, "check-ref-format", ref); err != nil {
		return "", err
	}
	if _, err := copyGitValue(ctx, source, "symbolic-ref", "-q", ref); err == nil {
		return "", errors.New("symbolic target ref is unsupported")
	}
	oid, err := copyGitValue(ctx, source, "rev-parse", "--verify", ref+"^{commit}")
	if err != nil || !gitOIDPattern.MatchString(oid) {
		return "", errors.New("cannot pin target ref to a Git commit")
	}
	return oid, nil
}

func agentCopyAllowed(p string) bool {
	if p == ".sous/toolchains" {
		return true
	}
	if !PortablePath(p) {
		return false
	}
	for s := range strings.SplitSeq(strings.ToLower(p), "/") {
		if s == ".gitmodules" || strings.HasPrefix(s, "git~") || strings.HasPrefix(s, "gitmod~") {
			return false
		}
	}
	return true
}

// materializeGitBase reads only regular Git blobs from the pinned commit.
// It never checks out an arbitrary worktree, calls filters, or imports a
// dirty/untracked file as if it were in the recorded commit.
func materializeGitBase(ctx context.Context, source, oid, dir string) (int, error) {
	return materializeGitTree(ctx, source, oid, dir, false)
}

func materializeGitTree(ctx context.Context, source, oid, dir string, exact bool) (int, error) {
	args := []string{"ls-tree", "-z", "-r", "-l"}
	if exact {
		args = append(args, "-t") // include explicit empty subtrees
	}
	list := copyGitCommand(ctx, source, append(args, oid)...)
	pipe, err := list.StdoutPipe()
	if err != nil {
		return 0, err
	}
	if err = list.Start(); err != nil {
		return 0, err
	}
	const maxTreeList = 40 << 20
	out, err := io.ReadAll(io.LimitReader(pipe, maxTreeList+1))
	if err != nil || len(out) > maxTreeList {
		_ = list.Process.Kill()
		_ = list.Wait()
		return 0, errors.New("Git baseline listing exceeds safe bounds")
	}
	err = list.Wait()
	if err != nil {
		return 0, err
	}
	entries := bytes.Split(bytes.TrimSuffix(out, []byte{0}), []byte{0})
	if len(out) == 0 {
		return 0, nil
	}
	if len(entries) > copyMaxEntries {
		return 0, errors.New("Git baseline has too many entries")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return 0, err
	}
	defer root.Close()
	cmd := copyGitCommand(ctx, source, "cat-file", "--batch")
	in, err := cmd.StdinPipe()
	if err != nil {
		return 0, err
	}
	outPipe, err := cmd.StdoutPipe()
	if err != nil {
		return 0, err
	}
	if err = cmd.Start(); err != nil {
		return 0, err
	}
	defer func() { _ = in.Close(); _ = outPipe.Close(); _ = cmd.Wait() }()
	r := bufio.NewReader(outPipe)
	seen := map[string]string{}
	skipped := 0
	var total int64
	for _, row := range entries {
		if err := ctx.Err(); err != nil {
			return skipped, err
		}
		head, p, ok := strings.Cut(string(row), "\t")
		f := strings.Fields(head)
		if !ok || len(f) != 4 || !gitOIDPattern.MatchString(f[2]) {
			return skipped, errors.New("malformed Git tree entry")
		}
		isDir := exact && f[1] == "tree" && f[0] == "040000"
		regular := f[1] == "blob" && (f[0] == "100644" || f[0] == "100755")
		if p == ".sous/toolchains" && !regular || p == ".sous" && exact && !isDir {
			return skipped, errors.New("invalid private project toolchain declaration")
		}
		if !(agentCopyAllowed(p) || p == ".sous" && isDir) || !isDir && !regular {
			skipped++
			continue
		}
		var n int64
		if !isDir {
			n, err = strconv.ParseInt(f[3], 10, 64)
			if err != nil || n < 0 {
				return skipped, errors.New("invalid Git blob size")
			}
			if n > copyMaxFile {
				skipped++
				continue
			}
			total += n
			if total > collectBytes {
				return skipped, errors.New("Git baseline exceeds the copy size limit")
			}
		}
		// APFS may normalize equivalent names even when case-sensitive.
		// Refuse ambiguous paths rather than silently substituting a blob.
		for q := p; q != "."; q = path.Dir(q) {
			k := norm.NFC.String(cases.Fold().String(norm.NFC.String(q)))
			if old, ok := seen[k]; ok && old != q {
				return skipped, errors.New("ambiguous Git tree path")
			}
			seen[k] = q
		}
		if isDir {
			if err := root.Mkdir(p, 0o700); err != nil {
				return skipped, err
			}
			continue
		}
		if _, err = io.WriteString(in, f[2]+"\n"); err != nil {
			return skipped, err
		}
		info, err := r.ReadString('\n')
		if err != nil || info != f[2]+" blob "+f[3]+"\n" {
			return skipped, errors.New("Git blob differs from tree entry")
		}
		if err = root.MkdirAll(path.Dir(p), 0o700); err != nil {
			return skipped, err
		}
		mode := os.FileMode(0o600)
		if f[0] == "100755" {
			mode = 0o700
		}
		file, err := root.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
		if err != nil {
			return skipped, err
		}
		_, err = io.CopyN(file, r, n)
		if err = errors.Join(err, file.Close()); err != nil {
			return skipped, err
		}
		if end, err := r.ReadByte(); err != nil || end != '\n' {
			return skipped, errors.New("malformed Git blob reply")
		}
	}
	if err = in.Close(); err != nil {
		return skipped, err
	}
	return skipped, cmd.Wait()
}

func cloneAgentTree(ctx context.Context, source, target string, guest bool) (map[string]agentFile, int, error) {
	src, st, err := openDir(source)
	if err != nil {
		return nil, 0, err
	}
	defer src.Close()
	root, err := os.OpenRoot(target)
	if err != nil {
		return nil, 0, err
	}
	defer root.Close()
	files := map[string]agentFile{}
	var total int64
	skipped, err := walkCopyFiles(ctx, src, st.Dev, guest, true, func(w walked) error {
		if !agentCopyAllowed(w.rel) {
			return nil
		}
		total += w.st.Size
		if total > collectBytes {
			return errors.New("project copy exceeds the size limit")
		}
		sum, err := hashFile(w.f)
		if err != nil {
			return err
		}
		cloned, err := place(root, w.rel, w.f)
		if err != nil {
			return err
		}
		f, err := root.Open(w.rel)
		if err != nil {
			return err
		}
		defer f.Close()
		mode := os.FileMode(0o600)
		if w.st.Mode&0o111 != 0 {
			mode = 0o700
		}
		if err = stripCloneMetadata(f, mode); err != nil {
			return err
		}
		got, err := hashFile(f)
		var after unix.Stat_t
		if err != nil || sum != got || cloned.Size != w.st.Size || unix.Fstat(int(w.f.Fd()), &after) != nil || stampOf(after) != stampOf(w.st) {
			return errors.New("project file changed while cloning")
		}
		files[w.rel] = agentFile{SHA: sum, Executable: w.st.Mode&0o111 != 0}
		return nil
	})
	return files, skipped, err
}

func stripCloneMetadata(f *os.File, mode os.FileMode) error {
	fd := int(f.Fd())
	n, err := unix.Flistxattr(fd, nil)
	if err != nil && !errors.Is(err, unix.ENOTSUP) {
		return err
	}
	if n > 64<<10 {
		return errors.New("copy metadata exceeds the safe bound")
	}
	if n > 0 {
		list := make([]byte, n)
		n, err = unix.Flistxattr(fd, list)
		if err != nil {
			return err
		}
		for attr := range strings.SplitSeq(string(list[:n]), "\x00") {
			if attr != "" {
				if err = unix.Fremovexattr(fd, attr); err != nil {
					return err
				}
			}
		}
	}
	return f.Chmod(mode)
}

func writeCloneReceipt(where string, m agentCopyManifest) error {
	data, err := json.Marshal(m)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(where), "receipt-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
		return err
	}
	return unix.RenameatxNp(unix.AT_FDCWD, f.Name(), unix.AT_FDCWD, where, unix.RENAME_EXCL)
}

func agentManifestDigest(files map[string]agentFile) string {
	b, _ := json.Marshal(files)
	return digest(b)
}

func loadAgentManifest(file string) (agentCopyManifest, error) {
	var m agentCopyManifest
	f, err := os.Open(file)
	if err != nil {
		return m, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, 40<<20))
	if err != nil {
		return m, err
	}
	if json.Unmarshal(b, &m) != nil || m.Files == nil || len(m.Files) > copyMaxEntries || agentManifestDigest(m.Files) != m.Baseline.ManifestDigest {
		return m, errors.New("invalid private copy baseline")
	}
	return m, nil
}

func (a *AgentCopy) setBase() {
	_, includesTools := a.manifest.Files[".sous/toolchains"]
	a.setBaseWithToolchain(includesTools)
}

func (a *AgentCopy) setBaseWithToolchain(includesTools bool) {
	p := a.manifest.Baseline
	// Git bases are immutable and shared only within the same physical grant.
	// Plain folders have no version identity; their snapshot is per agent.
	name := p.BaseOID
	if name == "" {
		name = "plain-" + a.agentPath
	} else if includesTools {
		// Do not reuse an older cache that omitted the declaration. Older
		// retained copies continue to use their original receipt and cache.
		name += "-tools"
	}
	name = p.PhysicalKey + "-" + name
	a.base = filepath.Join(a.spec.Home, "project-base", guestwork.PrivateCopyTree, a.projectPath, "bases", name)
	a.readOnly = filepath.Join(a.spec.Home, "project-readonly", a.projectPath, name)
}

// ResolveInitialAgentCopyPin chooses the copy mode and pin from the host's
// checkout and the caller's trusted write authorization. Never use it on resume.
func ResolveInitialAgentCopyPin(ctx context.Context, s AgentCopySpec, writable bool) (AgentCopySpec, AgentCopyBaseline, error) {
	if s.TargetRef == AgentCopyDetachedTarget {
		return AgentCopySpec{}, AgentCopyBaseline{}, ErrAgentDetachedHead
	}
	if s.PhysicalKey != "" || s.TargetRef != "" || s.BaseOID != "" || s.Mode != "" {
		return s, AgentCopyBaseline{}, errors.New("initial copy probe does not accept an existing pin or mode")
	}
	key, isGit, err := ProjectPhysicalKey(ctx, s.Source, s.SourceIdentity)
	if err != nil {
		return s, AgentCopyBaseline{}, err
	}
	s.PhysicalKey, s.Mode = key, AgentCopyReadOnly
	if writable {
		s.Mode = AgentCopyPlainWrite
		if isGit {
			s.Mode = AgentCopyGitWrite
		}
	}
	if isGit {
		s.TargetRef, err = checkedOutCopyRef(ctx, s.Source)
		if errors.Is(err, ErrAgentDetachedHead) {
			return AgentCopySpec{}, AgentCopyBaseline{}, err
		}
		if err != nil {
			return s, AgentCopyBaseline{}, err
		}
		s.BaseOID, err = copyGitValue(ctx, s.Source, "rev-parse", "--verify", "HEAD^{commit}")
		if err != nil || !gitOIDPattern.MatchString(s.BaseOID) {
			return s, AgentCopyBaseline{}, errors.New("cannot pin the checked-out commit")
		}
	}
	b, err := ResolveAgentCopyPin(ctx, s)
	if err == nil && isGit {
		head, headErr := copyGitValue(ctx, s.Source, "rev-parse", "--verify", "HEAD^{commit}")
		ref, refErr := checkedOutCopyRef(ctx, s.Source)
		switch {
		case errors.Is(refErr, ErrAgentDetachedHead):
			err = refErr
		case refErr != nil || headErr != nil || ref != s.TargetRef || head != s.BaseOID:
			err = ErrAgentCopyPinDrift
		}
	}
	if errors.Is(err, ErrAgentDetachedHead) {
		return AgentCopySpec{}, AgentCopyBaseline{}, err
	}
	if err != nil {
		return s, AgentCopyBaseline{}, err
	}
	return s, b, nil
}

// ResolveAgentCopyPin verifies the source identity and pins a Git target
// before a copy intent is persisted. Detached checkouts are not admitted.
// It does not open a VM or clone files.
func ResolveAgentCopyPin(ctx context.Context, s AgentCopySpec) (AgentCopyBaseline, error) {
	if s.TargetRef == AgentCopyDetachedTarget {
		return AgentCopyBaseline{}, ErrAgentDetachedHead
	}
	key, isGit, err := ProjectPhysicalKey(ctx, s.Source, s.SourceIdentity)
	if err != nil {
		if s.PhysicalKey != "" {
			err = fmt.Errorf("%w: cannot verify the pinned project: %v", ErrAgentCopyPinDrift, err)
		}
		return AgentCopyBaseline{}, err
	}
	if s.PhysicalKey != "" && s.PhysicalKey != key {
		return AgentCopyBaseline{}, fmt.Errorf("%w: physical project changed before copy publication", ErrAgentCopyPinDrift)
	}
	switch s.Mode {
	case AgentCopyGitWrite:
		if !isGit {
			return AgentCopyBaseline{}, errors.New("Git isolation requires a Git project")
		}
	case AgentCopyPlainWrite:
		if isGit {
			return AgentCopyBaseline{}, errors.New("plain writer cannot run in a Git project")
		}
	case AgentCopyReadOnly:
	default:
		return AgentCopyBaseline{}, errors.New("unknown private copy mode")
	}
	var oid string
	if isGit {
		oid, err = pinnedCopyRef(ctx, s.Source, s.TargetRef)
		if err != nil {
			if s.BaseOID != "" && !errors.Is(err, ErrAgentDetachedHead) {
				return AgentCopyBaseline{}, fmt.Errorf("%w: cannot verify the pinned target ref: %v", ErrAgentCopyPinDrift, err)
			}
			return AgentCopyBaseline{}, err
		}
		if s.ReviewTargetOID != "" {
			if s.Mode != AgentCopyGitWrite || s.ReviewTargetOID != oid || !gitOIDPattern.MatchString(s.BaseOID) {
				return AgentCopyBaseline{}, ErrAgentCopyPinDrift
			}
			parents, err := copyGitValue(ctx, s.Source, "rev-list", "--parents", "-n", "1", s.BaseOID)
			p := strings.Fields(parents)
			if err != nil || len(p) != 3 || p[0] != s.BaseOID || p[1] != oid {
				return AgentCopyBaseline{}, ErrAgentCopyPinDrift
			}
			oid = s.BaseOID
		}
		if s.ConflictInputOID != "" {
			if s.Mode != AgentCopyGitWrite || s.ReviewTargetOID != "" || s.TargetRef == AgentCopyDetachedTarget || s.BaseOID != oid || !gitOIDPattern.MatchString(s.ConflictInputOID) {
				return AgentCopyBaseline{}, ErrAgentCopyPinDrift
			}
			parents, err := copyGitValue(ctx, s.Source, "rev-list", "--parents", "-n", "1", s.ConflictInputOID)
			p := strings.Fields(parents)
			if err != nil || len(p) != 3 || p[0] != s.ConflictInputOID || p[1] != oid || !gitOIDPattern.MatchString(p[2]) {
				return AgentCopyBaseline{}, ErrAgentCopyPinDrift
			}
		}
		if s.BaseOID != "" && s.BaseOID != oid {
			return AgentCopyBaseline{}, fmt.Errorf("%w: target ref advanced before copy publication", ErrAgentCopyPinDrift)
		}
	} else if s.BaseOID != "" || s.TargetRef != "" || s.ReviewTargetOID != "" || s.ConflictInputOID != "" {
		return AgentCopyBaseline{}, errors.New("plain folder does not have a target ref")
	}
	return AgentCopyBaseline{PhysicalKey: key, TargetRef: s.TargetRef, BaseOID: oid}, nil
}

// PrepareAgentCopy publishes one immutable base and private clone from a
// staged directory. The caller holds the short project base lock and the
// copy lease. A retained copy is never synchronized in place.
func PrepareAgentCopy(ctx context.Context, s AgentCopySpec) (AgentCopy, error) {
	a, err := agentCopyLayout(s)
	if err != nil {
		return a, err
	}
	if _, err := os.Lstat(a.receipt); !errors.Is(err, os.ErrNotExist) {
		return a, errors.New("copy already exists or requires reconciliation")
	}
	a.manifest.Baseline, err = ResolveAgentCopyPin(ctx, s)
	if err != nil {
		return a, err
	}
	key, oid := a.manifest.Baseline.PhysicalKey, a.manifest.Baseline.BaseOID
	isGit := oid != ""
	a.manifest.Mode, a.manifest.SourceIdentity = s.Mode, s.SourceIdentity
	var toolEntry string
	if isGit {
		toolEntry, err = copyGitValue(ctx, s.Source, "ls-tree", "-z", "--full-tree", oid, "--", ".sous/toolchains")
		if err != nil {
			return a, err
		}
	}
	a.setBaseWithToolchain(toolEntry != "")
	for _, dir := range []string{filepath.Dir(a.receipt), filepath.Dir(a.base), filepath.Dir(filepath.Dir(a.work)), filepath.Dir(a.work)} {
		if err := privateDir(dir); err != nil {
			return a, err
		}
	}
	stage, err := os.MkdirTemp(filepath.Dir(a.base), "stage-")
	if err != nil {
		return a, err
	}
	defer os.RemoveAll(stage)
	if m, err := loadAgentManifest(filepath.Join(a.base, "manifest.json")); err == nil {
		if m.Baseline.PhysicalKey != key || m.Baseline.BaseOID != oid {
			return a, errors.New("base cache identity changed")
		}
		a.manifest.Files, a.manifest.Skipped, a.manifest.Baseline.ManifestDigest = m.Files, m.Skipped, m.Baseline.ManifestDigest
	} else if errors.Is(err, os.ErrNotExist) {
		files := filepath.Join(stage, "files")
		if err := os.Mkdir(files, 0o700); err != nil {
			return a, err
		}
		if isGit {
			a.manifest.Skipped, err = materializeGitBase(ctx, s.Source, oid, files)
			if err != nil {
				return a, err
			}
			a.manifest.Files, _, err = hashAgentTree(ctx, files, false)
		} else {
			a.manifest.Files, a.manifest.Skipped, err = cloneAgentTree(ctx, s.Source, files, false)
		}
		if err != nil {
			return a, err
		}
		a.manifest.Baseline.ManifestDigest = agentManifestDigest(a.manifest.Files)
		if err = writeCloneReceipt(filepath.Join(stage, "manifest.json"), a.manifest); err != nil {
			return a, err
		}
		if err := a.checkSource(ctx); err != nil {
			return a, err
		}
		if err = unix.RenameatxNp(unix.AT_FDCWD, stage, unix.AT_FDCWD, a.base, unix.RENAME_EXCL); err != nil {
			return a, err
		}
	} else {
		return a, err
	}

	if err := a.checkSource(ctx); err != nil {
		return a, err
	}
	if s.Mode == AgentCopyReadOnly {
		if err := a.prepareReadOnly(ctx); err != nil {
			return a, err
		}
	} else {
		stage, err := os.MkdirTemp(filepath.Dir(a.base), "agent-")
		if err != nil {
			return a, err
		}
		defer os.RemoveAll(stage)
		if s.ConflictInputOID != "" {
			if _, err := materializeGitBase(ctx, s.Source, s.ConflictInputOID, stage); err != nil {
				return a, err
			}
		} else {
			files, _, err := cloneAgentTree(ctx, filepath.Join(a.base, "files"), stage, false)
			if err != nil {
				return a, err
			}
			if agentManifestDigest(files) != a.manifest.Baseline.ManifestDigest {
				return a, errors.New("staged clone differs from pinned baseline")
			}
		}
		if err := a.checkSource(ctx); err != nil {
			return a, err
		}
		if err := unix.RenameatxNp(unix.AT_FDCWD, stage, unix.AT_FDCWD, a.work, unix.RENAME_EXCL); err != nil {
			return a, err
		}
	}
	visible := a.work
	if s.Mode == AgentCopyReadOnly {
		visible = a.readOnly
	}
	a.manifest.WorkIdentity, err = IdentifySource(visible)
	if err != nil {
		return a, err
	}
	// A crash between publication and the receipt leaves a quarantined
	// directory. RENAME_EXCL above will never reuse or overwrite it.
	if err := a.checkSource(ctx); err != nil {
		return a, err
	}
	return a, writeCloneReceipt(a.receipt, a.manifest)
}

func (a AgentCopy) checkSource(ctx context.Context) error {
	b := a.manifest.Baseline
	key, isGit, err := ProjectPhysicalKey(ctx, a.spec.Source, a.spec.SourceIdentity)
	if err != nil || key != b.PhysicalKey {
		return fmt.Errorf("%w: project identity drifted during copy publication", ErrAgentCopyPinDrift)
	}
	if isGit {
		current, err := pinnedCopyRef(ctx, a.spec.Source, b.TargetRef)
		if errors.Is(err, ErrAgentDetachedHead) {
			return err
		}
		target := b.BaseOID
		if a.spec.ReviewTargetOID != "" {
			target = a.spec.ReviewTargetOID
		}
		if err != nil || current != target {
			return fmt.Errorf("%w: target advanced during copy publication", ErrAgentCopyPinDrift)
		}
	}
	return nil
}

func (a AgentCopy) prepareReadOnly(ctx context.Context) error {
	if err := privateDir(filepath.Dir(a.readOnly)); err != nil {
		return err
	}
	if _, err := os.Lstat(a.readOnly); err == nil {
		files, _, err := hashAgentTree(ctx, a.readOnly, false)
		if err != nil || agentManifestDigest(files) != a.manifest.Baseline.ManifestDigest {
			return errors.New("shared base differs from pinned manifest")
		}
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	stage, err := os.MkdirTemp(filepath.Dir(a.base), "readonly-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	files, _, err := cloneAgentTree(ctx, filepath.Join(a.base, "files"), stage, false)
	if err != nil || agentManifestDigest(files) != a.manifest.Baseline.ManifestDigest {
		return errors.New("shared base clone differs from pinned manifest")
	}
	// The readonly export's parent stays root-only in the guest. The VM
	// creates a private bind path beneath the agent's 0700 access directory.
	if err := filepath.WalkDir(stage, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			// Owner stays writable on the host for GC; the Guest sees
			// root ownership and a physically read-only export.
			return os.Chmod(p, 0o755)
		}
		rel, err := filepath.Rel(stage, p)
		if err != nil {
			return err
		}
		mode := os.FileMode(0o444)
		if files[filepath.ToSlash(rel)].Executable {
			mode = 0o555
		}
		return os.Chmod(p, mode)
	}); err != nil {
		return err
	}
	if err := a.checkSource(ctx); err != nil {
		return err
	}
	return unix.RenameatxNp(unix.AT_FDCWD, stage, unix.AT_FDCWD, a.readOnly, unix.RENAME_EXCL)
}

// OpenAgentCopy resumes a retained generation without reading or syncing the
// target branch again. The storage lease supplies the exact original pin.
func OpenAgentCopy(s AgentCopySpec, expected AgentCopyBaseline) (AgentCopy, error) {
	return openRetainedAgentCopy(s, expected, false)
}

// Only fencing may omit the live source identity. It verifies the saved copy
// receipt and the exact physical/manifest pins, but cannot reopen execution.
func openRetainedAgentCopy(s AgentCopySpec, expected AgentCopyBaseline, fenceOnly bool) (AgentCopy, error) {
	a, err := agentCopyLayout(s)
	if err != nil {
		return a, err
	}
	a.manifest, err = loadAgentManifest(a.receipt)
	if err != nil {
		return a, err
	}
	if a.Baseline() != expected || a.manifest.Mode != s.Mode || a.manifest.SourceIdentity == "" ||
		(!fenceOnly || s.SourceIdentity != "") && a.manifest.SourceIdentity != s.SourceIdentity ||
		!gitOIDPattern.MatchString(expected.PhysicalKey) || expected.BaseOID != "" && !gitOIDPattern.MatchString(expected.BaseOID) ||
		fenceOnly && (len(expected.PhysicalKey) != 64 || len(expected.ManifestDigest) != 64 || !gitOIDPattern.MatchString(expected.ManifestDigest) ||
			s.PhysicalKey != expected.PhysicalKey || s.TargetRef != expected.TargetRef || s.BaseOID != expected.BaseOID) {
		return a, errors.New("copy receipt does not match the durable lease")
	}
	a.setBase()
	return a, a.checkWorkIdentity()
}

func (a AgentCopy) checkWorkIdentity() error {
	p := a.work
	if a.spec.Mode == AgentCopyReadOnly {
		p = a.readOnly
	}
	id, err := IdentifySource(p)
	if err != nil || id != a.manifest.WorkIdentity {
		return errors.New("private copy identity changed")
	}
	return nil
}

func hashAgentTree(ctx context.Context, dir string, guest bool) (map[string]agentFile, int, error) {
	files := map[string]agentFile{}
	f, st, err := openDir(dir)
	if err != nil {
		return nil, 0, err
	}
	defer f.Close()
	skipped, err := walkCopyFiles(ctx, f, st.Dev, guest, true, func(w walked) error {
		if !agentCopyAllowed(w.rel) {
			return nil
		}
		h, err := hashFile(w.f)
		if err != nil {
			return err
		}
		var after unix.Stat_t
		if unix.Fstat(int(w.f.Fd()), &after) != nil || stampOf(after) != stampOf(w.st) {
			return errors.New("copy changed during checkpoint")
		}
		files[w.rel] = agentFile{SHA: h, Executable: w.st.Mode&0o111 != 0}
		return nil
	})
	return files, skipped, err
}

// Checkpoint hashes a bounded host-observed file set. Only regular entries
// inside the copy can contribute paths or evidence. A missing baseline path
// is an observed removal and must be checked again before becoming an artifact.
func (a AgentCopy) Checkpoint(ctx context.Context) (AgentCopyCheckpoint, error) {
	if err := a.checkWorkIdentity(); err != nil {
		return AgentCopyCheckpoint{}, err
	}
	if a.spec.Mode == AgentCopyReadOnly {
		return AgentCopyCheckpoint{ManifestDigest: a.Baseline().ManifestDigest, Paths: []string{}}, nil
	}
	files, _, err := hashAgentTree(ctx, a.work, true)
	if err != nil {
		return AgentCopyCheckpoint{}, err
	}
	paths := changedAgentPaths(a.manifest.Files, files)
	if slices.Contains(paths, ".sous/toolchains") {
		return AgentCopyCheckpoint{}, errors.New("only the host project may change .sous/toolchains")
	}
	if len(paths) > ProjectCheckpointLimit {
		return AgentCopyCheckpoint{}, errors.New("checkpoint has too many modified paths")
	}
	return AgentCopyCheckpoint{ManifestDigest: agentManifestDigest(files), Paths: paths}, nil
}

func changedAgentPaths(before, after map[string]agentFile) []string {
	paths := []string{}
	for p, f := range after {
		if before[p] != f {
			paths = append(paths, p)
		}
	}
	for p := range before {
		if _, ok := after[p]; !ok {
			paths = append(paths, p)
		}
	}
	slices.Sort(paths)
	return paths
}

// CollectReport requires a drained UID; bounded bytes are hashed again at
// the artifact boundary rather than trusting the Guest-facing inode stamps.
func (a AgentCopy) CollectReport(ctx context.Context, output string, verifyExit int, logs []byte) (string, AgentCopyCheckpoint, error) {
	point, err := a.Checkpoint(ctx)
	if err != nil {
		return "", AgentCopyCheckpoint{}, err
	}
	before, after := newSnapshot(), newSnapshot()
	before.skipped = a.manifest.Skipped
	if a.spec.Mode != AgentCopyReadOnly {
		latest, _, err := hashAgentTree(ctx, a.work, true)
		if err != nil {
			return "", AgentCopyCheckpoint{}, err
		}
		if agentManifestDigest(latest) != point.ManifestDigest {
			return "", AgentCopyCheckpoint{}, errors.New("copy changed after final checkpoint")
		}
		want := map[string]bool{}
		for _, p := range point.Paths {
			want[p] = true
		}
		collect := func(dir string, guest bool, files map[string]agentFile, dst *snapshot) error {
			f, st, err := openDir(dir)
			if err != nil {
				return err
			}
			defer f.Close()
			count := 0
			_, err = walkFiles(ctx, f, st.Dev, guest, func(w walked) error {
				if !want[w.rel] {
					return nil
				}
				e, ok := files[w.rel]
				if !ok {
					return errors.New("result path appeared after final checkpoint")
				}
				if err := dst.read(ctx, w.rel, w.f); err != nil {
					return err
				}
				if digest(dst.files[w.rel]) != e.SHA {
					return errors.New("result bytes changed after final checkpoint")
				}
				count++
				return nil
			})
			if err != nil {
				return err
			}
			for p := range want {
				if _, ok := files[p]; ok {
					count--
				}
			}
			if count != 0 {
				return errors.New("result is missing checkpoint files")
			}
			return nil
		}
		if err := collect(filepath.Join(a.base, "files"), false, a.manifest.Files, &before); err != nil {
			return "", AgentCopyCheckpoint{}, err
		}
		if err := collect(a.work, true, latest, &after); err != nil {
			return "", AgentCopyCheckpoint{}, err
		}
		// A symlink or special file replacing a regular baseline file must
		// not be interpreted as an intentional deletion.
		root, err := os.OpenRoot(a.work)
		if err != nil {
			return "", AgentCopyCheckpoint{}, err
		}
		defer root.Close()
		for p := range before.files {
			if _, ok := after.files[p]; ok {
				continue
			}
			for rel := p; rel != "."; rel = path.Dir(rel) {
				st, err := root.Lstat(rel)
				if err == nil && (rel == p || !st.IsDir()) || err != nil && !errors.Is(err, os.ErrNotExist) {
					return "", AgentCopyCheckpoint{}, errors.New("unsafe object replaced a baseline path")
				}
			}
		}
	}
	root, err := os.OpenRoot(output)
	if err != nil {
		return "", AgentCopyCheckpoint{}, err
	}
	defer root.Close()
	where, err := writeReportUnder(root, "workstation", before, after, verifyExit, logs)
	if err != nil {
		return "", AgentCopyCheckpoint{}, err
	}
	return filepath.Base(where), point, nil
}
