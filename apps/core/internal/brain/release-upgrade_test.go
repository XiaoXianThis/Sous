package brain_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/brain"
	"github.com/XiaoXianThis/Sous/apps/core/internal/config"
	"github.com/XiaoXianThis/Sous/apps/core/internal/hub"
	"github.com/XiaoXianThis/Sous/apps/core/internal/node"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
	"github.com/XiaoXianThis/Sous/apps/core/internal/trust"
	"github.com/XiaoXianThis/Sous/apps/core/internal/tunnel/tunneltest"
)

type releaseProcess struct {
	t       *testing.T
	cmd     *exec.Cmd
	done    chan struct{}
	waitErr error
	log     string
}

// Both real command binaries run with new homes, no user credentials, a
// loopback Relay and no requests to install services or check for updates.
func startRelease(t *testing.T, exe, home, revision string) *releaseProcess {
	t.Helper()
	private := t.TempDir()
	logPath := filepath.Join(private, "daemon.log")
	f, err := os.OpenFile(logPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "daemon", "--home", home)
	cmd.Dir = private
	cmd.Env = []string{"HOME=" + private, "XDG_CONFIG_HOME=" + private, "XDG_CACHE_HOME=" + private, "SOUS_HOME=" + home, "TMPDIR=" + os.TempDir(), "PATH=" + os.Getenv("PATH"), "SOUS_UPDATE_API=http://127.0.0.1:1"}
	cmd.Stdout, cmd.Stderr = f, f
	if err := cmd.Start(); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	_ = f.Close()
	p := &releaseProcess{t: t, cmd: cmd, done: make(chan struct{}), log: logPath}
	go func() { p.waitErr = cmd.Wait(); close(p.done) }()
	t.Cleanup(func() {
		if t.Failed() {
			p.logLast(revision)
		}
		p.stop(false)
	})
	return p
}

func (p *releaseProcess) logLast(label string) {
	b, _ := os.ReadFile(p.log)
	if len(b) > 2800 {
		b = b[len(b)-2800:]
	}
	p.t.Logf("%s daemon log tail:\n%s", label, b)
}

func (p *releaseProcess) stop(strict bool) {
	p.t.Helper()
	select {
	case <-p.done:
	default:
		_ = p.cmd.Process.Signal(os.Interrupt)
		select {
		case <-p.done:
		case <-time.After(22 * time.Second):
			_ = p.cmd.Process.Kill()
			<-p.done
			if strict {
				p.t.Fatal("synthetic daemon did not stop gracefully")
			}
		}
	}
	if strict && p.waitErr != nil {
		p.t.Fatal("daemon exited:", p.waitErr)
	}
}

func pairRelease(t *testing.T, w *tunneltest.World, root, name string, priority int) node.Config {
	t.Helper()
	code, wait := w.PairPage(priority)
	pairErr := make(chan error, 1)
	go func() { _, err := wait(); pairErr <- err }()
	cfg, err := node.PairRelay(context.Background(), root, w.URL, code, name, node.PairOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := <-pairErr; err != nil {
		t.Fatal(err)
	}
	disabled := false
	cfg.AutoFetch, cfg.RemoteAdmin, cfg.RemoteShell, cfg.AllowOpen = &disabled, &disabled, &disabled, &disabled
	cfg.ApprovalInspectDisabled = true
	if err := node.SaveConfig(root, cfg); err != nil {
		t.Fatal(err)
	}
	return cfg
}

func awaitUpgrade(t *testing.T, label string, process *releaseProcess, fn func() bool) {
	t.Helper()
	end := time.Now().Add(20 * time.Second)
	for time.Now().Before(end) {
		select {
		case <-process.done:
			process.logLast(label)
			t.Fatalf("daemon stopped before %s: %v", label, process.waitErr)
		default:
		}
		if fn() {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	process.logLast(label)
	t.Fatal("timed out before", label)
}

func shortRPC(p *page, holder, method, path string, body, out any) error {
	ctx, cancel := context.WithTimeout(context.Background(), 900*time.Millisecond)
	defer cancel()
	return p.rpc.JSON(ctx, trust.NodeAddr(holder), method, path, body, out)
}

func schemaVersion(t *testing.T, path string) int {
	t.Helper()
	d, err := sql.Open("sqlite", path+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	var v int
	if err := d.QueryRow(`SELECT version FROM schema_version`).Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

func TestPairedReleaseUpgrade(t *testing.T) {
	baseline, candidate := os.Getenv("SOUS_UPGRADE_BASELINE_BIN"), os.Getenv("SOUS_UPGRADE_CANDIDATE_BIN")
	if baseline == "" || candidate == "" {
		t.Skip("use the release-upgrade integration runner to build the tagged and working-tree daemons")
	}
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("requires POSIX daemon shutdown")
	}
	if !filepath.IsAbs(baseline) || !filepath.IsAbs(candidate) || baseline == candidate {
		t.Fatal("provide separate absolute daemon paths")
	}
	w := tunneltest.NewWorld(t)
	brainRoot, workerRoot := t.TempDir(), t.TempDir()
	leader := pairRelease(t, w, brainRoot, "upgrade brain", 0)
	executor := pairRelease(t, w, workerRoot, "released worker", -1)
	w.PutDomain()
	w.PutScopes(trust.Scopes{Default: trust.Scope{MaxMode: "auto"}})
	cfg := []byte("web:\n  disabled: true\nmcp:\n  disabled: true\nproviders:\n  - name: fixture\n    kind: mock\nroles:\n  supervisor: fixture/echo\n")
	if err := os.WriteFile(filepath.Join(brainRoot, "brain.yaml"), cfg, 0o600); err != nil {
		t.Fatal(err)
	}
	testBinary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	promptLog := filepath.Join(workerRoot, "acp-prompts.txt")
	executor.CustomAgents = []node.CustomAgent{{Name: "upgrade-fixture", Title: "Synthetic ACP fixture", Command: []string{testBinary, "-test.run=^$"}}}
	executor.AgentEnv = map[string]map[string]string{"upgrade-fixture": {"SOUS_FAKE_ACP_AGENT": "1", "FAKE_ACP_MODE": "write", "FAKE_ACP_PROMPTS": promptLog}}
	executor.SousMCP = []string{"off"}
	if err := node.SaveConfig(workerRoot, executor); err != nil {
		t.Fatal(err)
	}
	old := startRelease(t, baseline, brainRoot, "baseline brain")
	oldNode := startRelease(t, baseline, workerRoot, "baseline executor")
	p := newPage(t, w)
	verifyReady := func(child *releaseProcess) {
		awaitUpgrade(t, "paired session and old execution machine available", child, func() bool {
			var me struct {
				LoggedIn bool `json:"logged_in"`
			}
			if shortRPC(p, leader.NodeID, "GET", "/api/v1/me", nil, &me) != nil || !me.LoggedIn {
				return false
			}
			var nodes struct {
				Nodes []struct {
					ID     string `json:"id"`
					Online bool   `json:"online"`
				} `json:"nodes"`
			}
			if shortRPC(p, leader.NodeID, "GET", "/api/v1/nodes", nil, &nodes) != nil {
				return false
			}
			for _, n := range nodes.Nodes {
				if n.ID == executor.NodeID && n.Online {
					return true
				}
			}
			return false
		})
	}
	verifyReady(old)
	const marker = "release-upgrade-synthetic-history"
	var threads struct {
		Threads []store.Thread `json:"threads"`
	}
	p.mustCall("GET", "/api/v1/threads", nil, &threads)
	main := ""
	for _, th := range threads.Threads {
		if th.Kind == "main" {
			main = th.ID
		}
	}
	if main == "" {
		t.Fatal("released main thread missing")
	}
	var message struct {
		MessageID string `json:"message_id"`
	}
	p.mustCall("POST", "/api/v1/threads/"+main+"/messages", map[string]string{"content": marker}, &message)
	if message.MessageID == "" {
		t.Fatal("release did not return stable message ID")
	}
	var project store.Project
	p.mustCall("POST", "/api/v1/projects", map[string]string{"name": "Synthetic release project"}, &project)
	var task store.Task
	p.mustCall("POST", "/api/v1/tasks", map[string]any{"title": "baseline upgrade task", "detail": "original synthetic task details", "project_id": project.ID, "kind": "general"}, &task)
	var memory struct {
		ID      string `json:"id"`
		Content string `json:"content"`
	}
	p.mustCall("POST", "/api/v1/memories", map[string]string{"kind": "profile", "content": "Synthetic upgrade memory"}, &memory)
	if project.ID == "" || task.ID == "" || memory.ID == "" {
		t.Fatal("released workbench did not create fixture IDs")
	}
	var run runView
	p.mustCall("POST", "/api/v1/runs", map[string]string{"node_id": executor.NodeID, "agent": "upgrade-fixture", "prompt": "Await review of this synthetic change", "thread_id": main}, &run)
	if run.ID == "" {
		t.Fatal("released Hub did not start the test Run")
	}
	approvals := func() ([]store.Approval, error) {
		var out struct {
			Approvals []store.Approval `json:"approvals"`
		}
		err := shortRPC(p, leader.NodeID, "GET", "/api/v1/approvals?run_id="+run.ID, nil, &out)
		return out.Approvals, err
	}
	var pending store.Approval
	awaitUpgrade(t, "release recorded a pending approval for an active Run", old, func() bool {
		as, err := approvals()
		if err == nil {
			for _, a := range as {
				if a.RunID == run.ID && a.Status == "pending" {
					pending = a
					return true
				}
			}
		}
		return false
	})
	db := filepath.Join(brain.DataDir(brainRoot), "hub.db")
	prevSchema := schemaVersion(t, db)
	originalKeys, err := os.ReadFile(filepath.Join(brainRoot, "trust", "keys.json"))
	if err != nil {
		t.Fatal(err)
	}
	// The old binary takes periodic snapshots (60 s); it does not promise
	// to finish a last upload when SIGINT races the Relay shutdown.
	waitReleaseSnapshot(t, p, leader.NodeID, old, 75*time.Second)
	old.stop(true)
	assertWrongAssemblyRefusesReleaseDB(t, db, prevSchema)
	// Force the candidate to use the released Relay snapshot, retaining
	// the released SQLite database separately on the synthetic machine.
	originalDB := filepath.Join(brain.Dir(brainRoot), "pre-upgrade-checkpoint")
	if err := os.Rename(brain.DataDir(brainRoot), originalDB); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(brain.Dir(brainRoot), "snapshot.seq"), filepath.Join(brain.Dir(brainRoot), "pre-upgrade-snapshot-seq")); err != nil {
		t.Fatal(err)
	}

	select {
	case <-oldNode.done:
		t.Fatal("the released executor must remain running during the brain upgrade")
	default:
	}
	upgraded := startRelease(t, candidate, brainRoot, "candidate brain")
	verifyReady(upgraded)
	migrated := schemaVersion(t, db)
	if migrated <= prevSchema {
		t.Fatalf("release schema %d did not upgrade (%d)", prevSchema, migrated)
	}
	keys, err := os.ReadFile(filepath.Join(brainRoot, "trust", "keys.json"))
	if err != nil || !reflect.DeepEqual(originalKeys, keys) {
		t.Fatal("upgrade replaced the machine identity", err)
	}
	var nodes struct {
		Nodes []store.Node `json:"nodes"`
	}
	p.mustCall("GET", "/api/v1/nodes", nil, &nodes)
	var currentProject struct {
		Projects []store.Project `json:"projects"`
	}
	p.mustCall("GET", "/api/v1/projects", nil, &currentProject)
	all, _ := json.Marshal(currentProject)
	if !strings.Contains(string(all), project.ID) || !strings.Contains(string(all), project.Name) {
		t.Fatal("project identity or content was lost")
	}
	var currentTask struct {
		Task store.Task `json:"task"`
	}
	p.mustCall("GET", "/api/v1/tasks/"+task.ID, nil, &currentTask)
	if currentTask.Task.ID != task.ID || currentTask.Task.Title != task.Title || currentTask.Task.Detail != task.Detail || currentTask.Task.ProjectID != project.ID {
		t.Fatal("task data was lost after schema migration")
	}
	var contents struct {
		Messages []store.Message `json:"messages"`
	}
	p.mustCall("GET", "/api/v1/threads/"+main+"/messages", nil, &contents)
	found := false
	for _, m := range contents.Messages {
		if m.ID == message.MessageID && m.Content == marker {
			found = true
		}
	}
	if !found {
		t.Fatal("original message ID and content not preserved")
	}
	var memories struct {
		Memories []struct {
			ID      string `json:"id"`
			Content string `json:"content"`
		} `json:"memories"`
	}
	p.mustCall("GET", "/api/v1/memories", nil, &memories)
	found = false
	for _, m := range memories.Memories {
		if m == memory {
			found = true
		}
	}
	if !found {
		t.Fatal("original memory ID and content not preserved")
	}
	rows, err := approvals()
	if err != nil || len(rows) != 1 || rows[0].ID != pending.ID || rows[0].Status != "pending" {
		t.Fatal("pending approval was lost, changed, or duplicated during upgrade", err)
	}
	p.mustCall("POST", "/api/v1/approvals/"+pending.ID+"/decide", map[string]string{"option_id": "reject", "note": "Rejected after upgrade"}, nil)
	awaitUpgrade(t, "released executor completed the original Run after candidate decision", upgraded, func() bool {
		var x struct {
			Run runView `json:"run"`
		}
		if shortRPC(p, leader.NodeID, "GET", "/api/v1/runs/"+run.ID, nil, &x) != nil {
			return false
		}
		return x.Run.ID == run.ID && (x.Run.Status == "succeeded" || x.Run.Status == "failed" || x.Run.Status == "cancelled")
	})
	rows, err = approvals()
	if err != nil || len(rows) != 1 || rows[0].ID != pending.ID || rows[0].Status != "decided" || rows[0].OptionID != "reject" {
		t.Fatal("decision did not settle the original approval", err)
	}
	prompts, err := os.ReadFile(promptLog)
	if err != nil || strings.Count(string(prompts), "Await review of this synthetic change") != 1 {
		t.Fatal("upgrading the brain replayed an active command or lost its execution trace", err)
	}
	upgraded.stop(true)
	t.Logf("real processes, restored encrypted release snapshot and migrated schema %d → %d: identity, history, project, task, memory and live approval kept; original old Node completed without replay", prevSchema, migrated)
}

func assertWrongAssemblyRefusesReleaseDB(t *testing.T, db string, schema int) {
	t.Helper()
	before, err := os.ReadFile(db)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(db)
	local := config.ForLocalWorkspace(dir)
	hosted := config.ForLocalWorkspace(dir)
	hosted.LocalWorkspace, hosted.HostedWorkspace = false, true
	hosted.PublicURL = "https://wrong-assembly.sous.test"
	hosted.WebDir = t.TempDir()
	shell := []byte(`<html><meta name="sous-workspace" content="relay"/></html>`)
	if err := os.WriteFile(filepath.Join(hosted.WebDir, "index.html"), shell, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, cfg := range []*config.Hub{local, hosted} {
		if h, err := hub.Open(cfg, nil); err == nil {
			_ = h.Close()
			t.Fatal("standalone Hub adopted the real released Relay database")
		} else if !strings.Contains(err.Error(), "workspace assembly") {
			t.Fatal("unexpected assembly rejection", err)
		}
	}
	after, err := os.ReadFile(db)
	if err != nil || !reflect.DeepEqual(before, after) || schemaVersion(t, db) != schema {
		t.Fatal("failed assembly check modified the released database", err)
	}
}

func waitReleaseSnapshot(t *testing.T, p *page, holder string, process *releaseProcess, timeout time.Duration) {
	t.Helper()
	until := time.Now().Add(timeout)
	for time.Now().Before(until) {
		if snap, ok := p.c.Snapshot(); ok && snap.Seq > 0 && snap.Holder == holder {
			return
		}
		select {
		case <-process.done:
			process.logLast("snapshot")
			t.Fatal("release stopped before publishing snapshot")
		default:
		}
		time.Sleep(200 * time.Millisecond)
	}
	process.logLast("snapshot")
	t.Fatal("timed out waiting for released daemon to publish periodic snapshot")
}
