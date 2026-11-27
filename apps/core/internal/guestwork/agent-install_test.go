//go:build darwin || linux

package guestwork

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

const fakeInitializeHelper = `#!/bin/sh
set -eu
case "$0" in */fake.new/bin/helper) ;; *) exit 3;; esac
[ "$*" = acp ] && [ "$PWD" = "$HOME" ] && [ -z "${OPENAI_API_KEY:-}" ]
IFS= read -r request
case "$request" in
  *'"method": "initialize"'*'"protocolVersion": 1'*) ;;
  *) exit 4;;
esac
`

const fakeInitializeOK = `printf '%s\n' '{"jsonrpc":"2.0","method":"log","params":{}}' '{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":1}}'
`

func fakeNPMInstaller(t *testing.T) (Agent, string, func(string), func(string) ([]byte, error)) {
	t.Helper()
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("workstation installer uses Python 3")
	}
	dir := t.TempDir()
	// The actual Guest installer runs the probe with an unprivileged UID.
	if os.Geteuid() == 0 {
		for _, p := range []string{filepath.Dir(dir), dir} {
			if err := os.Chmod(p, 0o755); err != nil {
				t.Fatal(err)
			}
		}
	}
	tools, root := filepath.Join(dir, "fake tools"), filepath.Join(dir, "agent root")
	if err := os.Mkdir(tools, 0o755); err != nil {
		t.Fatal(err)
	}
	const npm = `#!/bin/sh
set -eu
[ "$1" = install ] && [ -z "${OPENAI_API_KEY:-}" ]
while [ "$1" != --prefix ]; do shift; done
prefix=$2
case "$prefix" in */fake.new) ;; *) exit 5;; esac
[ ! -e "$prefix/bin/helper" ]
mkdir -p "$prefix/bin" "$prefix/lib"
cp "$(dirname "$0")/helper-source" "$prefix/lib/helper"
chmod 755 "$prefix/lib/helper"
ln -s ../lib/helper "$prefix/bin/helper"
mkdir -p "$prefix/lib/node_modules/fake"
printf '%s\n' '{"name":"fake","version":"1.0.0"}' > "$prefix/lib/node_modules/fake/package.json"
`
	if err := os.WriteFile(filepath.Join(tools, "npm"), []byte(npm), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", tools+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("OPENAI_API_KEY", "test-only-value-not-for-the-probe")
	a := Agent{ID: "fake", Check: AgentRoot + "/fake/bin/helper", ACP: []string{AgentRoot + "/fake/bin/helper", "acp"}, npmPackages: []string{"fake@1.0.0"}}
	fixture := func(body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(tools, "helper-source"), []byte(fakeInitializeHelper+body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	run := func(script string) ([]byte, error) {
		return exec.CommandContext(t.Context(), "/bin/sh", "-c", script).CombinedOutput()
	}
	return a, root, fixture, run
}

func TestNPMInstallProbesStagesPublishesAndChecksBinarySize(t *testing.T) {
	a, root, fixture, run := fakeNPMInstaller(t)
	final, stage := filepath.Join(root, a.ID), filepath.Join(root, a.ID+".new")
	status := func(installed, repair []string) {
		t.Helper()
		out, err := run(installStatusCommand(root, []Agent{a}))
		var got InstallStatus
		if err != nil || json.Unmarshal(out, &got) != nil || !slices.Equal(got.Installed, installed) || !slices.Equal(got.NeedsReinstall, repair) {
			t.Fatalf("installation status: %s (%v)", out, err)
		}
	}
	status(nil, nil)
	for i, helper := range []string{fakeInitializeOK, fakeInitializeOK + "# updated build\n"} {
		fixture(helper)
		if out, err := run(a.npmInstall(root, installProbeTimeout)); err != nil {
			t.Fatalf("install %d: %v\n%s", i, err, out)
		}
		if _, err := os.Lstat(stage); !os.IsNotExist(err) {
			t.Fatalf("stage was not removed: %v", err)
		}
		record, err := os.ReadFile(filepath.Join(final, ".sous-binary-size"))
		if err != nil || string(record) != strconv.Itoa(len(fakeInitializeHelper+helper))+"\n" {
			t.Fatalf("record did not size the executable behind the link: %q %v", record, err)
		}
		status([]string{a.ID}, nil)
	}
	if err := os.Truncate(filepath.Join(final, "lib", "helper"), 6); err != nil {
		t.Fatal(err)
	}
	status(nil, []string{a.ID})
	if err := os.Remove(filepath.Join(final, ".sous-binary-size")); err != nil {
		t.Fatal(err)
	}
	status(nil, []string{a.ID})
}

func TestNPMInstallReusesOnlyMatchingPinnedCopy(t *testing.T) {
	a, root, fixture, run := fakeNPMInstaller(t)
	a.Version, a.verifiedPackage = "1.0.0", "fake"
	final := filepath.Join(root, a.ID)
	launcher := filepath.Join(final, "lib", "helper")
	manifest := filepath.Join(final, "lib", "node_modules", "fake", "package.json")
	install := func(t *testing.T) {
		t.Helper()
		if out, err := run(a.npmInstall(root, installProbeTimeout)); err != nil {
			t.Fatalf("install: %v\n%s", err, out)
		}
	}
	status := func(t *testing.T, installed, repair []string) {
		t.Helper()
		out, err := run(installStatusCommand(root, []Agent{a}))
		var got InstallStatus
		if err != nil || json.Unmarshal(out, &got) != nil || !slices.Equal(got.Installed, installed) || !slices.Equal(got.NeedsReinstall, repair) {
			t.Fatalf("installation status: %s (%v)", out, err)
		}
	}
	fixture(fakeInitializeOK)
	install(t)
	// An npm invocation would stage a helper whose probe fails.
	fixture("exit 7\n")
	install(t)
	status(t, []string{a.ID}, nil)

	for _, tc := range []struct {
		name      string
		breakCopy func() error
	}{
		{"version mismatch", func() error { return os.WriteFile(manifest, []byte(`{"name":"fake","version":"0.9.0"}`), 0o644) }},
		{"missing size record", func() error { return os.Remove(filepath.Join(final, ".sous-binary-size")) }},
		{"truncated executable", func() error { return os.Truncate(launcher, 6) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.breakCopy(); err != nil {
				t.Fatal(err)
			}
			status(t, nil, []string{a.ID})
			fixture(fakeInitializeOK + "# replacement\n")
			install(t)
			status(t, []string{a.ID}, nil)
			if got, err := os.ReadFile(launcher); err != nil || string(got) != fakeInitializeHelper+fakeInitializeOK+"# replacement\n" {
				t.Fatalf("expected staged replacement, got %q (%v)", got, err)
			}
		})
	}
}

func TestCodexInstallRequiresBothExactVersionPins(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("workstation installer uses Python 3")
	}
	a, _ := AgentByID("codex")
	if !slices.Equal(a.npmPackages, []string{codexPackage + "@" + CodexAdapterVersion, codexCLIPackage + "@" + CodexCLIVersion}) {
		t.Fatalf("unpinned Codex install: %v", a.npmPackages)
	}
	root := t.TempDir()
	dir := filepath.Join(root, a.ID)
	write := func(name, body string) {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	launcher := "lib/node_modules/" + codexCLIPackage + "/bin/codex.js"
	adapterManifest := "lib/node_modules/" + codexPackage + "/package.json"
	cliManifest := "lib/node_modules/" + codexCLIPackage + "/package.json"
	manifest := func(name, version string) string {
		b, _ := json.Marshal(map[string]string{"name": name, "version": version})
		return string(b)
	}
	write("bin/codex-acp", "test\n")
	write(".sous-binary-size", "5\n")
	write(launcher, "test launcher\n")
	if err := os.Symlink("../"+launcher, filepath.Join(dir, "bin", "codex")); err != nil {
		t.Fatal(err)
	}
	write(adapterManifest, manifest(codexPackage, CodexAdapterVersion))
	write(cliManifest, manifest(codexCLIPackage, CodexCLIVersion))
	status := func(wantOK bool) {
		t.Helper()
		out, err := exec.CommandContext(t.Context(), "/bin/sh", "-c", installStatusCommand(root, []Agent{a})).CombinedOutput()
		var got InstallStatus
		if err != nil || json.Unmarshal(out, &got) != nil || slices.Contains(got.Installed, a.ID) != wantOK || slices.Contains(got.NeedsReinstall, a.ID) == wantOK {
			t.Fatalf("install status: %s (%v), expected ok=%v", out, err, wantOK)
		}
	}
	status(true)
	write(cliManifest, manifest(codexCLIPackage, "0.171.1"))
	status(false)
	write(cliManifest, manifest(codexCLIPackage, CodexCLIVersion))
	write(adapterManifest, manifest(codexPackage, "2.10.1"))
	status(false)
}

func TestNPMInstallProbeRetainsBoundedRedactedStderr(t *testing.T) {
	a, root, fixture, run := fakeNPMInstaller(t)
	fixture(`printf '%s\n' 'useful failure marker' 'OPENAI_API_KEY=never-display-this' 'Authorization: Bearer fake-bearer-secret' 'config /Users/private/With Space/secret.json' 'path C:\Users\private\repo' >&2
/usr/bin/yes extra-diagnostic | /usr/bin/head -n 10000 >&2
exit 8
`)
	out, err := run(a.npmInstall(root, 5*time.Second))
	text := string(out)
	if err == nil || !strings.Contains(text, "ACP initialize 探测失败") || !strings.Contains(text, "useful failure marker") || !strings.Contains(text, "<路径>") || len(out) > 1250 {
		t.Fatalf("missing or oversized failure diagnostic: %v, %q", err, text)
	}
	for _, secret := range []string{"never-display-this", "fake-bearer-secret", "/Users/private", "With Space", `C:\Users\private`} {
		if strings.Contains(text, secret) {
			t.Fatalf("unredacted diagnostic: %q", text)
		}
	}
}

func TestNPMInstallRejectedProbeKeepsOriginal(t *testing.T) {
	a, root, fixture, run := fakeNPMInstaller(t)
	final, stage := filepath.Join(root, a.ID), filepath.Join(root, a.ID+".new")
	fixture(fakeInitializeOK)
	if out, err := run(a.npmInstall(root, installProbeTimeout)); err != nil {
		t.Fatalf("prepare original install: %v\n%s", err, out)
	}
	paths := []string{"lib/helper", ".sous-binary-size"}
	originals := make([]string, len(paths))
	for i, p := range paths {
		b, err := os.ReadFile(filepath.Join(final, p))
		if err != nil {
			t.Fatal(err)
		}
		originals[i] = string(b)
	}
	for _, tc := range []struct {
		name, response, message string
		timeout                 time.Duration
	}{
		{"wrong id", `printf '%s\n' '{"jsonrpc":"2.0","id":2,"result":{"protocolVersion":1}}'`, "响应无效", installProbeTimeout},
		{"wrong protocol", `printf '%s\n' '{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":2}}'`, "响应无效", installProbeTimeout},
		{"process exits", "exit 8", "未返回有效响应", installProbeTimeout},
		{"timeout", "exec sleep 60", "探测超时", time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture(tc.response + "\n")
			if out, err := run(a.npmInstall(root, tc.timeout)); err == nil || !strings.Contains(string(out), tc.message) {
				t.Fatalf("invalid probe was not refused: %v\n%s", err, out)
			}
			if _, err := os.Lstat(stage); !os.IsNotExist(err) {
				t.Fatalf("failed staging tree was not removed: %v", err)
			}
			for i, p := range paths {
				if b, err := os.ReadFile(filepath.Join(final, p)); err != nil || string(b) != originals[i] {
					t.Fatalf("failed check changed existing install %s: %v", p, err)
				}
			}
		})
	}
}
