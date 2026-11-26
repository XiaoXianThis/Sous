package autowork

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/eventlog"
	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/localrun"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

type fixture struct {
	t    *testing.T
	st   *store.Store
	s    *Service
	home string
	dir  string
}

var fixtureSchema struct {
	once sync.Once
	data []byte
	err  error
}

func snapshotFixtureSchema(path string) ([]byte, error) {
	st, err := store.Open(":memory:")
	if err != nil {
		return nil, err
	}
	defer st.Close()
	if err := st.Backup(context.Background(), path); err != nil {
		return nil, err
	}
	return os.ReadFile(path)
}

func openFixtureStore(t *testing.T) *store.Store {
	t.Helper()
	dir := t.TempDir()
	// Schema migrations are tested in store. Replaying them for every case is
	// especially expensive under -race; each case still gets a private database.
	fixtureSchema.once.Do(func() {
		fixtureSchema.data, fixtureSchema.err = snapshotFixtureSchema(filepath.Join(dir, "schema.db"))
	})
	if fixtureSchema.err != nil {
		t.Fatal(fixtureSchema.err)
	}
	path := filepath.Join(dir, "fixture.db")
	if err := os.WriteFile(path, fixtureSchema.data, 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	st.DB().SetMaxOpenConns(1)
	t.Cleanup(func() { st.Close() })
	return st
}

func newFixture(t *testing.T, gitRepo bool) *fixture {
	t.Helper()
	st := openFixtureStore(t)
	home := t.TempDir()
	for _, n := range []string{"msb", "libkrunfw.dylib", "image.tar"} {
		os.MkdirAll(filepath.Join(home, "auto-runtime"), 0o700)
		os.WriteFile(filepath.Join(home, "auto-runtime", n), nil, 0o600)
	}
	log := eventlog.New(st, event.NewBus())
	s := New(log, Config{Home: home})
	s.Identity = func() string { return "model" }
	s.Model = func() (Model, bool) { return Model{Identity: "model", ID: "m", Provider: nil}, true }
	dir := t.TempDir()
	if gitRepo {
		gitT(t, dir, "init", "-q", "-b", "main")
		os.WriteFile(filepath.Join(dir, "a.txt"), []byte("broken\n"), 0o644)
		os.WriteFile(filepath.Join(dir, "keep.txt"), []byte("keep\n"), 0o644)
		gitT(t, dir, "add", ".")
		gitT(t, dir, "commit", "-qm", "init")
	} else {
		os.WriteFile(filepath.Join(dir, "a.txt"), []byte("broken\n"), 0o644)
	}
	_, err := log.Write(context.Background(), func(w *store.Writer) error {
		for _, q := range []string{
			`INSERT INTO projects(id,name,created_at,updated_at) VALUES('proj','Fixture',1,1)`,
			`INSERT INTO projects(id,name,created_at,updated_at) VALUES('other','Other',1,1)`,
			`INSERT INTO threads(id,title,kind,created_at,updated_at) VALUES('main','main','main',1,1)`,
		} {
			if _, err := w.Tx().Exec(q); err != nil {
				return err
			}
		}
		_, err := w.Tx().Exec(`INSERT INTO auto_work_grants(project_id,directory,identity,model,epoch,since_seq) VALUES('proj',?,'id','old-model','epoch',0)`, dir)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return &fixture{t: t, st: st, s: s, home: home, dir: dir}
}

func gitT(t *testing.T, dir string, args ...string) string {
	t.Helper()
	c := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@t"}, args...)...)
	c.Dir = dir
	out, err := c.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
	return string(out)
}

// fakeResult writes a result directory as the sandbox would: a.txt fixed.
func (f *fixture) fakeResult(files map[string][2]string) *guestwork.Result {
	root, err := f.s.resultRoot()
	if err != nil {
		f.t.Fatal(err)
	}
	defer root.Close()
	name := "sous-result-" + strings.ToLower(fmt.Sprintf("%012d", time.Now().UnixNano()%1e12))
	name = "sous-result-" + strings.Map(func(r rune) rune { return 'a' + (r-'0')%8 }, name[len("sous-result-"):])
	root.Mkdir(name, 0o700)
	rep := localrun.Report{Version: 1, RunID: "x", Changes: []localrun.Change{}}
	i := 0
	for p, ba := range files {
		i++
		c := localrun.Change{Path: p, Operation: "modified"}
		if ba[0] == "" {
			c.Operation = "added"
		} else {
			c.Before, c.BeforeFile = digestHex([]byte(ba[0])), fmt.Sprintf("change-%04d-before", i)
			root.WriteFile(name+"/"+c.BeforeFile, []byte(ba[0]), 0o600)
		}
		if ba[1] == "" {
			c.Operation = "removed"
		} else {
			c.After, c.AfterFile = digestHex([]byte(ba[1])), fmt.Sprintf("change-%04d-after", i)
			root.WriteFile(name+"/"+c.AfterFile, []byte(ba[1]), 0o600)
		}
		rep.Changes = append(rep.Changes, c)
	}
	b, _ := json.Marshal(rep)
	root.WriteFile(name+"/manifest.json", b, 0o600)
	return &guestwork.Result{Summary: "fixed it", Directory: name, Changes: len(rep.Changes)}
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatal("condition not reached")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// grant authorizes another fixture project on its own directory.
func (f *fixture) grant(project string) {
	f.t.Helper()
	if _, err := f.st.DB().Exec(`INSERT INTO auto_work_grants(project_id,directory,identity,model,epoch,since_seq) VALUES(?,?,'id','old-model','epoch',0)`, project, f.t.TempDir()); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) req(seq int64, idx int, title string) Request {
	return Request{ThreadID: "main", ProjectID: "proj", SourceSeq: seq, Index: idx, Title: title, Goal: "fix " + title}
}

func (f *fixture) waitState(id, want string) TaskView {
	f.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		v, err := f.s.Get(context.Background(), id)
		if err == nil && v.State == want {
			return v
		}
		time.Sleep(20 * time.Millisecond)
	}
	v, _ := f.s.Get(context.Background(), id)
	f.t.Fatalf("task %s: state %q, want %q", id, v.State, want)
	return v
}

func TestExecuteDedupsAndChecksProjects(t *testing.T) {
	f := newFixture(t, false)
	ctx := context.Background()
	a, err := f.s.Execute(ctx, f.req(5, 0, "one"))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := f.s.Execute(ctx, f.req(5, 0, "one again"))
	c, _ := f.s.Execute(ctx, f.req(5, 1, "two"))
	if a.ID != b.ID || a.ID == c.ID || a.Helper != guestwork.HelperCodex || a.State != StateQueued {
		t.Fatalf("dedup: %+v %+v %+v", a, b, c)
	}
	r := f.req(6, 0, "x")
	r.ProjectID = "other"
	if _, err := f.s.Execute(ctx, r); err == nil {
		t.Fatal("unauthorized project accepted")
	}
	// Changing the model no longer revokes the grant.
	f.s.Identity = func() string { return "new-model" }
	if _, err := f.s.Execute(ctx, f.req(7, 0, "after model change")); err != nil {
		t.Fatal(err)
	}
	if g, _ := f.s.Granted(ctx); len(g) != 1 || g[0] != "proj" {
		t.Fatal(g)
	}
}

func TestPoolRunsInParallelAndWakesTheLead(t *testing.T) {
	f := newFixture(t, false)
	var live, peak atomic.Int32
	release := make(chan struct{})
	f.s.Slots = 2
	f.s.runner = func(ctx context.Context, j job, g grant, m Model) (*guestwork.Result, error) {
		n := live.Add(1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		<-release
		live.Add(-1)
		return &guestwork.Result{Summary: "done", Directory: "", Changes: 0}, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); f.s.Run(ctx) }()
	f.grant("other")
	a, _ := f.s.Execute(ctx, f.req(1, 0, "a"))
	rb := f.req(1, 1, "b")
	rb.ProjectID = "other"
	b, _ := f.s.Execute(ctx, rb)
	c, _ := f.s.Execute(ctx, f.req(1, 2, "c"))
	f.waitState(a.ID, StateRunning)
	f.waitState(b.ID, StateRunning)
	waitFor(t, func() bool { return live.Load() == 2 })
	time.Sleep(100 * time.Millisecond)
	if v, _ := f.s.Get(ctx, c.ID); v.State != StateQueued {
		t.Fatalf("third task must wait for a slot: %s", v.State)
	}
	close(release)
	for _, id := range []string{a.ID, b.ID, c.ID} {
		f.waitState(id, StateDone)
	}
	if peak.Load() != 2 {
		t.Fatalf("peak concurrency %d", peak.Load())
	}
	var triggers int
	f.st.DB().QueryRow(`SELECT COUNT(*) FROM events WHERE type=? AND task_id=?`, event.TriggerFired, a.ID).Scan(&triggers)
	if triggers != 1 {
		t.Fatalf("lead wake-ups for one task: %d", triggers)
	}
	cancel()
	wg.Wait()
}

// Tasks of one project share one work copy, so they run one at a time
// even when slots are free.
func TestOneProjectRunsOneTaskAtATime(t *testing.T) {
	f := newFixture(t, false)
	var live, peak atomic.Int32
	release := make(chan struct{})
	f.s.Slots = 3
	f.s.runner = func(ctx context.Context, j job, g grant, m Model) (*guestwork.Result, error) {
		n := live.Add(1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		defer live.Add(-1)
		select {
		case <-release:
			return &guestwork.Result{Summary: "done"}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); f.s.Run(ctx) }()
	defer func() { cancel(); wg.Wait() }()
	a, err := f.s.Execute(ctx, f.req(1, 0, "a"))
	if err != nil {
		t.Fatal(err)
	}
	f.waitState(a.ID, StateRunning)
	waitFor(t, func() bool { return live.Load() == 1 })
	b, err := f.s.Execute(ctx, f.req(1, 1, "b"))
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(150 * time.Millisecond)
	if v, _ := f.s.Get(ctx, b.ID); v.State != StateQueued {
		t.Fatalf("second task of the same project must wait: %s", v.State)
	}
	close(release)
	f.waitState(a.ID, StateDone)
	f.waitState(b.ID, StateDone)
	if peak.Load() != 1 {
		t.Fatalf("peak concurrency in one project %d", peak.Load())
	}
}

func TestCancelledTaskKeepsProjectUntilRunnerExits(t *testing.T) {
	f := newFixture(t, false)
	f.grant("other")
	f.s.Slots = 3
	ctx, cancel := context.WithCancel(context.Background())
	started, stopping, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	f.s.runner = func(run context.Context, j job, _ grant, _ Model) (*guestwork.Result, error) {
		if j.Title == "first" {
			close(started)
			<-run.Done()
			close(stopping)
			select {
			case <-release:
			case <-ctx.Done():
			}
			return nil, run.Err()
		}
		return &guestwork.Result{Summary: "done"}, nil
	}
	done := make(chan struct{})
	go func() { defer close(done); f.s.Run(ctx) }()
	defer func() { cancel(); <-done }()
	wait := func(ch <-chan struct{}, why string) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(10 * time.Second):
			t.Fatal(why)
		}
	}
	submit := func(index int, title, project string) TaskView {
		t.Helper()
		r := f.req(1, index, title)
		r.ProjectID = project
		v, err := f.s.Execute(ctx, r)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}

	a := submit(0, "first", "proj")
	wait(started, "first runner did not start")
	b := submit(1, "next", "proj")
	if err := f.s.Cancel(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	wait(stopping, "first runner did not receive cancellation")
	f.waitState(a.ID, StateCancelled)

	// A later task in a different project proves that the scheduler has
	// checked the queue while the cancelled runner was still shutting down.
	other := submit(2, "elsewhere", "other")
	f.waitState(other.ID, StateDone)
	if v, err := f.s.Get(ctx, b.ID); err != nil || v.State != StateQueued {
		t.Fatalf("next task must wait for the cancelled runner to exit: %s (%v)", v.State, err)
	}
	close(release)
	f.waitState(b.ID, StateDone)
}

func TestDependenciesAndConfirmation(t *testing.T) {
	f := newFixture(t, false)
	var order []string
	var mu sync.Mutex
	f.s.runner = func(ctx context.Context, j job, g grant, m Model) (*guestwork.Result, error) {
		mu.Lock()
		order = append(order, j.Title)
		mu.Unlock()
		if j.Title == "bad" {
			return nil, fmt.Errorf("boom")
		}
		return &guestwork.Result{Summary: "ok"}, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go f.s.Run(ctx)
	ext := f.req(1, 0, "outside")
	ext.External = true
	e, _ := f.s.Execute(ctx, ext)
	dev, _ := f.s.Execute(ctx, f.req(2, 0, "dev"))
	rv := f.req(2, 1, "review")
	rv.DependsOn = []string{dev.ID}
	review, err := f.s.Execute(ctx, rv)
	if err != nil || review.State != StateWaitingDeps || e.State != StateAwaitingConfirm {
		t.Fatalf("%v %+v %+v", err, review, e)
	}
	f.waitState(dev.ID, StateDone)
	f.waitState(review.ID, StateDone)
	bad, _ := f.s.Execute(ctx, f.req(3, 0, "bad"))
	after := f.req(3, 1, "after-bad")
	after.DependsOn = []string{bad.ID}
	ab, _ := f.s.Execute(ctx, after)
	f.waitState(bad.ID, StateFailed)
	f.waitState(ab.ID, StateBlocked)
	time.Sleep(100 * time.Millisecond)
	if v, _ := f.s.Get(ctx, e.ID); v.State != StateAwaitingConfirm {
		t.Fatal("outside task started without confirmation")
	}
	if err := f.s.Confirm(ctx, e.ID); err != nil {
		t.Fatal(err)
	}
	f.waitState(e.ID, StateDone)
	mu.Lock()
	defer mu.Unlock()
	if strings.Join(order, ",") != "dev,review,bad,outside" {
		t.Fatalf("order %v", order)
	}
}

func TestDeliverBranchLeavesTheWorkTreeAlone(t *testing.T) {
	f := newFixture(t, true)
	ctx := context.Background()
	os.WriteFile(filepath.Join(f.dir, "keep.txt"), []byte("user edit in progress\n"), 0o644)
	statusBefore := gitT(t, f.dir, "status", "--porcelain")
	headBefore := gitT(t, f.dir, "rev-parse", "HEAD")
	res := f.fakeResult(map[string][2]string{"a.txt": {"broken\n", "fixed\n"}, "new/b.txt": {"", "hello\n"}})
	f.s.runner = func(context.Context, job, grant, Model) (*guestwork.Result, error) { return res, nil }
	run, cancel := context.WithCancel(ctx)
	defer cancel()
	go f.s.Run(run)
	v, _ := f.s.Execute(ctx, f.req(1, 0, "Fix the login test"))
	v = f.waitState(v.ID, StateDone)
	if !strings.HasPrefix(v.Branch, "sous/fix-the-login-test-") {
		t.Fatalf("branch %q (%s)", v.Branch, v.Summary)
	}
	if gitT(t, f.dir, "status", "--porcelain") != statusBefore || gitT(t, f.dir, "rev-parse", "HEAD") != headBefore {
		t.Fatal("delivery touched the work tree, index or HEAD")
	}
	if got := gitT(t, f.dir, "show", v.Branch+":a.txt"); got != "fixed\n" {
		t.Fatalf("branch content %q", got)
	}
	if got := gitT(t, f.dir, "show", v.Branch+":new/b.txt"); got != "hello\n" {
		t.Fatalf("branch content %q", got)
	}
	// Dirty tree: merge refuses.
	if err := f.s.Merge(ctx, v.ID); err == nil {
		t.Fatal("merged into a dirty tree")
	}
	gitT(t, f.dir, "checkout", "-q", "--", "keep.txt")
	if err := f.s.Merge(ctx, v.ID); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(f.dir, "a.txt")); string(b) != "fixed\n" {
		t.Fatalf("after merge %q", b)
	}
	f.waitState(v.ID, StateMerged)
}

func TestMergeConflictAborts(t *testing.T) {
	f := newFixture(t, true)
	ctx := context.Background()
	res := f.fakeResult(map[string][2]string{"a.txt": {"broken\n", "fixed\n"}})
	f.s.runner = func(context.Context, job, grant, Model) (*guestwork.Result, error) { return res, nil }
	run, cancel := context.WithCancel(ctx)
	defer cancel()
	go f.s.Run(run)
	v, _ := f.s.Execute(ctx, f.req(1, 0, "conflict"))
	v = f.waitState(v.ID, StateDone)
	os.WriteFile(filepath.Join(f.dir, "a.txt"), []byte("someone else\n"), 0o644)
	gitT(t, f.dir, "commit", "-qam", "other change")
	head := gitT(t, f.dir, "rev-parse", "HEAD")
	if err := f.s.Merge(ctx, v.ID); err != ErrConflict {
		t.Fatalf("want conflict, got %v", err)
	}
	if gitT(t, f.dir, "rev-parse", "HEAD") != head || gitT(t, f.dir, "status", "--porcelain") != "" {
		t.Fatal("conflicting merge left changes")
	}
	if err := f.s.Discard(ctx, v.ID); err != nil {
		t.Fatal(err)
	}
	if out, _ := exec.Command("git", "-C", f.dir, "branch", "--list", v.Branch).Output(); len(out) != 0 {
		t.Fatal("branch not deleted")
	}
}

func TestApplyToPlainFolderWithBackupAndUndo(t *testing.T) {
	f := newFixture(t, false)
	ctx := context.Background()
	res := f.fakeResult(map[string][2]string{"a.txt": {"broken\n", "fixed\n"}, "b.txt": {"", "new\n"}})
	f.s.runner = func(context.Context, job, grant, Model) (*guestwork.Result, error) { return res, nil }
	run, cancel := context.WithCancel(ctx)
	defer cancel()
	go f.s.Run(run)
	v, _ := f.s.Execute(ctx, f.req(1, 0, "plain"))
	v = f.waitState(v.ID, StateDone)
	if v.Branch != "" {
		t.Fatal("branch for a plain folder")
	}
	if err := f.s.Merge(ctx, v.ID); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(f.dir, "a.txt")); string(b) != "fixed\n" {
		t.Fatalf("%q", b)
	}
	if err := f.s.Undo(ctx, v.ID); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(f.dir, "a.txt")); string(b) != "broken\n" {
		t.Fatalf("undo %q", b)
	}
	if _, err := os.Stat(filepath.Join(f.dir, "b.txt")); err == nil {
		t.Fatal("added file not removed by undo")
	}
	// A file changed after the helper copied it is never overwritten.
	f.waitState(v.ID, StateDone)
	os.WriteFile(filepath.Join(f.dir, "a.txt"), []byte("user\n"), 0o644)
	if err := f.s.Merge(ctx, v.ID); err == nil {
		t.Fatal("overwrote a changed file")
	}
}

func TestUnsafeResultPathsAreRejected(t *testing.T) {
	for _, p := range []string{".git/config", "../x", "a/../../b", ".GIT/hooks/pre-commit", ".gitmodules", "/etc/passwd", ""} {
		if safeRepoPath(p) {
			t.Fatalf("accepted %q", p)
		}
	}
	if !safeRepoPath("src/main.go") || !safeRepoPath(".github/workflows/ci.yml") {
		t.Fatal("rejected a normal path")
	}
	if b := branchName("修复 登录!!", "01ABCDEF"); b != "sous/task-abcdef" {
		t.Fatal(b)
	}
}
