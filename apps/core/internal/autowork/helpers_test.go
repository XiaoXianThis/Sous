package autowork

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeRunner answers the ws commands like sous-sandbox: status lists the
// installed agents from a file, install/uninstall edit it, login echoes.
func fakeRunner(t *testing.T, f *fixture) {
	t.Helper()
	state := filepath.Join(f.home, "installed")
	os.WriteFile(state, []byte("codex\n"), 0o600)
	script := `#!/bin/sh
case "$1 $2" in
"ws status") printf '{"installed":['; sep=''; while read a; do printf '%s"%s"' "$sep" "$a"; sep=,; done < ` + state + `; echo ']}' ;;
"ws install") echo "installing $3"; echo "$3" >> ` + state + ` ;;
"ws uninstall") grep -v "^$3$" ` + state + ` > ` + state + `.n; mv ` + state + `.n ` + state + ` ;;
"ws login") echo "Open https://example.com/device and enter ABCD"; read line; echo "got:$line" ;;
*) exit 2 ;;
esac
`
	runner := filepath.Join(f.home, "runner")
	if err := os.WriteFile(runner, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	f.s.cfg.Runner, f.s.cfg.RuntimeHome = runner, filepath.Join(f.home, "vm")
}

func serve(f *fixture) *http.ServeMux {
	mux := http.NewServeMux()
	f.s.Routes(mux, func(p string, h http.HandlerFunc) { mux.HandleFunc(p, h) })
	return mux
}

func call(t *testing.T, mux *http.ServeMux, method, path, body string, out any) int {
	t.Helper()
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
	if out != nil {
		_ = json.Unmarshal(rec.Body.Bytes(), out)
	}
	return rec.Code
}

func TestHelperSettingsRoutes(t *testing.T) {
	f := newFixture(t, false)
	fakeRunner(t, f)
	mux := serve(f)
	var v HelpersView
	if code := call(t, mux, "GET", "/api/v1/helpers", "", &v); code != 200 || v.Default != "codex" || !v.AutoMerge || v.Network != "open" {
		t.Fatalf("%d %+v", code, v)
	}
	by := func(v HelpersView, id string) AgentView {
		for _, a := range v.Agents {
			if a.ID == id {
				return a
			}
		}
		t.Fatalf("no %s", id)
		return AgentView{}
	}
	if !by(v, "codex").Installed || by(v, "claude").Installed || len(by(v, "kiro").Sources) != 1 {
		t.Fatalf("agents %+v", v.Agents)
	}
	// Install runs in the background and refreshes the state.
	if code := call(t, mux, "POST", "/api/v1/helpers/claude/install", "", nil); code != 202 {
		t.Fatal(code)
	}
	for i := 0; i < 100 && !by(v, "claude").Installed; i++ {
		time.Sleep(20 * time.Millisecond)
		call(t, mux, "GET", "/api/v1/helpers", "", &v)
	}
	if !by(v, "claude").Installed || !strings.Contains(by(v, "claude").Log, "installing claude") {
		t.Fatalf("install: %+v", by(v, "claude"))
	}
	// Settings: default, source, model, network, merge.
	if call(t, mux, "PUT", "/api/v1/helpers", `{"default":"claude","network":"limited","auto_merge":false}`, &v) != 200 || v.Default != "claude" || v.Network != "limited" || v.AutoMerge {
		t.Fatalf("%+v", v)
	}
	if call(t, mux, "PUT", "/api/v1/helpers", `{"default":"zcode"}`, nil) != 400 {
		t.Fatal("unknown default accepted")
	}
	if call(t, mux, "PUT", "/api/v1/helpers/kiro", `{"source":"sous"}`, nil) != 400 {
		t.Fatal("kiro accepted the sous model")
	}
	if call(t, mux, "PUT", "/api/v1/helpers/claude", `{"source":"account"}`, &v) != 200 || by(v, "claude").Source != "account" {
		t.Fatal("source not saved")
	}
	// Keys never come back.
	if call(t, mux, "PUT", "/api/v1/helpers/claude/key", `{"key":"sk-ant-oat01-secret"}`, &v) != 200 || !by(v, "claude").HasKey {
		t.Fatal("key not saved")
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/api/v1/helpers", nil))
	if strings.Contains(rec.Body.String(), "secret") {
		t.Fatal("key leaked")
	}
	if st, _ := os.Stat(filepath.Join(f.home, "agent-keys.json")); st.Mode().Perm() != 0o600 {
		t.Fatal("key file not private")
	}
	// The task picks the configured default and its source.
	task, err := f.s.Execute(context.Background(), f.req(1, 0, "x"))
	if err != nil || task.Helper != "claude" {
		t.Fatalf("%v %+v", err, task)
	}
	if src := f.s.sourceFor(f.s.Settings(context.Background()), "claude"); src != "account" || f.s.agentKey("claude") != "sk-ant-oat01-secret" {
		t.Fatal(src)
	}
}

func TestHelperLoginSession(t *testing.T) {
	f := newFixture(t, false)
	fakeRunner(t, f)
	mux := serve(f)
	var start struct{ Session string }
	if call(t, mux, "POST", "/api/v1/helpers/codex/login", "", &start) != 200 || start.Session == "" {
		t.Fatal("no session")
	}
	in := base64.StdEncoding.EncodeToString([]byte("ABCD\n"))
	path := "/api/v1/helpers/login/" + start.Session
	t.Cleanup(func() { call(t, mux, "DELETE", path, "", nil) })
	var out bytes.Buffer
	var c struct {
		Data   string
		Offset int
		Done   bool
		Error  string
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if code := call(t, mux, "GET", path+"?after="+itoa(out.Len()), "", &c); code != 200 {
			t.Fatalf("poll: HTTP %d", code)
		}
		b, err := base64.StdEncoding.DecodeString(c.Data)
		if err != nil {
			t.Fatal(err)
		}
		out.Write(b)
		if strings.Contains(out.String(), "enter ABCD") && in != "" {
			if code := call(t, mux, "POST", path+"/input", `{"data":"`+in+`"}`, nil); code != 200 {
				t.Fatalf("send input: HTTP %d", code)
			}
			in = ""
		}
		if c.Done {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !c.Done || c.Error != "" || !strings.Contains(out.String(), "https://example.com/device") || !strings.Contains(out.String(), "got:ABCD") {
		t.Fatalf("login output %q (done=%v, error=%q)", out.String(), c.Done, c.Error)
	}
}

func helperIntegrityRunner(t *testing.T, f *fixture) (setStatus func(string), installs func() int) {
	t.Helper()
	const script = `#!/bin/sh
set -eu
base=${0%/*}
case "$1 $2" in
"ws status") cat "$base/helper-status" ;;
"ws install")
  if [ -e "$base/fake-ip" ]; then
    printf '%s\n' 'proxy_fake_ip:registry.npmjs.org' >&2
    exit 76
  fi
  printf '%s\n' "$3" >> "$base/helper-installs"
  if [ -e "$base/fail-probe" ]; then
    printf '%s\n' 'ACP initialize 探测失败：missing guest module' >&2
    exit 1
  fi
  printf '{"installed":["%s"]}\n' "$3" > "$base/helper-status.new"
  mv "$base/helper-status.new" "$base/helper-status"
  printf '%s\n' new > "$base/helper-binary"
  ;;
*) exit 2 ;;
esac
`
	runner := filepath.Join(f.home, "integrity-runner")
	if err := os.WriteFile(runner, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	f.s.cfg.Runner, f.s.cfg.RuntimeHome = runner, filepath.Join(f.home, "vm")
	return func(status string) {
			t.Helper()
			if err := os.WriteFile(filepath.Join(f.home, "helper-status"), []byte(status), 0o600); err != nil {
				t.Fatal(err)
			}
		}, func() int {
			t.Helper()
			out, err := os.ReadFile(filepath.Join(f.home, "helper-installs"))
			if err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			return len(strings.Fields(string(out)))
		}
}

func TestHelperInstallIntegrity(t *testing.T) {
	const helper = "codex"
	assertRepair := func(t *testing.T, err error) {
		t.Helper()
		var repair *HelperNeedsReinstallError
		if !errors.Is(err, ErrHelperNeedsReinstall) || !errors.As(err, &repair) || repair.HelperID != helper || !strings.Contains(err.Error(), "helper_needs_reinstall") {
			t.Fatalf("expected typed repair error for %s, got %v", helper, err)
		}
	}
	t.Run("missing is installed once", func(t *testing.T) {
		f := newFixture(t, false)
		setStatus, installs := helperIntegrityRunner(t, f)
		// A different damaged helper does not block a genuine first install.
		setStatus(`{"installed":[],"needs_reinstall":["claude"]}`)
		for range 2 {
			if err := f.s.ensureInstalled(t.Context(), helper); err != nil {
				t.Fatal(err)
			}
		}
		if n := installs(); n != 1 {
			t.Fatalf("first install ran %d times", n)
		}
	})
	t.Run("damage overrides earlier healthy status", func(t *testing.T) {
		f := newFixture(t, false)
		setStatus, installs := helperIntegrityRunner(t, f)
		setStatus(`{"installed":["codex"]}`)
		if err := f.s.ensureInstalled(t.Context(), helper); err != nil {
			t.Fatal(err)
		}
		setStatus(`{"installed":[],"needs_reinstall":["codex"]}`)
		assertRepair(t, f.s.ensureInstalled(t.Context(), helper))
		if n := installs(); n != 0 {
			t.Fatalf("damaged helper was installed %d times", n)
		}
	})
	t.Run("unparseable status never installs", func(t *testing.T) {
		f := newFixture(t, false)
		setStatus, installs := helperIntegrityRunner(t, f)
		for _, status := range []string{"not json", `{}`, `{"installed":null}`, `{"installed":[],"needs_reinstall":true}`} {
			setStatus(status)
			assertRepair(t, f.s.ensureInstalled(t.Context(), helper))
		}
		if n := installs(); n != 0 {
			t.Fatalf("invalid status triggered %d installs", n)
		}
	})
	t.Run("explicit install repairs", func(t *testing.T) {
		f := newFixture(t, false)
		setStatus, installs := helperIntegrityRunner(t, f)
		setStatus(`{"installed":[],"needs_reinstall":["codex"]}`)
		assertRepair(t, f.s.ensureInstalled(t.Context(), helper))
		mux := serve(f)
		if code := call(t, mux, "POST", "/api/v1/helpers/codex/install", "", nil); code != 202 {
			t.Fatalf("explicit reinstall: HTTP %d", code)
		}
		deadline := time.Now().Add(5 * time.Second)
		for {
			f.s.mu.Lock()
			j := f.s.jobs[helper]
			done := j != nil && j.Done
			f.s.mu.Unlock()
			if done {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("explicit reinstall did not finish")
			}
			time.Sleep(10 * time.Millisecond)
		}
		if err := f.s.ensureInstalled(t.Context(), helper); err != nil || installs() != 1 {
			t.Fatalf("reinstalled helper not usable: %v", err)
		}
	})
	t.Run("failed probe leaves old installation", func(t *testing.T) {
		f := newFixture(t, false)
		setStatus, installs := helperIntegrityRunner(t, f)
		setStatus(`{"installed":["codex"]}`)
		binary := filepath.Join(f.home, "helper-binary")
		for _, p := range []string{binary, filepath.Join(f.home, "fail-probe")} {
			if err := os.WriteFile(p, []byte("original"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if err := f.s.runInstall(t.Context(), helper, false); err == nil || !strings.Contains(err.Error(), "ACP initialize 探测失败") {
			t.Fatalf("probe failure not reported: %v", err)
		}
		if b, err := os.ReadFile(binary); err != nil || string(b) != "original" {
			t.Fatalf("original installation changed: %q %v", b, err)
		}
		if err := f.s.ensureInstalled(t.Context(), helper); err != nil || installs() != 1 {
			t.Fatalf("original no longer usable: %v", err)
		}
	})
}

func itoa(n int) string { b, _ := json.Marshal(n); return string(b) }
