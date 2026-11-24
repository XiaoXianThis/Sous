package provider

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestLiveCodexThroughTranslator runs the real Codex CLI against the
// translator in front of a real Chat Completions model. Opt-in:
// SOUS_TEST_LIVE_CODEX=<chat completions base URL> (for example a local
// llama-server at http://127.0.0.1:18181/v1) and SOUS_TEST_LIVE_MODEL.
func TestLiveCodexThroughTranslator(t *testing.T) {
	base := os.Getenv("SOUS_TEST_LIVE_CODEX")
	if base == "" {
		t.Skip("set SOUS_TEST_LIVE_CODEX to a chat completions base URL")
	}
	codex, err := exec.LookPath("codex")
	if err != nil {
		t.Skip("codex not installed")
	}
	model := os.Getenv("SOUS_TEST_LIVE_MODEL")
	p, err := New(Config{Name: "live", Kind: "openai-chat", BaseURL: base, APIKey: "none"})
	if err != nil {
		t.Fatal(err)
	}
	logf, _ := os.Create(filepath.Join(t.TempDir(), "requests.log"))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		logf.Write(append([]byte(r.URL.Path+" "), append(body, '\n')...))
		out := ServeHTTPBody(r.Context(), p, model, "", r.URL.Path, body, ServeLimits{MaxTokens: 4096})
		w.Header().Set("Content-Type", out.ContentType)
		w.WriteHeader(out.Status)
		w.Write(out.Body)
	}))
	defer srv.Close()
	repo := t.TempDir()
	run := func(args ...string) {
		c := exec.Command(args[0], args[1:]...)
		c.Dir = repo
		if b, err := c.CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", args, b)
		}
	}
	os.WriteFile(filepath.Join(repo, "add.sh"), []byte("add() { echo $(( $1 - $2 )); }\n"), 0o644)
	os.WriteFile(filepath.Join(repo, "test.sh"), []byte("#!/bin/sh\n. ./add.sh\n[ \"$(add 2 3)\" = 5 ] && echo PASS || { echo FAIL; exit 1; }\n"), 0o755)
	run("git", "init", "-q", "-b", "main")
	run("git", "-c", "user.name=t", "-c", "user.email=t@t", "add", ".")
	run("git", "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-qm", "init")
	home := t.TempDir()
	cfg := "model = \"" + model + "\"\nmodel_provider = \"sous\"\napproval_policy = \"never\"\nsandbox_mode = \"danger-full-access\"\n[model_providers.sous]\nname = \"Sous\"\nbase_url = \"" + srv.URL + "/v1\"\nwire_api = \"responses\"\n"
	os.WriteFile(filepath.Join(home, "config.toml"), []byte(cfg), 0o600)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	last := filepath.Join(home, "last.txt")
	c := exec.CommandContext(ctx, codex, "exec", "--json", "--skip-git-repo-check", "--dangerously-bypass-approvals-and-sandbox", "-C", repo, "--output-last-message", last,
		"The test ./test.sh fails. Fix add.sh so that ./test.sh passes, run ./test.sh to confirm, then stop.")
	c.Env = append(os.Environ(), "CODEX_HOME="+home)
	out, err := c.CombinedOutput()
	t.Logf("codex: %v\n%s", err, tail(string(out), 3000))
	check := exec.Command("sh", "./test.sh")
	check.Dir = repo
	res, _ := check.CombinedOutput()
	if !strings.Contains(string(res), "PASS") {
		t.Fatalf("test still failing: %s", res)
	}
}

func tail(s string, n int) string {
	if len(s) > n {
		return s[len(s)-n:]
	}
	return s
}
