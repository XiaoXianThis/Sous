//go:build cgo

package localrun

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func verifyCopyFixture(t *testing.T) (AgentCopySpec, string) {
	t.Helper()
	src := realTemp(t)
	agentCopyGit(t, src, "init", "--initial-branch=main", "-q")
	putCopyFile(t, src, "a.txt", "old\n")
	agentCopyGit(t, src, "add", ".")
	agentCopyGit(t, src, "commit", "-qm", "old")
	putCopyFile(t, src, "a.txt", "tree-only\n")
	agentCopyGit(t, src, "add", ".")
	tree := agentCopyGit(t, src, "write-tree")
	putCopyFile(t, src, "a.txt", "dirty checkout\n")
	putCopyFile(t, src, "untracked.txt", "not in the tree\n")
	id, err := IdentifySource(src)
	if err != nil {
		t.Fatal(err)
	}
	key, git, err := ProjectPhysicalKey(t.Context(), src, id)
	if err != nil || !git {
		t.Fatalf("cannot pin Git fixture: %v", err)
	}
	return AgentCopySpec{Home: realTemp(t), Project: "fixture", Agent: "verifyone", Source: src, SourceIdentity: id, PhysicalKey: key}, tree
}

func TestPrepareVerificationCopyRefusesPartialTree(t *testing.T) {
	spec, tree := verifyCopyFixture(t)
	spec.Mode = agentCopyVerify
	commit := agentCopyGit(t, spec.Source, "rev-parse", "HEAD")
	if _, err := prepareAgentVerifyCopy(t.Context(), spec, commit); !errors.Is(err, ErrAgentVerifyUnproven) {
		t.Fatalf("used a commit instead of the pinned tree: %v", err)
	}
	if err := os.Symlink("a.txt", filepath.Join(spec.Source, "link")); err != nil {
		t.Fatal(err)
	}
	agentCopyGit(t, spec.Source, "add", "link")
	unsafe := agentCopyGit(t, spec.Source, "write-tree")
	if _, err := prepareAgentVerifyCopy(t.Context(), spec, unsafe); !errors.Is(err, ErrAgentVerifyUnproven) {
		t.Fatalf("accepted a partial checkout of a tree with a symlink: %v", err)
	}
	a, err := prepareAgentVerifyCopy(t.Context(), spec, tree)
	if err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(filepath.Join(a.work, "a.txt"))
	if err != nil || string(body) != "tree-only\n" || a.Baseline().BaseOID != tree {
		t.Fatalf("materialized the wrong content: %q, %v", body, err)
	}
	if files, err := os.ReadDir(a.work); err != nil || len(files) != 1 {
		t.Fatalf("materialized non-tree content: %+v, %v", files, err)
	}
}

func TestLiveProspectiveTreeVerification(t *testing.T) {
	if os.Getenv("SOUS_TEST_WORKSTATION") != "1" {
		t.Skip("requires the local offline workstation image")
	}
	spec, tree := verifyCopyFixture(t)
	home, err := os.MkdirTemp("/private/tmp", "sous-verify-")
	if err != nil {
		t.Fatal(err)
	}
	w := Workstation{Home: home, RuntimePath: os.Getenv("MSB_PATH"), FirmwarePath: os.Getenv("MSB_LIBKRUNFW_PATH"),
		ImageArchive: os.Getenv("SOUS_TEST_HELPER_IMAGE"), Projects: filepath.Join(spec.Home, "projects"), Network: NetworkLimited}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
		defer cancel()
		if err := w.Stop(ctx); err != nil {
			t.Errorf("could not stop the verification fixture: %v", err)
			return
		}
		if err := os.RemoveAll(home); err != nil {
			t.Error(err)
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	command := `set -eu; [ "$(id -u)" -ge 1000 ]; [ "$CI" = 1 ]; [ ! -e .git ]; [ ! -e untracked.txt ]; [ ! -e /opt/sous/driver/sous-execution-agent ]; grep -qx tree-only a.txt; printf 'changed in sandbox\n' >a.txt; sleep 90 </dev/null >/dev/null 2>&1 &`
	policy := AgentVerifyPolicy{Command: command, Version: 9, Timeout: 10 * time.Second}
	r, err := w.VerifyAgentTree(ctx, spec, tree, policy)
	if err != nil || r.Binding != policy.Binding(tree) || r.ExitCode != 0 {
		t.Fatalf("isolated verification = %+v, %v", r, err)
	}
	body, err := os.ReadFile(filepath.Join(spec.Source, "a.txt"))
	if err != nil || string(body) != "dirty checkout\n" {
		t.Fatalf("verification changed the original: %q, %v", body, err)
	}
	spec.Agent = "verifytwo"
	policy.Command = `printf '0\n'; exit 125`
	r, err = w.VerifyAgentTree(ctx, spec, tree, policy)
	if err != nil || r.Binding != policy.Binding(tree) || r.ExitCode != 125 {
		t.Fatalf("failed command did not produce a bound failure: %+v, %v", r, err)
	}

	// The image ships Go, so a Go acceptance command runs offline in the Guest.
	spec.Agent = "verifygo"
	policy.Command = `set -eu; export GOTOOLCHAIN=local GOFLAGS=-mod=mod GOCACHE="$(mktemp -d)"; m="$(mktemp -d)"; cd "$m"; go version | grep -q 'go1.27.4 linux/arm64'; printf 'module probe\n\ngo 1.27\n' >go.mod; printf 'package probe\n\nimport "testing"\n\nfunc TestProbe(t *testing.T) {}\n' >probe_test.go; go test ./...`
	policy.Timeout = time.Minute
	r, err = w.VerifyAgentTree(ctx, spec, tree, policy)
	if err != nil || r.Binding != policy.Binding(tree) || r.ExitCode != 0 {
		t.Fatalf("go test did not run in the Guest: %+v, %v", r, err)
	}

	// Leave a live verification scope as if the host lost its runner before
	// drain. Startup must connect to the original Guest and reap that scope.
	spec.Agent, spec.Mode = "verifyinterrupted", agentCopyVerify
	x, err := w.openAgentWorkspace(ctx, spec, nil, tree)
	if err != nil {
		t.Fatal(err)
	}
	defer x.Release()
	k, err := x.prepareVerificationScope(ctx)
	if err != nil {
		t.Fatal(err)
	}
	argv := append([]string{quotaPython}, k.args("verify", `sleep 90 </dev/null >/dev/null 2>&1 & echo $! >tool-pid`)...)
	if code, err := x.s.Stream(ctx, "root", x.cwd, map[string]string{"HOME": x.home}, argv, nil, nil, 10*time.Second); code != 0 || err != nil {
		t.Fatalf("cannot start orphan fixture: %d, %v", code, err)
	}
	if _, err := os.Stat(filepath.Join(x.Copy.work, "tool-pid")); err != nil {
		t.Fatal(err)
	}
	x.Release()
	if err := w.FenceAgentVerifications(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(x.Copy.work); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("recovered copy was not retired: %v", err)
	}
	if err := w.FenceAgentVerifications(ctx); err != nil {
		t.Fatalf("startup fence is not repeatable: %v", err)
	}
}
