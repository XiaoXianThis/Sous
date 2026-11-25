package autowork

// Delivery (decision D1): a finished task becomes a branch sous/<slug>-<id>
// in the user's repository, built on the host from the reviewed result
// files with a private index. The user's working tree, index and current
// branch are never touched; merging is a separate, explicit step. Folders
// that are not git repositories get "apply with backup" instead.

import (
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

var validBranch = regexp.MustCompile(`^sous/[a-z0-9][a-z0-9-]{0,40}$`)

// safeRepoPath accepts a project-relative path that git may store.
func safeRepoPath(p string) bool {
	if p == "" || !localrun.PortablePath(p) || path.Clean(p) != p || strings.HasPrefix(p, "/") {
		return false
	}
	for _, part := range strings.Split(p, "/") {
		l := strings.ToLower(strings.TrimRight(part, ". "))
		if l == ".git" || l == ".gitmodules" || part == ".." {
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
	Branch, Base, Delivery string
	Result                 guestwork.Result
}

func (s *Service) deliveryRow(ctx context.Context, id string) (d deliveryRow, err error) {
	j, err := s.job(ctx, id)
	if err != nil {
		return d, err
	}
	d.job = j
	var raw []byte
	err = s.log.Store.DB().QueryRowContext(ctx, `SELECT branch,base,delivery,result FROM auto_work WHERE id=?`, id).Scan(&d.Branch, &d.Base, &d.Delivery, &raw)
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
