package leadagent

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/autowork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/config"
	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/eventlog"
	"github.com/XiaoXianThis/Sous/apps/core/internal/hub"
	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
	"github.com/XiaoXianThis/Sous/apps/core/internal/tool"
)

// TestLiveLeadDeliversFromOneMessage is the release path B on real parts:
// one chat message in the main conversation; the resident lead (a real
// model) dispatches; a real Guest runs Codex CLI; the result becomes a
// branch; the lead reports back. Opt-in with the same variables as
// autowork's live test.
func TestLiveLeadDeliversFromOneMessage(t *testing.T) {
	runtimeDir, base, agent := os.Getenv("SOUS_TEST_LIVE_GUEST"), os.Getenv("SOUS_TEST_LIVE_CODEX"), os.Getenv("SOUS_TEST_GUEST_AGENT")
	if runtimeDir == "" || base == "" || agent == "" {
		t.Skip("set SOUS_TEST_LIVE_GUEST, SOUS_TEST_LIVE_CODEX and SOUS_TEST_GUEST_AGENT")
	}
	model := os.Getenv("SOUS_TEST_LIVE_MODEL")
	app := t.TempDir()
	for _, d := range []string{"MacOS", "Resources/auto-runtime"} {
		os.MkdirAll(filepath.Join(app, d), 0o755)
	}
	runner := filepath.Join(app, "MacOS", "sous-sandbox")
	if out, err := exec.Command("go", "build", "-o", runner, "../../cmd/sous-sandbox").CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	cp := func(from, to string) {
		b, err := os.ReadFile(from)
		if err != nil {
			t.Fatal(err)
		}
		os.WriteFile(to, b, 0o755)
	}
	cp(agent, filepath.Join(app, "Resources", "sous-execution-agent-linux-arm64"))
	cp(filepath.Join(runtimeDir, "msb"), filepath.Join(app, "Resources/auto-runtime/msb"))
	cp(filepath.Join(runtimeDir, "libkrunfw.dylib"), filepath.Join(app, "Resources/auto-runtime/libkrunfw.dylib"))
	if err := os.Link(filepath.Join(runtimeDir, "image.tar"), filepath.Join(app, "Resources/auto-runtime/image.tar")); err != nil {
		cp(filepath.Join(runtimeDir, "image.tar"), filepath.Join(app, "Resources/auto-runtime/image.tar"))
	}

	proj, _ := os.MkdirTemp("/private/tmp", "sous-lead-proj-")
	defer os.RemoveAll(proj)
	os.WriteFile(filepath.Join(proj, "calc.py"), []byte("def add(a, b):\n    return a - b\n"), 0o644)
	os.WriteFile(filepath.Join(proj, "test_calc.py"), []byte("import unittest\nfrom calc import add\n\nclass T(unittest.TestCase):\n    def test_add(self):\n        self.assertEqual(add(2, 3), 5)\n"), 0o644)
	for _, a := range [][]string{{"init", "-q", "-b", "main"}, {"add", "."}, {"commit", "-qm", "init"}} {
		c := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@t"}, a...)...)
		c.Dir = proj
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("%v %s", err, out)
		}
	}

	st, err := store.Open(filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	log := eventlog.New(st, event.NewBus())
	p, err := provider.New(provider.Config{Name: "live", Kind: "openai-chat", BaseURL: base, APIKey: "none"})
	if err != nil {
		t.Fatal(err)
	}
	rh := fmt.Sprintf("/private/tmp/sous-lead-%d", os.Getpid())
	defer os.RemoveAll(rh)
	auto := autowork.New(log, autowork.Config{Home: t.TempDir(), Runner: runner, RuntimeHome: rh})
	auto.Identity = func() string { return "live" }
	auto.Model = func() (autowork.Model, bool) { return autowork.Model{Identity: "live", ID: model, Provider: p}, true }
	auto.Slots = 1
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if _, err := log.Write(ctx, func(w *store.Writer) error {
		_, e := w.Tx().Exec(`INSERT INTO projects(id,name,created_at,updated_at) VALUES('calc','calc',1,1)`)
		return e
	}); err != nil {
		t.Fatal(err)
	}
	if err := auto.Bind(ctx, "calc", proj); err != nil {
		t.Fatal(err)
	}
	main, _ := log.EnsureMainThread(ctx)
	tools := tool.NewRegistry(tool.CurrentTime{}, tool.Notify{Log: log}, tool.ThreadSearch{Log: log}, tool.ThreadRead{Log: log}, tool.MemorySave{Log: log}, tool.MemorySearch{Log: log}, tool.MemoryForget{Log: log})
	d := hub.AgentDeps{Config: &config.Hub{DataDir: t.TempDir()}, Log: log, Tools: tools, AutoWork: auto}
	mod, err := New(d, Options{Model: Model{ID: model, Identity: "live", Provider: p}, TaskBatch: -1, Gather: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	go auto.Run(ctx)
	mod.Start(ctx)
	defer mod.Wait()
	say := func(s string) {
		if _, err := log.Append(ctx, event.New(event.MessageUser, event.ActorUser, main, event.MessagePayload{MessageID: fmt.Sprint(time.Now().UnixNano()), Content: s})); err != nil {
			t.Fatal(err)
		}
	}
	say("calc 项目的单元测试挂了")
	say("帮我修一下，修好告诉我")
	var task autowork.TaskView
	deadline := time.Now().Add(20 * time.Minute)
	for time.Now().Before(deadline) {
		list, _ := auto.List(ctx, "calc", false)
		if len(list) > 0 {
			task = list[0]
			if task.State == autowork.StateDone || task.State == autowork.StateFailed || task.State == autowork.StateBlocked {
				break
			}
		}
		time.Sleep(3 * time.Second)
	}
	// Wait for the lead's turn on the result.
	var transcript []string
	var reportedAfter bool
	for i := 0; i < 90; i++ {
		msgs, _ := st.Messages(ctx, main, 0, 200)
		transcript = transcript[:0]
		seenReport := false
		reportedAfter = false
		for _, m := range msgs {
			transcript = append(transcript, fmt.Sprintf("[%s/%s] %s", m.Role, m.Kind, strings.ReplaceAll(m.Content, "\n", " ")))
			if m.Kind == event.KindReport {
				seenReport = true
			} else if seenReport && m.Role == "assistant" && m.Kind != event.KindReport {
				reportedAfter = true
			}
		}
		if reportedAfter {
			break
		}
		time.Sleep(2 * time.Second)
	}
	t.Logf("task %s state=%s branch=%s\n%s", task.ID, task.State, task.Branch, strings.Join(transcript, "\n"))
	if task.State != autowork.StateDone || task.Branch == "" {
		t.Fatalf("not delivered: %+v", task)
	}
	if !reportedAfter {
		t.Fatal("the lead did not take up the result")
	}
	replies := 0
	for _, line := range transcript {
		if strings.HasPrefix(line, "[assistant/]") {
			replies++
		}
	}
	if replies > 3 {
		t.Fatalf("too chatty: %d replies", replies)
	}
}
