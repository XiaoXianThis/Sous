//go:build cgo && darwin && arm64

package localrun

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
)

// TestLiveWorkstation is a real hardware test. It needs:
//
//	SOUS_TEST_WORKSTATION=1 MSB_PATH=… MSB_LIBKRUNFW_PATH=… SOUS_TEST_HELPER_IMAGE=… SOUS_TEST_DRIVER=…
func TestLiveWorkstation(t *testing.T) {
	if os.Getenv("SOUS_TEST_WORKSTATION") != "1" {
		t.Skip("requires hardware virtualization and pinned fixtures")
	}
	tmp, _ := filepath.EvalSymlinks(t.TempDir())
	sousHome := filepath.Join(tmp, "home")
	runtimeHome, err := os.MkdirTemp("/private/tmp", "sous-wst-") // the runtime needs a short socket path
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(runtimeHome) })
	w := Workstation{Home: runtimeHome, RuntimePath: os.Getenv("MSB_PATH"), FirmwarePath: os.Getenv("MSB_LIBKRUNFW_PATH"),
		ImageArchive: os.Getenv("SOUS_TEST_HELPER_IMAGE"), Projects: filepath.Join(sousHome, "projects"), Driver: os.Getenv("SOUS_TEST_DRIVER")}
	defer func() { _ = w.Stop(context.Background()) }()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	mk := func(name string, files map[string]string) string {
		d := filepath.Join(tmp, name)
		for p, s := range files {
			write(t, filepath.Join(d, p), s)
		}
		_ = os.MkdirAll(d, 0o700)
		return d
	}
	a := mk("alpha", map[string]string{"README.md": "alpha\n", "secret.txt": "alpha-secret\n"})
	b := mk("beta", map[string]string{"README.md": "beta\n"})
	empty := mk("empty", nil)

	run := func(key, src, command string) (*guestwork.Result, string, error) {
		id, err := IdentifySource(src)
		if err != nil {
			t.Fatal(err)
		}
		out := filepath.Join(tmp, "out-"+key)
		_ = os.MkdirAll(out, 0o700)
		var seen string
		turn := 0
		model := func(_ context.Context, r guestwork.Request) (*provider.Message, error) {
			turn++
			if turn == 1 {
				args, _ := json.Marshal(map[string]string{"command": command})
				return &provider.Message{Role: provider.RoleAssistant, Parts: []provider.Part{{ToolCall: &provider.ToolCall{ID: "c1", Name: "run", Args: args}}}}, nil
			}
			last := r.Messages[len(r.Messages)-1]
			seen = last.Parts[0].ToolResult.Content
			m := provider.Text(provider.RoleAssistant, "done")
			return &m, nil
		}
		res, err := w.RunTask(ctx, TaskOptions{Source: src, SourceIdentity: id, Output: out, SousHome: sousHome, Project: key, Timeout: 5 * time.Minute,
			Agent: AgentOptions{Goal: "probe", Verify: "true", Helper: guestwork.HelperLite, Model: model}})
		return res, seen, err
	}

	// Two projects at once.
	var wg sync.WaitGroup
	var resA, resB *guestwork.Result
	var seenA, seenB string
	var errA, errB error
	start := time.Now()
	wg.Add(2)
	go func() {
		defer wg.Done()
		resA, seenA, errA = run("alpha1", a, `echo fixed >> README.md; echo new > added.txt; mkdir -p node_modules/x && echo c > node_modules/x/c.js; sleep 3; id -un; ls /sous/projects 2>&1; cat /sous/projects/beta1/README.md 2>&1; ps -eo user= | sort -u | tr '\n' ' '`)
	}()
	go func() {
		defer wg.Done()
		resB, seenB, errB = run("beta1", b, `sleep 3; cat /sous/projects/alpha1/secret.txt 2>&1; echo x > /sous/projects/alpha1/evil 2>&1; sudo -n true 2>&1; id -un`)
	}()
	wg.Wait()
	t.Logf("two tasks in %.1fs", time.Since(start).Seconds())
	if errA != nil || errB != nil {
		t.Fatalf("parallel runs: %v / %v", errA, errB)
	}
	t.Logf("alpha saw:\n%s\nbeta saw:\n%s", seenA, seenB)
	if !strings.Contains(seenA, "palpha1") || !strings.Contains(seenA, "Permission denied") || strings.Contains(seenA, "pbeta1") {
		t.Fatalf("alpha isolation: %s", seenA)
	}
	if strings.Contains(seenB, "alpha-secret") || !strings.Contains(seenB, "Permission denied") || !strings.Contains(seenB, "pbeta1") {
		t.Fatalf("beta isolation: %s", seenB)
	}
	if resA.Changes != 2 || resB.Changes != 0 {
		t.Fatalf("changes alpha=%d beta=%d", resA.Changes, resB.Changes)
	}
	report, err := readManifest(filepath.Join(tmp, "out-alpha1", resA.Directory))
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("alpha report: %+v", report.Changes)
	if b, _ := os.ReadFile(filepath.Join(a, "README.md")); string(b) != "alpha\n" {
		t.Fatal("source project was modified")
	}

	// Leave a detached writer behind like a task that lost its host runner.
	// Check it is still alive after its original host connection closes.
	const orphanPID = "/home/palpha1/.orphan-pid"
	func() {
		s, err := w.Open(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		const script = `setsid /bin/sh -c 'echo "$$" > /home/palpha1/.orphan-pid; while :; do echo stale >> orphan.txt; sleep 1; done' </dev/null >/dev/null 2>&1 &
for i in $(seq 20); do
    [ -s /home/palpha1/.orphan-pid ] && [ -s orphan.txt ] && exit 0
    sleep 0.1
done
exit 1`
		code, out, err := s.Run(ctx, ProjectUser("alpha1"), guestwork.ProjectRoot+"/alpha1", nil, script, nil)
		if err != nil || code != 0 {
			t.Fatalf("starting orphan fixture: %d %s %v", code, out, err)
		}
	}()
	orphan := func() int {
		s, err := w.Open(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		const script = `set -e
pid=$(cat ` + orphanPID + `)
kill -0 "$pid"
printf '%s' "$pid"`
		code, out, err := s.Run(ctx, "root", "/", nil, script, nil)
		var pid int
		if _, scanErr := fmt.Sscan(out, &pid); err != nil || code != 0 || scanErr != nil || pid <= 1 {
			t.Fatalf("orphan did not outlive its host connection: %d %s %v", code, out, err)
		}
		return pid
	}()

	// The cache stays, the next task starts from the source again.
	_, seen, err := run("alpha1", a, fmt.Sprintf(`cat README.md; ls node_modules/x; test -e added.txt && echo stale || echo clean
if [ -e orphan.txt ] || ps -p %d -o stat= | grep -Eq '^[[:space:]]*[^Z[:space:]]'; then echo orphan-alive; else echo orphan-gone; fi`, orphan))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(seen, "alpha\n") || strings.Contains(seen, "fixed") || !strings.Contains(seen, "c.js") || !strings.Contains(seen, "clean") || !strings.Contains(seen, "orphan-gone") {
		t.Fatalf("second run saw: %s", seen)
	}

	// An empty project works.
	res, seen, err := run("empty1", empty, `echo hello > hello.txt; ls -A`)
	if err != nil || res.Changes != 1 {
		t.Fatalf("empty project: %v %+v %s", err, res, seen)
	}
}

func readManifest(dir string) (Report, error) {
	var r Report
	b, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err == nil {
		err = json.Unmarshal(b, &r)
	}
	return r, err
}
