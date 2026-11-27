//go:build cgo

package localrun

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	msb "github.com/superradcompany/microsandbox/sdk/go"
)

func TestPrivateCopyOnlyImportsExactToolchainFile(t *testing.T) {
	spec, _ := verifyCopyFixture(t)
	if err := os.Mkdir(filepath.Join(spec.Source, ".sous"), 0o700); err != nil {
		t.Fatal(err)
	}
	putCopyFile(t, spec.Source, ".sous/toolchains", "go 1.27.4\n")
	putCopyFile(t, spec.Source, ".sous/secret", "never copy this\n")
	agentCopyGit(t, spec.Source, "add", ".sous")
	agentCopyGit(t, spec.Source, "commit", "-qm", "declaration and excluded sibling")
	spec.Agent, spec.Mode, spec.TargetRef = "scopefilter", AgentCopyGitWrite, "refs/heads/main"
	spec.BaseOID = agentCopyGit(t, spec.Source, "rev-parse", "HEAD")
	a, err := PrepareAgentCopy(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := declaredToolchains(a, false); err != nil || len(got) != 1 || got[0].name != "go" {
		t.Fatalf("declaration not imported from baseline: %v, %v", got, err)
	}
	if _, err := os.Lstat(filepath.Join(a.work, ".sous", "secret")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("excluded sibling entered the copy: %v", err)
	}
	putCopyFile(t, a.work, ".sous/toolchains", "node 22.12.0\n")
	if got, err := declaredToolchains(a, false); err != nil || len(got) != 1 || got[0].name != "go" {
		t.Fatalf("working-copy edit changed immutable admission: %v, %v", got, err)
	}
	if _, err := a.Checkpoint(t.Context()); err == nil || !strings.Contains(err.Error(), "only the host project") {
		t.Fatalf("working-copy edit became delivery evidence: %v", err)
	}
	if err := os.Remove(filepath.Join(spec.Source, ".sous/toolchains")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("secret", filepath.Join(spec.Source, ".sous/toolchains")); err != nil {
		t.Fatal(err)
	}
	agentCopyGit(t, spec.Source, "add", ".sous/toolchains")
	agentCopyGit(t, spec.Source, "commit", "-qm", "invalid declaration symlink")
	spec.Agent = "scopeinvalid"
	spec.BaseOID = agentCopyGit(t, spec.Source, "rev-parse", "HEAD")
	if _, err := PrepareAgentCopy(t.Context(), spec); err == nil || !strings.Contains(err.Error(), "invalid private project toolchain declaration") {
		t.Fatalf("declaration symlink accepted: %v", err)
	}
}

func TestLiveScopedToolchainRecovery(t *testing.T) {
	if os.Getenv("SOUS_TEST_WORKSTATION") != "1" || os.Getenv("SOUS_TEST_TOOLCHAIN_DOWNLOAD") != "1" || os.Getenv("SOUS_TEST_DRIVER") == "" {
		t.Skip("requires the pinned workstation image, Guest driver and upstream archive")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	spec, _ := verifyCopyFixture(t)
	if err := os.Mkdir(filepath.Join(spec.Source, ".sous"), 0o700); err != nil {
		t.Fatal(err)
	}
	putCopyFile(t, spec.Source, ".sous/toolchains", "go 1.27.4\n")
	agentCopyGit(t, spec.Source, "add", ".sous/toolchains")
	agentCopyGit(t, spec.Source, "commit", "-qm", "declare toolchain")
	tree := agentCopyGit(t, spec.Source, "rev-parse", "HEAD^{tree}")
	spec.Agent, spec.Mode, spec.TargetRef = "scopeone", AgentCopyGitWrite, "refs/heads/main"
	spec.BaseOID = agentCopyGit(t, spec.Source, "rev-parse", "HEAD")
	home, err := os.MkdirTemp("/private/tmp", "sous-scope-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(home) })
	w := Workstation{Home: home, Projects: filepath.Join(spec.Home, "projects"), Driver: os.Getenv("SOUS_TEST_DRIVER"),
		RuntimePath: os.Getenv("MSB_PATH"), FirmwarePath: os.Getenv("MSB_LIBKRUNFW_PATH"), ImageArchive: os.Getenv("SOUS_TEST_HELPER_IMAGE")}
	verify := spec
	verify.Agent, verify.TargetRef, verify.BaseOID = "verifytools", "", ""
	const command = `set -eu
[ "$(command -v go)" = /sous/toolchains/go-1.27.4/bin/go ]
[ "$(ls -A /sous/toolchains)" = go-1.27.4 ]
[ ! -e /sous/readonly ]
[ ! -e /opt/sous/driver/sous-execution-agent ]
go version`
	if receipt, err := w.VerifyAgentTree(ctx, verify, tree, AgentVerifyPolicy{Command: command, Version: 1, Timeout: 10 * time.Second}); err != nil || receipt.ExitCode != 0 {
		t.Fatalf("declared prospective verification: %+v, %v", receipt, err)
	}
	x, err := w.OpenAgentWorkspace(ctx, spec, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer x.Release()
	binding, baseline := x.s.scoped, x.Copy.Baseline()
	t.Cleanup(func() {
		clean, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if h, err := msb.GetSandbox(clean, binding.Name); err == nil && h.ID() == binding.ID {
			_ = h.Destroy(clean, msb.WithDestroyForce())
		}
	})
	if !binding.valid() || binding.binPath() != "/sous/toolchains/go-1.27.4/bin" {
		t.Fatalf("bad retained binding: %+v", binding)
	}
	if code, out, err := x.Verify(ctx, `set -eu; [ "$(command -v go)" = /sous/toolchains/go-1.27.4/bin/go ]; go version`); err != nil || code != 0 || !strings.Contains(string(out), "go1.27.4 linux/arm64") {
		t.Fatalf("declared execution PATH: exit=%d err=%v out=%s", code, err, out)
	}
	x.Release() // the previous host runner releases its handle without sealing
	if err := w.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	retained, err := msb.GetSandbox(ctx, binding.Name)
	if err != nil || retained.ID() != binding.ID || retained.Status() != msb.SandboxStatusRunning {
		t.Fatalf("workstation shutdown lost the original toolchain Guest: %v", err)
	}
	if err := w.FenceAgentWorkspace(ctx, spec, baseline); err != nil {
		t.Fatalf("reattach to original Guest and fence: %v", err)
	}
	x, err = w.OpenAgentWorkspace(ctx, spec, &baseline)
	if err != nil {
		t.Fatalf("resume with bound Guest: %v", err)
	}
	defer x.Release()
	if x.s.scoped != binding {
		t.Fatal("resume substituted a different Guest")
	}
	if err := x.s.Box.Destroy(ctx, msb.WithDestroyForce()); err != nil {
		t.Fatal(err)
	}
	x.Release()
	if err := w.FenceAgentWorkspace(ctx, spec, baseline); !errors.Is(err, ErrAgentFenceUnproven) {
		t.Fatalf("lost Guest did not fail closed: %v", err)
	}
	if _, err := msb.GetSandbox(ctx, binding.Name); !msb.IsKind(err, msb.ErrSandboxNotFound) {
		t.Fatalf("fence recreated the original name or lost proof: %v", err)
	}
}
