package autowork

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/eventlog"
	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

// TestLiveHelperInRealGuest runs a whole helper task for real: the
// sous-sandbox runner, a Microsandbox VM from the helper image, Codex CLI
// inside it reaching a real model through the host relay, the acceptance
// command, and branch delivery into a host git repository. Opt-in:
//
//	SOUS_TEST_LIVE_GUEST=<dir with msb, libkrunfw.dylib, image.tar>
//	SOUS_TEST_LIVE_CODEX=<chat completions base URL>  SOUS_TEST_LIVE_MODEL=<id>
//	SOUS_TEST_GUEST_AGENT=<sous-execution-agent-linux-arm64>
func TestLiveHelperInRealGuest(t *testing.T) {
	runtimeDir, base := os.Getenv("SOUS_TEST_LIVE_GUEST"), os.Getenv("SOUS_TEST_LIVE_CODEX")
	agent := os.Getenv("SOUS_TEST_GUEST_AGENT")
	if runtimeDir == "" || base == "" || agent == "" {
		t.Skip("set SOUS_TEST_LIVE_GUEST, SOUS_TEST_LIVE_CODEX and SOUS_TEST_GUEST_AGENT")
	}
	ctx := context.Background()
	// App layout: <app>/MacOS/sous-sandbox, <app>/Resources/...
	app := t.TempDir()
	must(t, os.MkdirAll(filepath.Join(app, "MacOS"), 0o755))
	must(t, os.MkdirAll(filepath.Join(app, "Resources", "auto-runtime"), 0o755))
	runner := filepath.Join(app, "MacOS", "sous-sandbox")
	build := exec.Command("go", "build", "-o", runner, "../../cmd/sous-sandbox")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build sous-sandbox: %v %s", err, out)
	}
	copyFile(t, agent, filepath.Join(app, "Resources", "sous-execution-agent-linux-arm64"))
	for _, n := range []string{"msb", "libkrunfw.dylib", "image.tar"} {
		link := filepath.Join(app, "Resources", "auto-runtime", n)
		if n == "image.tar" {
			// The image is large: a hard link keeps it a regular file.
			if err := os.Link(filepath.Join(runtimeDir, n), link); err != nil {
				copyFile(t, filepath.Join(runtimeDir, n), link)
			}
			continue
		}
		copyFile(t, filepath.Join(runtimeDir, n), link)
	}
	os.Chmod(filepath.Join(app, "Resources", "auto-runtime", "msb"), 0o755)

	// A canary on the host LAN address: the Guest must not reach it.
	var hits atomic.Int32
	ln, err := net.Listen("tcp", "0.0.0.0:0")
	must(t, err)
	go http.Serve(ln, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1) }))
	defer ln.Close()
	port := ln.Addr().(*net.TCPAddr).Port
	lan := lanAddress()

	// Project: a failing Python test, plus secrets that must stay home.
	proj, err := os.MkdirTemp("/private/tmp", "sous-live-proj-")
	must(t, err)
	defer os.RemoveAll(proj)
	write(t, proj, "calc.py", "def add(a, b):\n    return a - b\n")
	write(t, proj, "test_calc.py", "import unittest\nfrom calc import add\n\nclass T(unittest.TestCase):\n    def test_add(self):\n        self.assertEqual(add(2, 3), 5)\n\nif __name__ == '__main__':\n    unittest.main()\n")
	write(t, proj, ".env", "API_KEY=host-secret\n")
	write(t, proj, "deploy.pem", "-----BEGIN PRIVATE KEY-----\n")
	write(t, proj, ".gitignore", ".env\n*.pem\n")
	for _, a := range [][]string{{"init", "-q", "-b", "main"}, {"add", "calc.py", "test_calc.py", ".gitignore"}, {"commit", "-qm", "init"}} {
		gitT(t, proj, a...)
	}

	st, err := store.Open(filepath.Join(t.TempDir(), "hub.db"))
	must(t, err)
	defer st.Close()
	log := eventlog.New(st, event.NewBus())
	home := t.TempDir()
	rh := fmt.Sprintf("/private/tmp/sous-live-%d", os.Getpid())
	defer os.RemoveAll(rh)
	s := New(log, Config{Home: home, Runner: runner, RuntimeHome: rh})
	p, err := provider.New(provider.Config{Name: "live", Kind: "openai-chat", BaseURL: base, APIKey: "none"})
	must(t, err)
	model := os.Getenv("SOUS_TEST_LIVE_MODEL")
	s.Identity = func() string { return "live" }
	s.Model = func() (Model, bool) { return Model{Identity: "live", ID: model, Provider: p}, true }
	s.Slots = 1
	_, err = log.Write(ctx, func(w *store.Writer) error {
		_, e := w.Tx().Exec(`INSERT INTO projects(id,name,created_at,updated_at) VALUES('proj','Calc',1,1); INSERT INTO threads(id,title,kind,created_at,updated_at) VALUES('main','main','main',1,1)`)
		return e
	})
	must(t, err)
	must(t, s.Bind(ctx, "proj", proj))
	run, cancel := context.WithCancel(ctx)
	defer cancel()
	go s.Run(run)
	verify := fmt.Sprintf("python3 -m unittest -q test_calc && test ! -e .env && test ! -e deploy.pem && curl -fsS -m 20 -o /dev/null https://example.com && ! curl -s -m 3 -o /dev/null http://%s:%d/ && ! curl -s -m 3 -o /dev/null http://host.microsandbox.internal:%d/", lan, port, port)
	v, err := s.Execute(ctx, Request{ThreadID: "main", ProjectID: "proj", SourceSeq: 1, Title: "Fix add", Goal: "The unit test in test_calc.py fails. Fix calc.py so `python3 -m unittest -q test_calc` passes.", Verify: verify})
	must(t, err)
	deadline := time.Now().Add(25 * time.Minute)
	for time.Now().Before(deadline) {
		v, _ = s.Get(ctx, v.ID)
		if v.State != StateQueued && v.State != StateRunning {
			break
		}
		time.Sleep(2 * time.Second)
	}
	logText := ""
	if root, e := s.resultRoot(); e == nil {
		if _, rec, e := s.lookup(ctx, v.ID); e == nil && rec.Directory != "" {
			b, _ := root.ReadFile(rec.Directory + "/guest.log")
			logText = string(b)
		}
		root.Close()
	}
	t.Logf("state=%s branch=%s summary=%s\nguest log tail:\n%s", v.State, v.Branch, v.Summary, tail(logText, 4000))
	if v.State != StateDone || v.Branch == "" {
		t.Fatalf("task did not deliver: %+v", v)
	}
	if got := gitT(t, proj, "show", v.Branch+":calc.py"); !strings.Contains(got, "a + b") {
		t.Fatalf("branch calc.py: %s", got)
	}
	if b, _ := os.ReadFile(filepath.Join(proj, "calc.py")); !strings.Contains(string(b), "a - b") {
		t.Fatal("the host work tree was modified")
	}
	if hits.Load() != 0 {
		t.Fatal("the Guest reached the host LAN canary")
	}
}

func lanAddress() string {
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil && !n.IP.IsLoopback() {
			return n.IP.String()
		}
	}
	return "192.168.1.1"
}

func tail(s string, n int) string {
	if len(s) > n {
		return s[len(s)-n:]
	}
	return s
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func write(t *testing.T, dir, name, body string) {
	must(t, os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644))
}

func copyFile(t *testing.T, from, to string) {
	b, err := os.ReadFile(from)
	must(t, err)
	must(t, os.WriteFile(to, b, 0o755))
}
