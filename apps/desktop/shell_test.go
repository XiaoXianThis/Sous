package main

import (
	"archive/zip"
	"bytes"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestChoosePort(t *testing.T) {
	all := func(int) bool { return true }
	if p, _ := choosePort(0, all); p != defaultPort {
		t.Fatalf("default port = %d", p)
	}
	if p, _ := choosePort(9123, all); p != 9123 {
		t.Fatalf("saved port not reused: %d", p)
	}
	busy := func(p int) bool { return p != 9123 && p != defaultPort }
	p, err := choosePort(9123, busy)
	if err != nil || p == 9123 || p == defaultPort || p < 1024 {
		t.Fatalf("fallback port = %d (%v)", p, err)
	}
	if p, _ := choosePort(9123, all, 9123); p != defaultPort {
		t.Fatalf("avoided port reused: %d", p)
	}
	// A really occupied port is detected.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	taken := l.Addr().(*net.TCPAddr).Port
	if portFree(taken) {
		t.Fatal("occupied port reported free")
	}
	if p, _ := choosePort(taken, portFree, defaultPort); p == taken {
		t.Fatal("occupied saved port chosen")
	}
}

func TestPrefsPersist(t *testing.T) {
	dir := t.TempDir()
	s := openPrefs(dir)
	if v := s.get(); v.Port != 0 || v.RequireTouchID || len(v.Projects) != 0 {
		t.Fatalf("defaults = %+v", v)
	}
	if err := s.update(func(p *desktopPrefs) {
		p.Port, p.RequireTouchID = 9200, true
		p.Projects = map[string]string{"p1": "/tmp/x"}
	}); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(filepath.Join(dir, prefsFile))
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("prefs file mode: %v %v", st, err)
	}
	v := openPrefs(dir).get()
	if v.Port != 9200 || !v.RequireTouchID || v.Projects["p1"] != "/tmp/x" {
		t.Fatalf("reloaded = %+v", v)
	}
	v.Projects["p2"] = "mutated"
	if _, ok := s.get().Projects["p2"]; ok {
		t.Fatal("get returned shared map")
	}
	if err := os.WriteFile(filepath.Join(dir, prefsFile), []byte(`{"port": 80}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if openPrefs(dir).get().Port != 0 {
		t.Fatal("privileged port accepted")
	}
}

func TestLogRotation(t *testing.T) {
	dir := t.TempDir()
	l, err := openLog(dir, "hub")
	if err != nil {
		t.Fatal(err)
	}
	l.max = 100
	line := []byte(strings.Repeat("x", 39) + "\n")
	for range 40 {
		if _, err := l.Write(line); err != nil {
			t.Fatal(err)
		}
	}
	l.Close()
	names, _ := filepath.Glob(filepath.Join(dir, "hub.log*"))
	var base []string
	for _, n := range names {
		base = append(base, filepath.Base(n))
		if st, _ := os.Stat(n); st.Size() > 100 {
			t.Fatalf("%s is %d bytes", n, st.Size())
		}
	}
	slices.Sort(base)
	if want := []string{"hub.log", "hub.log.1", "hub.log.2", "hub.log.3", "hub.log.4"}; !slices.Equal(base, want) {
		t.Fatalf("files = %v; want %v", base, want)
	}
}

const scutilSample = `<dictionary> {
  ExceptionsList : <array> {
    0 : *.local
    1 : 169.254/16
    2 : intranet.example
    3 : foo*bar
  }
  ExcludeSimpleHostnames : 1
  FTPPassive : 1
  HTTPEnable : 1
  HTTPPort : 7890
  HTTPProxy : 127.0.0.1
  HTTPSEnable : 1
  HTTPSPort : 7891
  HTTPSProxy : proxy.example
  ProxyAutoConfigEnable : 0
  SOCKSEnable : 0
}
`

func envValue(env []string, k string) string {
	for _, kv := range env {
		if name, v, _ := strings.Cut(kv, "="); name == k {
			return v
		}
	}
	return ""
}

func TestProxyEnv(t *testing.T) {
	env := proxyEnv([]string{"PATH=/bin"}, scutilSample)
	if got := envValue(env, "HTTPS_PROXY"); got != "http://proxy.example:7891" {
		t.Fatalf("HTTPS_PROXY = %q", got)
	}
	if got := envValue(env, "HTTP_PROXY"); got != "http://127.0.0.1:7890" {
		t.Fatalf("HTTP_PROXY = %q", got)
	}
	if got := envValue(env, "NO_PROXY"); got != "localhost,127.0.0.1,::1,.local,169.254.0.0/16,intranet.example" {
		t.Fatalf("NO_PROXY = %q", got)
	}
	// User settings win; localhost is still added.
	env = proxyEnv([]string{"https_proxy=http://mine:1", "NO_PROXY=corp"}, scutilSample)
	if envValue(env, "HTTPS_PROXY") != "" || envValue(env, "https_proxy") != "http://mine:1" {
		t.Fatalf("overrode user proxy: %v", env)
	}
	if got := envValue(env, "NO_PROXY"); got != "corp,localhost,127.0.0.1,::1" {
		t.Fatalf("NO_PROXY = %q", got)
	}
	// No proxy configured.
	env = proxyEnv(nil, "<dictionary> {\n  HTTPEnable : 0\n}\n")
	if envValue(env, "HTTP_PROXY") != "" || envValue(env, "NO_PROXY") != "localhost,127.0.0.1,::1" {
		t.Fatalf("env = %v", env)
	}
	// SOCKS only.
	env = proxyEnv(nil, "<dictionary> {\n  SOCKSEnable : 1\n  SOCKSPort : 1080\n  SOCKSProxy : 127.0.0.1\n}\n")
	if envValue(env, "HTTPS_PROXY") != "socks5://127.0.0.1:1080" {
		t.Fatalf("env = %v", env)
	}
}

func TestRedactLine(t *testing.T) {
	home := "/Users/alice"
	for _, tc := range []struct{ in, leak string }{
		{`Authorization: Bearer abcdefghijklmnop`, "abcdefghijklmnop"},
		{`api_key=sk-live-0123456789abcdef`, "0123456789abcdef"},
		{`{"apiKey":"secretvalue123"}`, "secretvalue123"},
		{`using key sk-proj-abcdefghijklmnopqrstuv`, "abcdefghijklmnopqrstuv"},
		{`token ghp_abcdefghijklmnopqrstuvwxyz123456`, "ghp_abcdefghijklmnopqrstuvwxyz"},
		{`setup http://localhost:8787/setup#token=onetime`, "onetime"},
		{`proxy https://bob:hunter2@proxy.example`, "hunter2"},
		{`opened /Users/alice/Projects/x`, "alice"},
		{`password: "p@ss w"`, "p@ss"},
	} {
		if got := redactLine(tc.in, home); strings.Contains(got, tc.leak) {
			t.Errorf("redactLine(%q) = %q leaks %q", tc.in, got, tc.leak)
		}
	}
	if got := redactLine("hub listening on 127.0.0.1:8787", home); got != "hub listening on 127.0.0.1:8787" {
		t.Errorf("changed a harmless line: %q", got)
	}
}

func TestDiagnosticsZip(t *testing.T) {
	logs, sous := t.TempDir(), t.TempDir()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.WriteFile(filepath.Join(logs, "hub.log"), []byte("start\nkey api_key=sk-abcdefghijklmnopqrst\n"), 0o600))
	must(os.WriteFile(filepath.Join(logs, "hub.log.1"), []byte("old\n"), 0o600))
	must(os.WriteFile(filepath.Join(logs, "other.txt"), []byte("ignored\n"), 0o600))
	must(os.WriteFile(filepath.Join(sous, "desktop-model.yaml"), []byte("api_key: sk-shouldnotappear\n"), 0o600))
	must(os.Mkdir(filepath.Join(sous, "workspace"), 0o700))
	var buf bytes.Buffer
	must(writeDiagnostics(&buf, diagInput{Logs: logs, SousHome: sous, Versions: map[string]string{"desktop": "v1"}, Summary: map[string]any{"port": 8787}, Now: time.Now()}))
	zr, err := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
	must(err)
	files := map[string]string{}
	for _, f := range zr.File {
		r, err := f.Open()
		must(err)
		b, _ := io.ReadAll(r)
		files[f.Name] = string(b)
	}
	for _, want := range []string{"logs/hub.log", "logs/hub.log.1", "versions.txt", "config-summary.json"} {
		if _, ok := files[want]; !ok {
			t.Fatalf("missing %s in %v", want, files)
		}
	}
	if _, ok := files["logs/other.txt"]; ok {
		t.Fatal("included a non-log file")
	}
	all := strings.Join(slices.Collect(func(yield func(string) bool) {
		for _, v := range files {
			if !yield(v) {
				return
			}
		}
	}), "\n")
	if strings.Contains(all, "sk-") || strings.Contains(all, "shouldnotappear") {
		t.Fatalf("diagnostics leak a key:\n%s", all)
	}
	if !strings.Contains(files["config-summary.json"], "desktop-model.yaml") || !strings.Contains(files["versions.txt"], "desktop: v1") {
		t.Fatalf("summary incomplete: %s %s", files["config-summary.json"], files["versions.txt"])
	}
}

func TestParseDesktopRequest(t *testing.T) {
	ok := []string{
		`{"id":1,"action":"status"}`,
		`{"id":2,"action":"auto-login"}`,
		`{"id":3,"action":"notify","title":"任务完成","body":"修好了","tag":"task:01H"}`,
		`{"id":4,"action":"badge","count":3}`,
		`{"id":5,"action":"badge"}`,
		`{"id":6,"action":"open-path","kind":"project","project":"p_01"}`,
		`{"id":7,"action":"open-path","kind":"result","project":"01HZX"}`,
		`{"id":8,"action":"pick-folder"}`,
		`{"id":9,"action":"pick-bind","project":"p1","pick":"0123456789abcdef0123456789abcdef"}`,
		`{"id":10,"action":"export-diagnostics"}`,
		`{"id":11,"action":"auto-bind","project":"p1"}`,
	}
	for _, m := range ok {
		if _, valid := parseDesktopRequest(desktopPrefix + m); !valid {
			t.Errorf("rejected %s", m)
		}
	}
	bad := []string{
		`{"id":0,"action":"status"}`,
		`{"id":1,"action":"status","extra":1}`,
		`{"id":1,"action":"status"}{"id":2}`,
		`{"id":1,"action":"notify","title":""}`,
		`{"id":1,"action":"notify","title":"x","tag":"a b"}`,
		`{"id":1,"action":"notify","title":"` + strings.Repeat("长", 121) + `"}`,
		`{"id":1,"action":"notify","title":"x","project":"p"}`,
		`{"id":1,"action":"badge","count":-1}`,
		`{"id":1,"action":"open-path","kind":"file","project":"p"}`,
		`{"id":1,"action":"open-path","kind":"project","project":"/etc"}`,
		`{"id":1,"action":"open-path","kind":"project","project":"../x"}`,
		`{"id":1,"action":"open-path","kind":"project"}`,
		`{"id":1,"action":"pick-bind","project":"p","pick":"short"}`,
		`{"id":1,"action":"status","title":"x"}`,
		`{"id":1,"action":"shell"}`,
		`{"id":1,"action":"unlock","code":"12345678"}`,
	}
	for _, m := range bad {
		if _, valid := parseDesktopRequest(desktopPrefix + m); valid {
			t.Errorf("accepted %s", m)
		}
	}
	if _, valid := parseDesktopRequest(`{"id":1,"action":"status"}`); valid {
		t.Error("accepted a message without the prefix")
	}
	if _, valid := parseDesktopRequest(desktopPrefix + `{"id":1,"action":"notify","title":"x","body":"` + strings.Repeat("a", maxDesktopMessage) + `"}`); valid {
		t.Error("accepted an oversized message")
	}
}

func TestAutoLoginLimit(t *testing.T) {
	d := &desktopWorkspace{hub: &LocalHub{}, prefs: openPrefs(t.TempDir())}
	now := time.Now()
	for i := range autoLoginLimit {
		if err := d.allowAutoLogin(now); err != nil {
			t.Fatalf("grant %d refused: %v", i, err)
		}
	}
	if d.allowAutoLogin(now) == nil {
		t.Fatal("unbounded silent grants")
	}
	if err := d.allowAutoLogin(now.Add(autoLoginWindow)); err != nil {
		t.Fatalf("not renewed after the session lifetime: %v", err)
	}
	// A new Hub run starts a new allowance.
	d.hub.pipe = newSandboxPipe(nil)
	if err := d.allowAutoLogin(now.Add(autoLoginWindow)); err != nil {
		t.Fatalf("new run refused: %v", err)
	}
	_ = d.prefs.update(func(p *desktopPrefs) { p.RequireTouchID = true })
	d.hub.pipe = newSandboxPipe(nil)
	if d.allowAutoLogin(now.Add(2*autoLoginWindow)) == nil {
		t.Fatal("silent login despite the Touch ID preference")
	}
}

func TestImageSourceValidation(t *testing.T) {
	good := imageSource{URL: "https://github.com/x/y/releases/download/v1/image.tar", SHA256: strings.Repeat("ab", 32)}
	if err := good.validate(); err != nil {
		t.Fatal(err)
	}
	for _, s := range []imageSource{
		{URL: "http://example.com/image.tar"},
		{URL: "https://user:pw@example.com/image.tar"},
		{URL: "https://example.com/image.tar", SHA256: "abc"},
		{URL: "file:///tmp/image.tar"},
	} {
		if s.validate() == nil {
			t.Errorf("accepted %+v", s)
		}
	}
}
