package autowork

// Delivery (decision D1): a finished task becomes a branch sous/<slug>-<id>
// in the user's repository, built on the host from the reviewed result
// files with a private index. The user's working tree, index and current
// branch are never touched; merging is a separate, explicit step. Folders
// that are not git repositories get "apply with backup" instead.

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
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
	"strings"
	"time"
	"unicode"

	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/localrun"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

// ErrConflict means merging would conflict; nothing was changed.
var ErrConflict = errors.New("合并有冲突，没有改动当前分支")

// git runs git in dir with hooks, credential helpers and user config
// neutralized: delivery never runs repository-provided code.
func git(ctx context.Context, dir string, env []string, stdin []byte, args ...string) ([]byte, error) {
	full := append([]string{"-c", "core.hooksPath=/dev/null", "-c", "credential.helper=", "-c", "core.fsmonitor=false", "-c", "commit.gpgsign=false", "-c", "protocol.file.allow=never"}, args...)
	cmd := exec.CommandContext(ctx, "git", full...)
	cmd.Dir = dir
	cmd.Env = append([]string{"PATH=/usr/bin:/bin:/usr/sbin:/sbin:/opt/homebrew/bin:/usr/local/bin", "HOME=" + os.TempDir(), "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0", "LANG=C"}, env...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(errb.String())
		if len(msg) > 300 {
			msg = msg[:300]
		}
		return out.Bytes(), fmt.Errorf("git %s: %v: %s", args[0], err, msg)
	}
	return out.Bytes(), nil
}

// isRepoRoot reports whether dir is the top of a git work tree.
func isRepoRoot(ctx context.Context, dir string) bool {
	out, err := git(ctx, dir, nil, nil, "rev-parse", "--show-toplevel")
	if err != nil {
		return false
	}
	top, e1 := filepath.EvalSymlinks(strings.TrimSpace(string(out)))
	d, e2 := filepath.EvalSymlinks(dir)
	return e1 == nil && e2 == nil && top == d
}

func (s *Service) baseCommit(dir string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if !isRepoRoot(ctx, dir) {
		return ""
	}
	out, err := git(ctx, dir, nil, nil, "rev-parse", "--verify", "-q", "HEAD^{commit}")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

var nonSlug = regexp.MustCompile(`[^a-z0-9]+`)

func branchName(title, id string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(title) {
		if r < unicode.MaxASCII {
			b.WriteRune(r)
		} else {
			b.WriteRune('-')
		}
	}
	slug := strings.Trim(nonSlug.ReplaceAllString(b.String(), "-"), "-")
	if len(slug) > 32 {
		slug = strings.Trim(slug[:32], "-")
	}
	short := strings.ToLower(id)
	if len(short) > 6 {
		short = short[len(short)-6:]
	}
	if slug == "" {
		slug = "task"
	}
	return "sous/" + slug + "-" + short
}

var (
	validBranch   = regexp.MustCompile(`^sous/[a-z0-9][a-z0-9-]{0,40}$`)
	agentBranchID = regexp.MustCompile(`^[a-z0-9]{1,39}$`)
)

// AgentDeliveryBranch keeps the full task ID. Equal slugs or equal short
// suffixes cannot claim the same result ref.
func AgentDeliveryBranch(title, id string) string {
	id = strings.ToLower(id)
	if !agentBranchID.MatchString(id) {
		return ""
	}
	// Preserve the existing bounded branch shape, shortening only the slug.
	slug := strings.TrimSuffix(strings.TrimPrefix(branchName(title, "x"), "sous/"), "-x")
	slug = strings.TrimRight(slug[:min(len(slug), 40-len(id))], "-")
	return "sous/" + slug + "-" + id
}

// safeRepoPath accepts a project-relative path that git may store.
func safeRepoPath(p string) bool {
	if p == "" || !localrun.PortablePath(p) || path.Clean(p) != p || strings.HasPrefix(p, "/") {
		return false
	}
	for _, part := range strings.Split(p, "/") {
		l := strings.ToLower(strings.TrimRight(part, ". "))
		if l == ".git" || l == ".gitmodules" || strings.HasPrefix(l, "git~") || strings.HasPrefix(l, "gitmod~") || part == ".." {
			return false
		}
	}
	return true
}

// deliver turns a finished result into a branch when the project is a git
// repository. It returns the branch, or "" for non-git folders and tasks
// without changes.
func (s *Service) deliver(ctx context.Context, j job, g grant, base string, r guestwork.Result, deliveredCommit *string) (string, error) {
	if j.Delegation == "" {
		return s.deliverWithWriter(ctx, nil, j, g, base, r, deliveredCommit)
	}
	if !s.bot.enabled() {
		return "", botchat.ErrDenied
	}
	var branch string
	_, err := s.log.Write(ctx, func(w *store.Writer) error {
		var protocol string
		if err := w.Tx().QueryRowContext(ctx, `SELECT execution_protocol FROM auto_work WHERE id=?`, j.ID).Scan(&protocol); err != nil || protocol == store.BotAgentWorkProtocol {
			return botchat.ErrDenied
		}
		if err := s.bot.checkJob(ctx, w, j, botchat.StageDelivery, botchat.OpExecute, false); err != nil {
			return err
		}
		if base != "" && r.Changes > 0 && r.Directory != "" {
			if err := s.checkHostDirectory(ctx, g); err != nil {
				return err
			}
		}
		var err error
		branch, err = s.deliverWithWriter(ctx, w, j, g, base, r, deliveredCommit)
		return err
	})
	return branch, err
}

func (s *Service) deliverWithWriter(ctx context.Context, writer *store.Writer, j job, g grant, base string, r guestwork.Result, deliveredCommit *string) (string, error) {
	if base == "" || r.Changes == 0 || r.Directory == "" {
		return "", nil
	}
	m, err := s.manifest(r)
	if err != nil {
		return "", err
	}
	root, err := s.resultRoot()
	if err != nil {
		return "", err
	}
	defer root.Close()
	tmp, err := os.MkdirTemp("", "sous-index-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)
	env := []string{"GIT_INDEX_FILE=" + filepath.Join(tmp, "index")}
	dir := g.Directory
	if _, err := git(ctx, dir, env, nil, "read-tree", base); err != nil {
		return "", err
	}
	var info strings.Builder
	for i, c := range m.Changes {
		if !safeRepoPath(c.Path) {
			return "", fmt.Errorf("成果包含不安全的路径：%q", c.Path)
		}
		if c.Operation == "removed" {
			if _, err := git(ctx, dir, env, nil, "update-index", "--force-remove", "--", c.Path); err != nil {
				return "", err
			}
			continue
		}
		data, err := readArtifact(root, r.Directory, i, c.AfterFile, c.After, "after")
		if err != nil {
			return "", err
		}
		sha, err := git(ctx, dir, nil, data, "hash-object", "-w", "--stdin")
		if err != nil {
			return "", err
		}
		mode := "100644"
		if old, err := git(ctx, dir, nil, nil, "ls-tree", base, "--", c.Path); err == nil && bytes.HasPrefix(old, []byte("100755")) {
			mode = "100755"
		} else if bytes.HasPrefix(data, []byte("#!")) {
			mode = "100755"
		}
		fmt.Fprintf(&info, "%s %s\t%s\n", mode, strings.TrimSpace(string(sha)), c.Path)
	}
	if info.Len() > 0 {
		if _, err := git(ctx, dir, env, []byte(info.String()), "update-index", "--index-info"); err != nil {
			return "", err
		}
	}
	tree, err := git(ctx, dir, env, nil, "write-tree")
	if err != nil {
		return "", err
	}
	msg := j.Title + "\n\n" + clip(r.Summary, 2000) + "\n\nMade by a Sous helper (task " + j.ID + ")."
	who := []string{"GIT_AUTHOR_NAME=Sous", "GIT_AUTHOR_EMAIL=helper@sous.local", "GIT_COMMITTER_NAME=Sous", "GIT_COMMITTER_EMAIL=helper@sous.local"}
	commit, err := git(ctx, dir, who, []byte(msg), "commit-tree", strings.TrimSpace(string(tree)), "-p", base)
	if err != nil {
		return "", err
	}
	branch := branchName(j.Title, j.ID)
	if !validBranch.MatchString(branch) {
		return "", errors.New("无法生成分支名")
	}
	// Create only: never move an existing ref.
	if _, err := git(ctx, dir, nil, nil, "update-ref", "refs/heads/"+branch, strings.TrimSpace(string(commit)), strings.Repeat("0", 40)); err != nil {
		return "", err
	}
	record := func(w *store.Writer) error {
		_, e := w.Tx().ExecContext(ctx, `UPDATE auto_work SET branch=?,delivery='branch' WHERE id=?`, branch, j.ID)
		return e
	}
	if writer != nil {
		*deliveredCommit = strings.TrimSpace(string(commit))
		return branch, record(writer)
	}
	_, err = s.log.Write(ctx, record)
	return branch, err
}

func readArtifact(root *os.Root, dir string, i int, name, want, side string) ([]byte, error) {
	v, err := artifactBytes(root, dir, i, name, want, side)
	if err != nil {
		return nil, fmt.Errorf("成果文件校验失败：%w", err)
	}
	return v, nil
}

type deliveryRow struct {
	job
	Branch, Base, Delivery, Protocol string
	Result                           guestwork.Result
}

func (s *Service) deliveryRow(ctx context.Context, id string) (d deliveryRow, err error) {
	j, err := s.job(ctx, id)
	if err != nil {
		return d, err
	}
	d.job = j
	var raw []byte
	err = s.log.Store.DB().QueryRowContext(ctx, `SELECT branch,base,delivery,result,execution_protocol FROM auto_work WHERE id=?`, id).Scan(&d.Branch, &d.Base, &d.Delivery, &raw, &d.Protocol)
	if err == nil && len(raw) > 0 {
		err = json.Unmarshal(raw, &d.Result)
	}
	return d, err
}

// Merge brings a finished task into the project: `git merge --no-ff` of its
// branch into the current branch (only with a clean work tree), or, for a
// folder without git, writing the files after backing up what they replace.
func (s *Service) Merge(ctx context.Context, id string) error {
	d, err := s.deliveryRow(ctx, id)
	if err != nil {
		return err
	}
	if d.Protocol == store.BotAgentWorkProtocol {
		return errors.New("P3 成果只能通过项目交付队列处理")
	}
	if d.State != StateDone {
		return errors.New("只有完成的任务可以合并")
	}
	g, err := s.grant(ctx, d.Project)
	if err != nil {
		return errors.New("项目授权已撤销")
	}
	if d.Branch != "" {
		if err := mergeBranch(ctx, g.Directory, d.Branch); err != nil {
			return err
		}
	} else if err := s.apply(ctx, d, g.Directory); err != nil {
		return err
	}
	return s.setState(ctx, id, StateDone, StateMerged)
}

// mergeBranch merges a task branch into the current branch with a clean
// work tree; a conflict is aborted and nothing changes.
func mergeBranch(ctx context.Context, dir, branch string) error {
	if !validBranch.MatchString(branch) {
		return errors.New("分支名无效")
	}
	return mergeRef(ctx, dir, "refs/heads/"+branch)
}

func mergeRef(ctx context.Context, dir, ref string) error {
	if out, err := git(ctx, dir, nil, nil, "status", "--porcelain", "--untracked-files=no"); err != nil || len(bytes.TrimSpace(out)) > 0 {
		return errors.New("项目里有未提交的改动，请先提交或暂存后再合并")
	}
	if _, err := git(ctx, dir, nil, nil, "symbolic-ref", "-q", "HEAD"); err != nil {
		return errors.New("项目当前不在任何分支上，无法合并")
	}
	if _, err := git(ctx, dir, []string{"GIT_AUTHOR_NAME=Sous", "GIT_AUTHOR_EMAIL=helper@sous.local", "GIT_COMMITTER_NAME=Sous", "GIT_COMMITTER_EMAIL=helper@sous.local"}, nil, "merge", "--no-ff", "--no-edit", ref); err != nil {
		_, _ = git(ctx, dir, nil, nil, "merge", "--abort")
		return ErrConflict
	}
	return nil
}

// apply writes a non-git result into the folder, backing up what it
// replaces under <home>/backups/<id>/.
func (s *Service) apply(ctx context.Context, d deliveryRow, dir string) error {
	if d.Result.Directory == "" || d.Result.Changes == 0 {
		return errors.New("这个任务没有可以应用的改动")
	}
	m, err := s.manifest(d.Result)
	if err != nil {
		return err
	}
	res, err := s.resultRoot()
	if err != nil {
		return err
	}
	defer res.Close()
	project, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer project.Close()
	backupDir := filepath.Join(s.cfg.Home, "backups", d.ID)
	if err := os.MkdirAll(backupDir, 0o700); err != nil {
		return err
	}
	backup, err := os.OpenRoot(backupDir)
	if err != nil {
		return err
	}
	defer backup.Close()
	// Check every original first: nothing is written if any file changed
	// since the helper copied it.
	for i, c := range m.Changes {
		if !safeRepoPath(c.Path) {
			return fmt.Errorf("成果包含不安全的路径：%q", c.Path)
		}
		cur, err := readRootFile(project, c.Path)
		switch {
		case c.Operation == "added" && err == nil:
			return fmt.Errorf("%s 在项目里已经存在，没有覆盖", c.Path)
		case c.Operation != "added" && (err != nil || digestHex(cur) != c.Before):
			return fmt.Errorf("%s 在助手开始后被改过，没有覆盖", c.Path)
		}
		_ = i
	}
	var undo []string
	for i, c := range m.Changes {
		if c.Operation != "added" {
			cur, _ := readRootFile(project, c.Path)
			if err := writeRootFile(backup, c.Path, cur); err != nil {
				return err
			}
		}
		undo = append(undo, c.Operation+"\t"+c.Path)
		if c.Operation == "removed" {
			if err := project.Remove(c.Path); err != nil {
				return err
			}
			continue
		}
		data, err := readArtifact(res, d.Result.Directory, i, c.AfterFile, c.After, "after")
		if err != nil {
			return err
		}
		if err := writeRootFile(project, c.Path, data); err != nil {
			return err
		}
	}
	return os.WriteFile(filepath.Join(backupDir, ".sous-undo"), []byte(strings.Join(undo, "\n")+"\n"), 0o600)
}

// Undo reverts an applied non-git result from its backup.
func (s *Service) Undo(ctx context.Context, id string) error {
	d, err := s.deliveryRow(ctx, id)
	if err != nil {
		return err
	}
	if d.Protocol == store.BotAgentWorkProtocol {
		return errors.New("P3 成果只能通过项目交付队列处理")
	}
	if d.State != StateMerged || d.Branch != "" {
		return errors.New("只有已应用到普通文件夹的任务可以撤销")
	}
	g, err := s.grant(ctx, d.Project)
	if err != nil {
		return errors.New("项目授权已撤销")
	}
	backupDir := filepath.Join(s.cfg.Home, "backups", id)
	list, err := os.ReadFile(filepath.Join(backupDir, ".sous-undo"))
	if err != nil {
		return errors.New("找不到备份")
	}
	project, err := os.OpenRoot(g.Directory)
	if err != nil {
		return err
	}
	defer project.Close()
	backup, err := os.OpenRoot(backupDir)
	if err != nil {
		return err
	}
	defer backup.Close()
	for _, line := range strings.Split(strings.TrimSpace(string(list)), "\n") {
		op, p, ok := strings.Cut(line, "\t")
		if !ok || !safeRepoPath(p) {
			continue
		}
		if op == "added" {
			_ = project.Remove(p)
			continue
		}
		data, err := readRootFile(backup, p)
		if err != nil {
			return err
		}
		if err := writeRootFile(project, p, data); err != nil {
			return err
		}
	}
	return s.setState(ctx, id, StateMerged, StateDone)
}

// Discard drops a finished task's branch; the isolated result stays for
// the record.
func (s *Service) Discard(ctx context.Context, id string) error {
	d, err := s.deliveryRow(ctx, id)
	if err != nil {
		return err
	}
	if d.Protocol == store.BotAgentWorkProtocol {
		return errors.New("P3 成果只能通过项目交付队列处理")
	}
	if d.State != StateDone && d.State != StateFailed {
		return errors.New("只有结束的任务可以丢弃")
	}
	if d.Branch != "" {
		if g, err := s.grant(ctx, d.Project); err == nil && validBranch.MatchString(d.Branch) {
			if _, err := git(ctx, g.Directory, nil, nil, "branch", "-D", d.Branch); err != nil && !strings.Contains(err.Error(), "not found") {
				return err
			}
		}
	}
	return s.setState(ctx, id, d.State, StateDiscarded)
}

func readRootFile(root *os.Root, name string) ([]byte, error) {
	st, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, errors.New("不是普通文件")
	}
	f, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, localrun.MaxFile+1))
}

func writeRootFile(root *os.Root, name string, data []byte) error {
	if d := path.Dir(name); d != "." {
		if err := root.MkdirAll(d, 0o755); err != nil {
			return err
		}
	}
	if st, err := root.Lstat(name); err == nil && !st.Mode().IsRegular() {
		return errors.New("目标不是普通文件")
	}
	tmp := name + ".sous-tmp"
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err = errors.Join(err, f.Close()); err != nil {
		_ = root.Remove(tmp)
		return err
	}
	return root.Rename(tmp, name)
}

var _ = sql.ErrNoRows

// ErrDeliveryOverlap means the pre-write check found an original path that
// cannot be replaced without clobbering user changes. Nothing was written.
var ErrDeliveryOverlap = errors.New("用户改动与候选重叠，已保留成果分支")

// DeliveryPathOverlap reports candidate paths only, never unrelated local
// paths or filenames from raw Git output. Reason is a controlled code.
type DeliveryPathOverlap struct {
	Paths  []string
	Reason string
}

func (e *DeliveryPathOverlap) Error() string { return ErrDeliveryOverlap.Error() }
func (e *DeliveryPathOverlap) Unwrap() error { return ErrDeliveryOverlap }

func deliveryGitCommand(ctx context.Context, dir string, env []string, args ...string) *exec.Cmd {
	full := append([]string{"-c", "core.hooksPath=" + os.DevNull, "-c", "core.fsmonitor=false", "-c", "core.untrackedCache=false", "-c", "credential.helper=", "-c", "commit.gpgsign=false", "-c", "protocol.allow=never"}, args...)
	cmd := exec.CommandContext(ctx, "git", full...)
	cmd.Dir = dir
	cmd.Env = append([]string{"PATH=" + os.Getenv("PATH"), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_TERMINAL_PROMPT=0", "GIT_NO_REPLACE_OBJECTS=1", "GIT_NO_LAZY_FETCH=1", "GIT_OPTIONAL_LOCKS=0", "GIT_ATTR_NOSYSTEM=1", "GIT_LITERAL_PATHSPECS=1", "LANG=C"}, env...)
	return cmd
}

var deliveryIdentity = []string{"GIT_AUTHOR_NAME=Sous", "GIT_AUTHOR_EMAIL=helper@sous.local", "GIT_COMMITTER_NAME=Sous", "GIT_COMMITTER_EMAIL=helper@sous.local"}

func deliveryGit(ctx context.Context, dir string, input []byte, args ...string) ([]byte, error) {
	cmd := deliveryGitCommand(ctx, dir, deliveryIdentity, args...)
	if input != nil {
		cmd.Stdin = bytes.NewReader(input)
	}
	out, err := cmd.Output()
	if err != nil {
		return out, fmt.Errorf("git %s: %w", args[0], err)
	}
	return out, nil
}

func deliveryValue(ctx context.Context, dir string, args ...string) (string, error) {
	out, err := deliveryGit(ctx, dir, nil, args...)
	return strings.TrimSuffix(string(out), "\n"), err
}

func allowedTarget(ref string) bool {
	branch, ok := strings.CutPrefix(ref, "refs/heads/")
	return ok && branch != "" && !strings.HasPrefix(branch, "sous/")
}

func plainDeliveryTarget(e DeliveryEntry) bool {
	return e.TargetRef == "" && e.SourceBaseOID == "" && e.SourceTreeOID == "" && e.CandidateOID == "" && e.CandidateTreeOID == "" &&
		e.BranchRef == "" && e.ExpectedTargetOID == "" && e.ExpectedResultOID == ""
}

func validGitDeliveryTarget(e DeliveryEntry) bool {
	return allowedTarget(e.TargetRef) && validCommit.MatchString(e.SourceBaseOID) && validCommit.MatchString(e.CandidateOID) &&
		validCommit.MatchString(e.SourceTreeOID) && validCandidateBranchRef(e.BranchRef)
}

func validDeliveryTarget(e DeliveryEntry) bool {
	return plainDeliveryTarget(e) || validGitDeliveryTarget(e)
}

func exactTarget(ctx context.Context, dir, ref string) (string, error) {
	if ref == localrun.AgentCopyDetachedTarget {
		return "", localrun.ErrAgentDetachedHead
	}
	if !allowedTarget(ref) {
		return "", errors.New("target must be an explicit local branch")
	}
	if _, err := deliveryGit(ctx, dir, nil, "check-ref-format", ref); err != nil {
		return "", err
	}
	head, err := deliveryValue(ctx, dir, "symbolic-ref", "--no-recurse", "HEAD")
	if err != nil || head != ref {
		return "", ErrDeliveryMoved
	}
	// A symbolic branch ref is not an admissible CAS target.
	if _, err := deliveryValue(ctx, dir, "symbolic-ref", "-q", ref); err == nil {
		return "", errors.New("symbolic target branch is unsupported")
	}
	oid, err := deliveryValue(ctx, dir, "rev-parse", "--verify", ref+"^{commit}")
	if err != nil || !validCommit.MatchString(oid) {
		return "", errors.New("target commit cannot be verified")
	}
	return oid, nil
}

type deliveryTreeChange struct {
	path, old, new, oldMode, newMode string
	operation                        string
}

func exactDeliveryDiff(ctx context.Context, dir, a, b string) ([]deliveryTreeChange, error) {
	if !validCommit.MatchString(a) || !validCommit.MatchString(b) {
		return nil, errors.New("invalid tree identity")
	}
	out, err := deliveryGit(ctx, dir, nil, "diff-tree", "--no-commit-id", "--no-ext-diff", "--no-textconv", "--no-renames", "--no-abbrev", "--raw", "-r", "-z", a, b, "--")
	if err != nil {
		return nil, err
	}
	rows := bytes.Split(bytes.TrimSuffix(out, []byte{0}), []byte{0})
	if len(out) == 0 {
		return nil, nil
	}
	if len(rows)%2 != 0 || len(rows)/2 > localrun.ProjectCheckpointLimit {
		return nil, errors.New("invalid or oversized prospective diff")
	}
	changes := make([]deliveryTreeChange, 0, len(rows)/2)
	seen := map[string]bool{}
	validMode := func(mode string) bool { return mode == "000000" || mode == "100644" || mode == "100755" }
	for i := 0; i < len(rows); i += 2 {
		parts := strings.Fields(string(rows[i]))
		p := string(rows[i+1])
		if len(parts) != 5 || !strings.HasPrefix(parts[0], ":") || !safeRepoPath(p) || seen[scopeKey(p)] {
			return nil, errors.New("unsafe path in prospective diff")
		}
		oldMode, newMode := parts[0][1:], parts[1]
		if !validMode(oldMode) || !validMode(newMode) || !validCommit.MatchString(parts[2]) || !validCommit.MatchString(parts[3]) {
			return nil, errors.New("non-regular object in prospective diff")
		}
		var op string
		switch parts[4] {
		case "A":
			op = "added"
		case "M":
			op = "modified"
		case "D":
			op = "removed"
		default:
			return nil, errors.New("unsupported prospective change")
		}
		seen[scopeKey(p)] = true
		changes = append(changes, deliveryTreeChange{p, parts[2], parts[3], oldMode, newMode, op})
	}
	return changes, nil
}

func pathsOfDiff(diff []deliveryTreeChange) []string {
	paths := make([]string, 0, len(diff))
	for _, c := range diff {
		paths = append(paths, c.path)
	}
	slices.Sort(paths)
	return paths
}

// PrepareGitDelivery computes a no-ff result in a private bare repository
// with no user settings, worktree, hooks or custom merge drivers. Conflict
// leaves even the source object store alone. Clean results may import
// dangling Git objects; moving a ref is a separate reviewed operation.
func PrepareGitDelivery(ctx context.Context, dir string, e DeliveryEntry) (PreparedDelivery, error) {
	return prepareGitDelivery(ctx, dir, e, true)
}

func prepareGitDelivery(ctx context.Context, dir string, e DeliveryEntry, published bool) (PreparedDelivery, error) {
	return prepareGitDeliveryInput(ctx, dir, e, published, false)
}

// Repair input may contain Git conflict markers. It is never returned to the merge queue.
func prepareGitDeliveryInput(ctx context.Context, dir string, e DeliveryEntry, published, repair bool) (PreparedDelivery, error) {
	target, err := exactTarget(ctx, dir, e.TargetRef)
	if err != nil {
		return PreparedDelivery{}, err
	}
	if !validCommit.MatchString(e.CandidateOID) || !validCommit.MatchString(e.SourceBaseOID) || !validCommit.MatchString(e.SourceTreeOID) || !validCandidateBranchRef(e.BranchRef) {
		return PreparedDelivery{}, errors.New("invalid branch or candidate identity")
	}
	if published {
		if err := checkCandidateBranch(ctx, dir, e); err != nil {
			return PreparedDelivery{}, err
		}
	}
	parents, err := deliveryValue(ctx, dir, "rev-list", "--parents", "-n", "1", e.CandidateOID)
	if err != nil || parents != e.CandidateOID+" "+e.SourceBaseOID {
		return PreparedDelivery{}, errors.New("candidate parent differs from pinned base")
	}
	tree, err := deliveryValue(ctx, dir, "rev-parse", "--verify", e.CandidateOID+"^{tree}")
	if err != nil || tree != e.SourceTreeOID {
		return PreparedDelivery{}, errors.New("candidate tree differs from sealed tree")
	}
	sourceDiff, err := exactDeliveryDiff(ctx, dir, e.SourceBaseOID, e.CandidateOID)
	if err != nil {
		return PreparedDelivery{}, err
	}
	objects, err := deliveryValue(ctx, dir, "rev-parse", "--path-format=absolute", "--git-path", "objects")
	if err != nil || !filepath.IsAbs(objects) || strings.ContainsAny(objects, "\r\n") {
		return PreparedDelivery{}, errors.New("cannot locate trusted Git objects")
	}
	format, err := deliveryValue(ctx, dir, "rev-parse", "--show-object-format")
	if err != nil || (format != "sha1" && format != "sha256") {
		return PreparedDelivery{}, errors.New("unsupported Git object format")
	}
	tmp, err := os.MkdirTemp("", "sous-preflight-")
	if err != nil {
		return PreparedDelivery{}, err
	}
	defer os.RemoveAll(tmp)
	if _, err = deliveryGit(ctx, tmp, nil, "init", "--bare", "--template=", "--object-format="+format); err != nil {
		return PreparedDelivery{}, err
	}
	if err = os.WriteFile(filepath.Join(tmp, "objects", "info", "alternates"), []byte(objects+"\n"), 0o600); err != nil {
		return PreparedDelivery{}, err
	}
	output, err := deliveryGit(ctx, tmp, nil, "merge-tree", "--write-tree", "--name-only", "--no-messages", "-z", target, e.CandidateOID)
	tree, conflicts, _ := strings.Cut(string(output), "\x00")
	tree = strings.TrimSuffix(tree, "\n")
	if err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 1 || !validCommit.MatchString(tree) {
			return PreparedDelivery{}, err
		}
		if !repair {
			return PreparedDelivery{TargetOID: target, Paths: deliveryNoticePaths(strings.Split(conflicts, "\x00"))}, ErrConflict
		}
	}
	if !validCommit.MatchString(tree) || !repair && conflicts != "" {
		return PreparedDelivery{}, errors.New("invalid prospective result tree")
	}
	diff, err := exactDeliveryDiff(ctx, tmp, target, tree)
	if err != nil {
		return PreparedDelivery{}, err
	}
	message := "Merge reviewed Sous delivery\n"
	if repair {
		allowed := pathsOfDiff(sourceDiff)
		for _, p := range pathsOfDiff(diff) {
			if _, ok := slices.BinarySearch(allowed, p); !ok {
				return PreparedDelivery{}, botchat.ErrScopeConflict
			}
		}
		for _, p := range strings.Split(conflicts, "\x00") {
			if _, ok := slices.BinarySearch(allowed, p); p != "" && !ok {
				return PreparedDelivery{}, botchat.ErrScopeConflict
			}
		}
		message = "Sous conflict repair input (not verified for delivery)\n"
	}
	result, err := deliveryGit(ctx, tmp, []byte(message), "commit-tree", tree, "-p", target, "-p", e.CandidateOID)
	if err != nil {
		return PreparedDelivery{}, err
	}
	oid := strings.TrimSpace(string(result))
	if !validCommit.MatchString(oid) {
		return PreparedDelivery{}, errors.New("invalid result commit")
	}
	pack, err := os.CreateTemp(tmp, "pack-")
	if err != nil {
		return PreparedDelivery{}, err
	}
	defer pack.Close()
	cmd := deliveryGitCommand(ctx, tmp, nil, "pack-objects", "--stdout", "--revs", "--local")
	cmd.Stdin = strings.NewReader(oid + "\n^" + target + "\n^" + e.CandidateOID + "\n")
	cmd.Stdout = pack
	if err = cmd.Run(); err != nil {
		return PreparedDelivery{}, err
	}
	if _, err = pack.Seek(0, io.SeekStart); err != nil {
		return PreparedDelivery{}, err
	}
	p := PreparedDelivery{TargetOID: target, ResultOID: oid, ResultTreeOID: tree, Paths: pathsOfDiff(diff)}
	if latest, err := exactTarget(ctx, dir, e.TargetRef); err != nil {
		return p, err
	} else if latest != target {
		return p, ErrDeliveryMoved
	}
	cmd = deliveryGitCommand(ctx, dir, nil, "unpack-objects")
	cmd.Stdin = pack
	if err = cmd.Run(); err != nil {
		return PreparedDelivery{}, err
	}
	return p, nil
}

var conflictMarker = regexp.MustCompile(`(?m)^(<{7,} |>{7,} |={7,}\r?$)`)

func unresolvedConflictMarkers(body []byte) bool { return conflictMarker.Match(body) }

// BuildGitCandidate builds the immutable prospective branch tip from a
// verified private-copy result and its saved base. Only Git objects are
// written. The caller must persist branch_intended before publishing the ref.
func (s *Service) BuildGitCandidate(ctx context.Context, dir, title string, e DeliveryEntry, r guestwork.Result) (DeliveryEntry, error) {
	if e.TaskID == "" || e.Revision <= 0 || e.RuntimeEpoch <= 0 || (!allowedTarget(e.TargetRef) && e.TargetRef != localrun.AgentCopyDetachedTarget) || !validCommit.MatchString(e.SourceBaseOID) || r.VerifyExit != 0 || r.Changes <= 0 || !isRepoRoot(ctx, dir) {
		return e, errors.New("verified task result and explicit pinned Git base required")
	}
	rpt, err := s.manifest(r)
	if err != nil {
		return e, err
	}
	repairPaths, err := s.conflictRepairPaths(ctx, dir, e.TaskID)
	if err != nil {
		return e, err
	}
	body, err := json.Marshal(rpt)
	if err != nil {
		return e, err
	}
	root, err := s.resultRoot()
	if err != nil {
		return e, err
	}
	defer root.Close()
	tmp, err := os.MkdirTemp("", "sous-agent-index-")
	if err != nil {
		return e, err
	}
	defer os.RemoveAll(tmp)
	index := func(input []byte, args ...string) ([]byte, error) {
		cmd := deliveryGitCommand(ctx, dir, []string{"GIT_INDEX_FILE=" + filepath.Join(tmp, "index")}, args...)
		if input != nil {
			cmd.Stdin = bytes.NewReader(input)
		}
		return cmd.Output()
	}
	if _, err = index(nil, "read-tree", e.SourceBaseOID); err != nil {
		return e, err
	}
	seen := map[string]bool{}
	lineCounts := newDeliveryLineCounter()
	for i, c := range rpt.Changes {
		var prior []byte
		if !safeRepoPath(c.Path) || seen[scopeKey(c.Path)] {
			return e, errors.New("duplicate or untrusted result path")
		}
		seen[scopeKey(c.Path)] = true
		if repairPaths != nil && !repairPaths[c.Path] {
			return e, botchat.ErrScopeConflict
		}
		line, err := deliveryGit(ctx, dir, nil, "ls-tree", "-z", e.SourceBaseOID, "--", c.Path)
		if err != nil {
			return e, err
		}
		mode := "100644"
		switch c.Operation {
		case "added":
			if len(line) != 0 || c.Before != "" || c.BeforeFile != "" {
				return e, errors.New("added path already exists in pinned tree")
			}
		case "modified", "removed":
			meta, name, ok := strings.Cut(string(bytes.TrimSuffix(line, []byte{0})), "\t")
			parts := strings.Fields(meta)
			if !ok || name != c.Path || len(parts) != 3 || parts[1] != "blob" || !validCommit.MatchString(parts[2]) || (parts[0] != "100644" && parts[0] != "100755") {
				return e, errors.New("unexpected base file type in result")
			}
			mode = parts[0]
			prior, err = readArtifact(root, r.Directory, i, c.BeforeFile, c.Before, "before")
			if err != nil {
				return e, err
			}
			actual, err := deliveryGit(ctx, dir, prior, "hash-object", "--stdin", "--no-filters")
			if err != nil || strings.TrimSpace(string(actual)) != parts[2] {
				return e, errors.New("result before bytes do not match the pinned Git blob")
			}
		default:
			return e, errors.New("unrecognized result operation")
		}
		if c.Operation == "removed" {
			if c.After != "" || c.AfterFile != "" {
				return e, errors.New("removed result includes after bytes")
			}
			if _, err = index(nil, "update-index", "--force-remove", "--", c.Path); err != nil {
				return e, err
			}
			lineCounts.add(prior, nil)
			continue
		}
		after, err := readArtifact(root, r.Directory, i, c.AfterFile, c.After, "after")
		if err != nil {
			return e, err
		}
		if repairPaths != nil && unresolvedConflictMarkers(after) {
			return e, ErrConflict
		}
		oid, err := deliveryGit(ctx, dir, after, "hash-object", "-w", "--stdin", "--no-filters")
		if err != nil {
			return e, err
		}
		if bytes.HasPrefix(after, []byte("#!")) {
			mode = "100755"
		}
		row := []byte(mode + " " + strings.TrimSpace(string(oid)) + "\t" + c.Path + "\x00")
		if _, err = index(row, "update-index", "-z", "--index-info"); err != nil {
			return e, err
		}
		lineCounts.add(prior, after)
	}
	tree, err := index(nil, "write-tree")
	if err != nil {
		return e, err
	}
	e.SourceTreeOID = strings.TrimSpace(string(tree))
	diff, err := exactDeliveryDiff(ctx, dir, e.SourceBaseOID, e.SourceTreeOID)
	if err != nil || len(diff) != len(rpt.Changes) {
		return e, errors.New("candidate tree differs from the sealed result paths")
	}
	for _, d := range diff {
		if !seen[scopeKey(d.path)] {
			return e, errors.New("unexpected path in candidate tree")
		}
	}
	msg := clip(title, 200) + "\n\nSous helper task " + e.TaskID + ".\n"
	commit, err := deliveryGit(ctx, dir, []byte(msg), "commit-tree", e.SourceTreeOID, "-p", e.SourceBaseOID)
	if err != nil {
		return e, err
	}
	e.CandidateOID, e.ManifestDigest = strings.TrimSpace(string(commit)), digestHex(body)
	e.BranchRef = "refs/heads/" + AgentDeliveryBranch(title, e.TaskID)
	if !validCandidateBranchRef(e.BranchRef) || !validCommit.MatchString(e.CandidateOID) {
		return e, errors.New("invalid candidate branch reference")
	}
	e.State, e.TextLines = "branch_intended", lineCounts.result()
	return e, nil
}

// WriteCandidateIntent binds the exact committed host sample used to collect
// the artifact. The supplied writer participates in the caller's transaction;
// do not publish a Git ref until that transaction has committed. The sample
// digest covers the copy tree and is not the artifact manifest digest.
func WriteCandidateIntent(e DeliveryEntry, source store.Checkpoint, put func(store.MergeCandidate, int64, int64) error) (DeliveryEntry, error) {
	if put == nil || e.CopyID == "" || e.RuntimeEpoch <= 0 || e.Revision <= 0 || source.Seq <= 0 || source.ObservedAt <= 0 ||
		source.CopyID != e.CopyID || source.RuntimeEpoch != e.RuntimeEpoch || source.CandidateRev != e.Revision ||
		len(source.ManifestDigest) != 64 || !validCommit.MatchString(source.ManifestDigest) || len(source.Paths) == 0 || len(source.Paths) > localrun.ProjectCheckpointLimit ||
		(e.TargetRef != "" && e.State != "branch_intended" || e.TargetRef == "" && e.State != MergeQueued) ||
		e.SourceCheckpointSeq != 0 && e.SourceCheckpointSeq != source.Seq {
		return e, errors.New("candidate does not match its committed source checkpoint")
	}
	if _, err := scopePaths(source.Paths); err != nil {
		return e, err
	}
	candidate := e.MergeCandidate
	candidate.SourceCheckpointSeq = source.Seq
	if err := put(candidate, e.Version, source.Seq); err != nil {
		return e, err
	}
	e.MergeCandidate = candidate
	return e, nil
}

// WriteStoreCandidateIntent binds the report checkpoint using the same
// writer that recorded it. The caller publishes the branch after commit.
func WriteStoreCandidateIntent(w *store.Writer, e DeliveryEntry, source store.Checkpoint) (DeliveryEntry, error) {
	return WriteCandidateIntent(e, source, func(c store.MergeCandidate, version, _ int64) error {
		return w.PutMergeCandidate(c, version)
	})
}

// VerifyGitCandidateArtifact binds the on-disk report and its bytes to the
// immutable Git candidate and the exact final checkpoint's changed paths.
// It does not consult the current agent or the mutable task result projection.
func (s *Service) VerifyGitCandidateArtifact(ctx context.Context, c store.MergeCandidate, r guestwork.Result, checkpointPaths []string) (localrun.Report, error) {
	if c.TargetRef == "" || len(c.ManifestDigest) != 64 || !validCommit.MatchString(c.ManifestDigest) ||
		!validResultMetadata(&r) || r.VerifyExit != 0 || r.Changes <= 0 || r.Changes != len(checkpointPaths) {
		return localrun.Report{}, ErrDeliveryTreeMismatch
	}
	report, err := s.manifest(r)
	if err != nil {
		return localrun.Report{}, err
	}
	body, err := json.Marshal(report)
	if err != nil || digestHex(body) != c.ManifestDigest {
		return localrun.Report{}, errors.Join(ErrDeliveryTreeMismatch, err)
	}
	paths := make([]string, len(report.Changes))
	for i, change := range report.Changes {
		paths[i] = change.Path
	}
	slices.Sort(paths)
	if !slices.Equal(paths, checkpointPaths) {
		return localrun.Report{}, ErrDeliveryTreeMismatch
	}
	root, err := s.resultRoot()
	if err != nil {
		return localrun.Report{}, err
	}
	defer root.Close()
	for i, change := range report.Changes {
		if err := ctx.Err(); err != nil {
			return localrun.Report{}, err
		}
		if change.Operation != "added" {
			if _, err := readArtifact(root, r.Directory, i, change.BeforeFile, change.Before, "before"); err != nil {
				return localrun.Report{}, err
			}
		}
		if change.Operation != "removed" {
			if _, err := readArtifact(root, r.Directory, i, change.AfterFile, change.After, "after"); err != nil {
				return localrun.Report{}, err
			}
		}
	}
	return report, nil
}

// PublishGitCandidate creates the initial branch or CAS-updates only its
// explicitly registered predecessor. The caller supplies the durable intent,
// physical lock and live directory/execution authorization.
func PublishGitCandidate(ctx context.Context, dir string, e DeliveryEntry, previousOID string) error {
	if e.State != "branch_intended" || e.Version <= 0 || !validCandidateBranchRef(e.BranchRef) || !validCommit.MatchString(e.CandidateOID) || e.Revision <= 0 {
		return errors.New("missing durable branch publication intent")
	}
	if e.Revision == 1 {
		if previousOID != "" {
			return errors.New("initial branch must be created, not overwritten")
		}
		previousOID = strings.Repeat("0", len(e.CandidateOID))
	} else if !validCommit.MatchString(previousOID) || len(previousOID) != len(e.CandidateOID) {
		return errors.New("missing predecessor branch OID")
	}
	ref := e.BranchRef
	if _, err := deliveryValue(ctx, dir, "symbolic-ref", "-q", ref); err == nil {
		return errors.New("symbolic branch is unsupported")
	}
	worktrees, err := deliveryGit(ctx, dir, nil, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return err
	}
	for field := range bytes.SplitSeq(worktrees, []byte{0}) {
		if string(field) == "branch "+ref {
			return errors.New("candidate branch is checked out")
		}
	}
	_, err = deliveryGit(ctx, dir, nil, "update-ref", "--no-deref", ref, e.CandidateOID, previousOID)
	return err
}

func ObserveGitCandidate(ctx context.Context, dir string, e DeliveryEntry) bool {
	return checkCandidateBranch(ctx, dir, e) == nil
}

// GitBranchObservation describes the ref now, not whether a crashed process
// executed CAS. In particular, unchanged is never permission to retry it.
type GitBranchObservation struct {
	Outcome, OID, TreeOID string
}

// readDirectDeliveryRef distinguishes a missing ref from a broken ref or a
// command failure. Git versions without --exists fail closed on missing refs.
func readDirectDeliveryRef(ctx context.Context, dir, ref string) (string, error) {
	if _, err := deliveryGit(ctx, dir, nil, "check-ref-format", ref); err != nil {
		return "", err
	}
	if _, err := deliveryValue(ctx, dir, "symbolic-ref", "-q", ref); !gitExitCode(err, 1) {
		return "", errors.Join(ErrDeliveryUncertain, err)
	}
	oid, err := deliveryValue(ctx, dir, "show-ref", "--hash", "--verify", "--", ref)
	if err == nil && validCommit.MatchString(oid) {
		return oid, nil
	}
	if _, existsErr := deliveryGit(ctx, dir, nil, "show-ref", "--exists", ref); gitExitCode(existsErr, 2) {
		return "", nil
	}
	return "", errors.Join(ErrDeliveryUncertain, err)
}

func gitExitCode(err error, code int) bool {
	var exited *exec.ExitError
	return errors.As(err, &exited) && exited.ExitCode() == code
}

// ObserveGitBranchIntent is read-only. The caller supplies the exact persisted
// intent and attested predecessor under the physical repository lock. Check
// artifact evidence and repository identity separately before settling it.
func ObserveGitBranchIntent(ctx context.Context, dir string, intent store.MergeCandidate, previousOID string) (GitBranchObservation, error) {
	uncertain := GitBranchObservation{Outcome: "uncertain"}
	if intent.State != "branch_intended" || intent.Version <= 0 || intent.Revision <= 0 || !validCandidateBranchRef(intent.BranchRef) ||
		!validCommit.MatchString(intent.CandidateOID) || !validCommit.MatchString(intent.SourceTreeOID) ||
		(intent.Revision == 1 && previousOID != "") || (intent.Revision > 1 && (!validCommit.MatchString(previousOID) ||
		len(previousOID) != len(intent.CandidateOID) || previousOID == intent.CandidateOID)) {
		return uncertain, ErrDeliveryUncertain
	}
	oid, err := readDirectDeliveryRef(ctx, dir, intent.BranchRef)
	if err != nil {
		return uncertain, err
	}
	switch oid {
	case intent.CandidateOID:
		if err := verifyDeliveryCommit(ctx, dir, oid, intent.SourceTreeOID, intent.SourceBaseOID); err != nil {
			return uncertain, err
		}
		return GitBranchObservation{Outcome: "applied", OID: oid, TreeOID: intent.SourceTreeOID}, nil
	case previousOID:
		return GitBranchObservation{Outcome: "unchanged", OID: oid}, nil
	default:
		return GitBranchObservation{Outcome: "conflict", OID: oid}, nil
	}
}

// Use the commit object itself, not ancestry traversal (which can be affected
// by shallow boundaries or grafts). A generated candidate has exactly one parent.
func verifyDeliveryCommit(ctx context.Context, dir, oid, tree, parent string) error {
	if !validCommit.MatchString(oid) || !validCommit.MatchString(tree) || !validCommit.MatchString(parent) {
		return ErrDeliveryTreeMismatch
	}
	kind, err := deliveryValue(ctx, dir, "cat-file", "-t", oid)
	if err != nil || kind != "commit" {
		return errors.Join(ErrDeliveryTreeMismatch, err)
	}
	raw, err := deliveryGit(ctx, dir, nil, "cat-file", "commit", oid)
	header := []byte("tree " + tree + "\nparent " + parent + "\n")
	rest, match := bytes.CutPrefix(raw, header)
	if err != nil || !match || bytes.HasPrefix(rest, []byte("parent ")) {
		return errors.Join(ErrDeliveryTreeMismatch, err)
	}
	return nil
}

func reworkRetainedRef(source store.MergeCandidate) string {
	return fmt.Sprintf("refs/sous/retained/%s/%d", digestHex([]byte(source.TaskID)), source.Revision)
}

// preserveReworkGitCandidate is only called from the authorized host gate,
// under the physical Git lock. It never moves the user-visible branch or target.
func preserveReworkGitCandidate(ctx context.Context, dir string, source store.MergeCandidate, targetOID string) error {
	if err := checkReworkGitSource(ctx, dir, source, targetOID); err != nil {
		return err
	}
	ref := reworkRetainedRef(source)
	retained, err := readDirectDeliveryRef(ctx, dir, ref)
	if err != nil || retained != "" && retained != source.CandidateOID {
		return errors.Join(ErrDeliveryUncertain, err)
	}
	op := "create " + ref + " " + source.CandidateOID
	if retained != "" {
		op = "verify " + ref + " " + retained
	}
	return reworkRefTransaction(ctx, dir, "verify "+source.TargetRef+" "+targetOID,
		"verify "+source.BranchRef+" "+source.CandidateOID, op)
}

func checkReworkGitSource(ctx context.Context, dir string, source store.MergeCandidate, targetOID string) error {
	if source.TaskID == "" || source.Revision <= 0 || source.Version <= 0 || !allowedTarget(source.TargetRef) ||
		!validCandidateBranchRef(source.BranchRef) || !validCommit.MatchString(targetOID) {
		return ErrDeliveryUncertain
	}
	if err := verifyDeliveryCommit(ctx, dir, source.CandidateOID, source.SourceTreeOID, source.SourceBaseOID); err != nil {
		return err
	}
	for _, pin := range [][2]string{{source.TargetRef, targetOID}, {source.BranchRef, source.CandidateOID}} {
		got, err := readDirectDeliveryRef(ctx, dir, pin[0])
		if err != nil || got != pin[1] {
			return errors.Join(ErrDeliveryMoved, err)
		}
	}
	return nil
}

// publishReworkGitCandidate requires an existing retention pin. Target and
// retention refs are verified in the same ref transaction as the branch CAS.
func publishReworkGitCandidate(ctx context.Context, dir string, source, next store.MergeCandidate, targetOID string) error {
	if next.State != "branch_intended" || next.Version <= source.Version || next.TaskID != source.TaskID || next.ProjectID != source.ProjectID ||
		next.CopyID != source.CopyID || next.Revision != source.Revision+1 || next.RuntimeEpoch <= source.RuntimeEpoch ||
		next.BranchRef != source.BranchRef || next.TargetRef != source.TargetRef || next.SourceBaseOID != targetOID ||
		next.CandidateOID == source.CandidateOID || next.SourceCheckpointSeq <= source.SourceCheckpointSeq {
		return ErrDeliveryUncertain
	}
	if err := checkReworkGitSource(ctx, dir, source, targetOID); err != nil {
		return err
	}
	if err := verifyDeliveryCommit(ctx, dir, next.CandidateOID, next.SourceTreeOID, next.SourceBaseOID); err != nil {
		return err
	}
	ref := reworkRetainedRef(source)
	retained, err := readDirectDeliveryRef(ctx, dir, ref)
	if err != nil || retained != source.CandidateOID {
		return errors.Join(ErrDeliveryUncertain, err)
	}
	worktrees, err := deliveryGit(ctx, dir, nil, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return err
	}
	for field := range bytes.SplitSeq(worktrees, []byte{0}) {
		if string(field) == "branch "+next.BranchRef {
			return errors.New("candidate branch is checked out")
		}
	}
	return reworkRefTransaction(ctx, dir, "verify "+source.TargetRef+" "+targetOID,
		"verify "+ref+" "+retained, "update "+next.BranchRef+" "+next.CandidateOID+" "+source.CandidateOID)
}

func reworkRefTransaction(ctx context.Context, dir string, commands ...string) error {
	// All fields have been validated as Git ref names or exact hexadecimal IDs.
	// The no-deref option applies to the next command only.
	input := "start\noption no-deref\n" + strings.Join(commands, "\noption no-deref\n") + "\nprepare\ncommit\n"
	_, err := deliveryGit(ctx, dir, []byte(input), "update-ref", "--stdin")
	return err
}

func validCandidateBranchRef(ref string) bool {
	branch, ok := strings.CutPrefix(ref, "refs/heads/")
	return ok && validBranch.MatchString(branch)
}

func checkCandidateBranch(ctx context.Context, dir string, e DeliveryEntry) error {
	if !validCandidateBranchRef(e.BranchRef) || !validCommit.MatchString(e.CandidateOID) {
		return errors.New("invalid candidate branch")
	}
	ref := e.BranchRef
	if _, err := deliveryValue(ctx, dir, "symbolic-ref", "-q", ref); err == nil {
		return errors.New("symbolic candidate branch is unsupported")
	}
	actual, err := deliveryValue(ctx, dir, "rev-parse", "--verify", ref)
	if err != nil || actual != e.CandidateOID {
		return errors.New("candidate branch changed outside Sous; retained for user review")
	}
	return nil
}

func safeCheckoutConfig(ctx context.Context, dir string) error {
	// read-tree can call user-configured clean/smudge filters. Refuse this
	// repository instead of letting a host-side Git command execute them.
	for _, operation := range []string{"MERGE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD", "rebase-merge", "rebase-apply", "sequencer"} {
		where, err := deliveryValue(ctx, dir, "rev-parse", "--path-format=absolute", "--git-path", operation)
		if err != nil {
			return err
		}
		if _, err = os.Lstat(where); !errors.Is(err, os.ErrNotExist) {
			return errors.New("user has an unfinished Git operation")
		}
	}
	out, err := deliveryGit(ctx, dir, nil, "config", "--null", "--name-only", "--list")
	if err != nil {
		return err
	}
	for k := range strings.SplitSeq(strings.ToLower(string(out)), "\x00") {
		if strings.HasPrefix(k, "filter.") || k == "core.worktree" || k == "core.sparsecheckout" || k == "index.sparse" || k == "core.ignorestat" || k == "core.splitindex" || k == "extensions.partialclone" || strings.HasSuffix(k, ".promisor") {
			return errors.New("repository uses an unsupported checkout configuration")
		}
	}
	index, err := deliveryGit(ctx, dir, nil, "ls-files", "-v", "-z")
	if err != nil {
		return err
	}
	for line := range strings.SplitSeq(string(index), "\x00") {
		if line != "" && (len(line) < 3 || line[0] != 'H') {
			return errors.New("unmerged, hidden or sparse paths in user index")
		}
	}
	return nil
}

// deliveryWorktree checks ignored too: an ignored file at an added path
// is still the user's file. Both ends of a rename overlap as appropriate.
func deliveryWorktree(ctx context.Context, dir string, paths []string) error {
	for _, p := range paths {
		if !safeRepoPath(p) {
			return errors.New("unsafe write-back path")
		}
	}
	out, err := deliveryGit(ctx, dir, nil, "status", "--porcelain=v1", "-z", "--untracked-files=all", "--ignored=matching", "--ignore-submodules=none")
	if err != nil {
		return err
	}
	hits := map[string]bool{}
	reason := ""
	overlap := func(p, kind string) {
		p = scopeKey(strings.TrimSuffix(p, "/"))
		for _, dst := range paths {
			k := scopeKey(dst)
			if pathContains(k, p) || pathContains(p, k) {
				hits[dst] = true
				if reason == "" {
					reason = kind
				} else if reason != kind {
					reason = "mixed_local_changes"
				}
			}
		}
	}
	rows := strings.Split(string(out), "\x00")
	for i := 0; i < len(rows); i++ {
		r := rows[i]
		if r == "" {
			continue
		}
		if len(r) < 4 || r[2] != ' ' {
			return errors.New("invalid working tree status")
		}
		kind := "tracked_local_changes"
		if r[:2] == "??" || r[:2] == "!!" {
			kind = "untracked_local_path"
		}
		overlap(r[3:], kind)
		if strings.ContainsAny(r[:2], "RC") {
			i++
			if i >= len(rows) || rows[i] == "" {
				return errors.New("invalid working tree rename")
			}
			overlap(rows[i], kind)
		}
	}
	if len(hits) > 0 {
		blocked := make([]string, 0, len(hits))
		for p := range hits {
			blocked = append(blocked, p)
		}
		slices.Sort(blocked)
		return &DeliveryPathOverlap{Paths: blocked, Reason: reason}
	}
	return nil
}

func verifyGitDeliveryTree(ctx context.Context, dir, oid, expected string) error {
	if !validCommit.MatchString(oid) || !validCommit.MatchString(expected) {
		return ErrDeliveryTreeMismatch
	}
	tree, err := deliveryValue(ctx, dir, "rev-parse", "--verify", oid+"^{tree}")
	if err != nil || tree != expected {
		return errors.Join(ErrDeliveryTreeMismatch, err)
	}
	return nil
}

// ApplyGitDelivery holds Git's target CAS lock across a two-tree index/working
// tree update. Unlike reset or checkout -f, read-tree -m -u preserves unrelated
// local changes and rejects overlapping paths. The caller holds the physical
// queue lock and live authority guard and already persisted the result OID.
// An external editor need not honor either lock; an ambiguous outcome is
// never reset or retried. The queue recovers it as evidence or a user todo.
func ApplyGitDelivery(ctx context.Context, dir string, e DeliveryEntry, p PreparedDelivery) error {
	if p.TargetOID != e.ExpectedTargetOID || p.ResultOID != e.ExpectedResultOID || p.ResultTreeOID != e.CandidateTreeOID || !validCommit.MatchString(p.TargetOID) {
		return ErrDeliveryTreeMismatch
	}
	current, err := exactTarget(ctx, dir, e.TargetRef)
	if err != nil {
		return err
	}
	if current != p.TargetOID {
		return ErrDeliveryMoved
	}
	if err = checkCandidateBranch(ctx, dir, e); err != nil {
		return err
	}
	if err = verifyGitDeliveryTree(ctx, dir, p.ResultOID, p.ResultTreeOID); err != nil {
		return err
	}
	diff, err := exactDeliveryDiff(ctx, dir, p.TargetOID, p.ResultOID)
	if err != nil {
		return err
	}
	paths := pathsOfDiff(diff)
	if !slices.Equal(paths, p.Paths) {
		return ErrDeliveryTreeMismatch
	}
	if err = safeCheckoutConfig(ctx, dir); err != nil {
		return err
	}
	if err = deliveryWorktree(ctx, dir, paths); err != nil {
		return err
	}
	// No -u is issued before the reference transaction has acquired both
	// branch locks; touching the user's tree on a stale OID is forbidden.
	cmd := deliveryGitCommand(ctx, dir, nil, "update-ref", "--stdin", "-m", "merge reviewed Sous delivery")
	in, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err = cmd.Start(); err != nil {
		return err
	}
	defer func() { _ = in.Close(); _ = cmd.Wait() }()
	reader := bufio.NewReader(out)
	send := func(text, ack string) error {
		if _, err := io.WriteString(in, text); err != nil {
			return err
		}
		line, err := reader.ReadString('\n')
		if err != nil || line != ack+": ok\n" {
			return errors.New("Git reference transaction failed: " + ack)
		}
		return nil
	}
	if err = send("start\n", "start"); err != nil {
		return err
	}
	if err = send("option no-deref\nupdate "+e.TargetRef+" "+p.ResultOID+" "+p.TargetOID+"\noption no-deref\nverify "+e.BranchRef+" "+e.CandidateOID+"\nprepare\n", "prepare"); err != nil {
		if target, targetErr := exactTarget(ctx, dir, e.TargetRef); errors.Is(targetErr, ErrDeliveryMoved) || targetErr == nil && target != p.TargetOID {
			return ErrDeliveryMoved
		}
		return err
	}
	if current, err = exactTarget(ctx, dir, e.TargetRef); err != nil || current != p.TargetOID {
		return ErrDeliveryMoved
	}
	if err = safeCheckoutConfig(ctx, dir); err != nil {
		return err
	}
	if err = deliveryWorktree(ctx, dir, paths); err != nil {
		return err
	}
	if _, err = deliveryGit(ctx, dir, nil, "read-tree", "-m", "-u", "--no-sparse-checkout", p.TargetOID, p.ResultOID); err != nil {
		return errors.Join(ErrDeliveryUncertain, err)
	}
	if head, err := deliveryValue(ctx, dir, "symbolic-ref", "--no-recurse", "HEAD"); err != nil || head != e.TargetRef {
		return ErrDeliveryUncertain
	}
	if err = send("commit\n", "commit"); err != nil {
		return errors.Join(ErrDeliveryUncertain, err)
	}
	obs, err := ObserveGitDelivery(ctx, dir, e)
	if err != nil || !obs.Applied {
		return errors.Join(ErrDeliveryUncertain, err)
	}
	return nil
}

// PlainDeliveryPlan is read and sealed outside the final authority guard.
// Backups are host-only and never used to silently restore after a crash.
type PlainDeliveryPlan struct {
	paths    []string
	files    []plainDeliveryFile
	manifest string
}

type plainDeliveryFile struct {
	change        localrun.Change
	before, after []byte
}

func (s *Service) PreparePlainDelivery(r guestwork.Result) (PlainDeliveryPlan, error) {
	rpt, err := s.manifest(r)
	if err != nil || r.VerifyExit != 0 || len(rpt.Changes) == 0 {
		return PlainDeliveryPlan{}, errors.New("plain-folder artifacts are not verified")
	}
	body, err := json.Marshal(rpt)
	if err != nil {
		return PlainDeliveryPlan{}, err
	}
	out := PlainDeliveryPlan{manifest: digestHex(body)}
	root, err := s.resultRoot()
	if err != nil {
		return out, err
	}
	defer root.Close()
	seen := map[string]bool{}
	for i, c := range rpt.Changes {
		if !safeRepoPath(c.Path) || seen[scopeKey(c.Path)] {
			return PlainDeliveryPlan{}, errors.New("unsafe plain-folder result path")
		}
		seen[scopeKey(c.Path)] = true
		if c.Operation != "added" && c.Operation != "modified" && c.Operation != "removed" {
			return PlainDeliveryPlan{}, errors.New("unknown plain-folder operation")
		}
		f := plainDeliveryFile{change: c}
		if c.Operation != "added" {
			f.before, err = readArtifact(root, r.Directory, i, c.BeforeFile, c.Before, "before")
			if err != nil {
				return PlainDeliveryPlan{}, err
			}
		}
		if c.Operation != "removed" {
			f.after, err = readArtifact(root, r.Directory, i, c.AfterFile, c.After, "after")
			if err != nil {
				return PlainDeliveryPlan{}, err
			}
		}
		out.paths = append(out.paths, c.Path)
		out.files = append(out.files, f)
	}
	slices.Sort(out.paths)
	// File-to-directory changes would need a different atomicity contract.
	for _, p := range out.paths {
		for parent := path.Dir(scopeKey(p)); parent != "."; parent = path.Dir(parent) {
			if seen[parent] {
				return PlainDeliveryPlan{}, errors.New("plain result replaces a file with a directory")
			}
		}
	}
	return out, nil
}

func (p PlainDeliveryPlan) ManifestDigest() string { return p.manifest }
func (p PlainDeliveryPlan) Paths() []string        { return slices.Clone(p.paths) }

func (p PlainDeliveryPlan) TextLineCounts() *store.DeliveryLineCounts {
	counts := newDeliveryLineCounter()
	for _, f := range p.files {
		counts.add(f.before, f.after)
	}
	return counts.result()
}

func plainOriginal(root *os.Root, name string) (os.FileInfo, error) {
	for dir := path.Dir(name); dir != "."; dir = path.Dir(dir) {
		st, err := root.Lstat(dir)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil || !st.IsDir() {
			return nil, ErrDeliveryOverlap
		}
	}
	st, err := root.Lstat(name)
	if err == nil && !st.Mode().IsRegular() {
		return nil, ErrDeliveryOverlap
	}
	return st, err
}

func plainHash(root *os.Root, name string, expected string) bool {
	if _, err := plainOriginal(root, name); err != nil {
		return false
	}
	data, err := readRootFile(root, name)
	return err == nil && digestHex(data) == expected
}

func (p PlainDeliveryPlan) checkOriginals(root *os.Root) error {
	var blocked []string
	var collisions, changed bool
	for _, f := range p.files {
		c := f.change
		if c.Operation == "added" {
			if _, err := plainOriginal(root, c.Path); !errors.Is(err, os.ErrNotExist) {
				blocked = append(blocked, c.Path)
				collisions = true
			}
		} else if !plainHash(root, c.Path, c.Before) {
			blocked = append(blocked, c.Path)
			changed = true
		}
	}
	if len(blocked) == 0 {
		return nil
	}
	reason := "original_changed"
	if collisions && changed {
		reason = "mixed_local_changes"
	} else if collisions {
		reason = "local_path_already_exists"
	}
	slices.Sort(blocked)
	return &DeliveryPathOverlap{Paths: blocked, Reason: reason}
}

// ApplyPlainDelivery takes an exclusive physical directory lock and live
// authority from the caller. It writes all backups and the plan marker before
// any original. Unexpected partial writes are never retried or rolled back.
func ApplyPlainDelivery(ctx context.Context, dir, backupDir string, e DeliveryEntry, p PlainDeliveryPlan) error {
	if e.State != MergeApplying || !plainDeliveryTarget(e) || e.Version <= 0 || e.ManifestDigest != p.manifest || len(p.files) == 0 {
		return errors.New("missing plain apply intent")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	if err = p.checkOriginals(root); err != nil {
		return err
	}
	if err = os.Mkdir(backupDir, 0o700); err != nil {
		return err
	}
	backup, err := os.OpenRoot(backupDir)
	if err != nil {
		return err
	}
	defer backup.Close()
	for _, f := range p.files {
		if f.change.Operation != "added" {
			if err = placePlainFile(backup, "files/"+f.change.Path, f.before, true); err != nil {
				return err
			}
			file, err := backup.Open("files/" + f.change.Path)
			if err != nil {
				return err
			}
			if err = errors.Join(file.Sync(), file.Close()); err != nil {
				return err
			}
		}
	}
	plan, err := backup.OpenFile(".sous-intent", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = io.WriteString(plan, fmt.Sprintf("%d\n%s\n", e.Version, p.manifest))
	if err = errors.Join(err, plan.Sync(), plan.Close()); err != nil {
		return err
	}
	if err = p.checkOriginals(root); err != nil {
		return err
	}
	for _, f := range p.files {
		if err = ctx.Err(); err != nil {
			return fmt.Errorf("%w: %v", ErrDeliveryUncertain, err)
		}
		c := f.change
		if c.Operation != "added" && !plainHash(root, c.Path, c.Before) {
			return ErrDeliveryUncertain
		}
		if c.Operation == "removed" {
			err = root.Remove(c.Path)
		} else {
			err = placePlainFile(root, c.Path, f.after, c.Operation == "added")
		}
		if err != nil {
			return fmt.Errorf("%w: %v", ErrDeliveryUncertain, err)
		}
	}
	mark, err := backup.OpenFile(".sous-applied", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrDeliveryUncertain, err)
	}
	_, err = io.WriteString(mark, fmt.Sprintf("%d\n%s\n", e.Version, p.manifest))
	return errors.Join(err, mark.Sync(), mark.Close())
}

// A unique temp file avoids truncating a preexisting user's .sous-tmp.
// Link publishes additions create-only, including when an editor wrote the
// same path while the queue was staging the bytes.
func placePlainFile(root *os.Root, name string, data []byte, addOnly bool) error {
	if parent := path.Dir(name); parent != "." {
		if err := root.MkdirAll(parent, 0o755); err != nil {
			return err
		}
	}
	st, err := plainOriginal(root, name)
	var mode os.FileMode = 0o644
	if addOnly {
		if !errors.Is(err, os.ErrNotExist) {
			return ErrDeliveryOverlap
		}
	} else if err != nil {
		return err
	} else {
		mode = st.Mode().Perm()
	}
	f, err := os.CreateTemp(root.Name(), ".sous-delivery-")
	if err != nil {
		return err
	}
	base := filepath.Base(f.Name())
	defer root.Remove(base)
	_, err = f.Write(data)
	if err = errors.Join(err, f.Chmod(mode), f.Sync(), f.Close()); err != nil {
		return err
	}
	if addOnly {
		return root.Link(base, name)
	}
	return root.Rename(base, name)
}

func ObservePlainDelivery(dir, backupDir string, e DeliveryEntry, p PlainDeliveryPlan) (DeliveryObservation, error) {
	if !plainDeliveryTarget(e) || e.ManifestDigest != p.manifest || len(p.files) == 0 {
		return DeliveryObservation{}, ErrDeliveryUncertain
	}
	obs := DeliveryObservation{Paths: p.Paths()}
	mark, err := os.ReadFile(filepath.Join(backupDir, ".sous-applied"))
	if err != nil || string(mark) != fmt.Sprintf("%d\n%s\n", e.Version, p.manifest) {
		return obs, ErrDeliveryUncertain
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return obs, err
	}
	defer root.Close()
	backup, err := os.OpenRoot(backupDir)
	if err != nil {
		return obs, err
	}
	defer backup.Close()
	for _, f := range p.files {
		c := f.change
		if c.Operation != "added" && !plainHash(backup, "files/"+c.Path, c.Before) {
			return obs, ErrDeliveryUncertain
		}
		if c.Operation == "removed" {
			if _, err := plainOriginal(root, c.Path); !errors.Is(err, os.ErrNotExist) {
				return obs, ErrDeliveryUncertain
			}
		} else if !plainHash(root, c.Path, c.After) {
			return obs, ErrDeliveryUncertain
		}
	}
	obs.Applied = true
	return obs, nil
}

func ObserveGitDelivery(ctx context.Context, dir string, e DeliveryEntry) (DeliveryObservation, error) {
	if !validCommit.MatchString(e.ExpectedTargetOID) || !validCommit.MatchString(e.ExpectedResultOID) || !validCommit.MatchString(e.CandidateTreeOID) {
		return DeliveryObservation{}, ErrDeliveryUncertain
	}
	if tree, err := deliveryValue(ctx, dir, "rev-parse", "--verify", e.ExpectedResultOID+"^{tree}"); err != nil || tree != e.CandidateTreeOID {
		return DeliveryObservation{}, ErrDeliveryUncertain
	}
	changes, err := exactDeliveryDiff(ctx, dir, e.ExpectedTargetOID, e.ExpectedResultOID)
	if err != nil {
		return DeliveryObservation{}, err
	}
	obs := DeliveryObservation{Paths: pathsOfDiff(changes)}
	current, err := exactTarget(ctx, dir, e.TargetRef)
	if err != nil || current != e.ExpectedResultOID {
		return obs, err
	}
	if err = safeCheckoutConfig(ctx, dir); err != nil {
		return obs, err
	}
	if err = deliveryWorktree(ctx, dir, obs.Paths); err != nil {
		return obs, err
	}
	obs.Applied = true
	return obs, nil
}
