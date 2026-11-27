//go:build cgo

package localrun

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReworkActivationPrerequisitesDoNotMount(t *testing.T) {
	ctx := t.Context()
	spec := agentCopyTestRepo(t)
	baseline, err := ResolveAgentCopyPin(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	spec.PhysicalKey = baseline.PhysicalKey
	old, err := PrepareAgentCopy(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	putCopyFile(t, old.work, "a.txt", "old result\n")
	point, err := old.Checkpoint(ctx)
	if err != nil {
		t.Fatal(err)
	}
	const branch = "refs/heads/sous/fixture"
	agentCopyGit(t, spec.Source, "switch", "-c", "sous/fixture")
	putCopyFile(t, spec.Source, "a.txt", "old result\n")
	agentCopyGit(t, spec.Source, "commit", "-qam", "source candidate")
	candidate := agentCopyGit(t, spec.Source, "rev-parse", "HEAD")
	agentCopyGit(t, spec.Source, "switch", "main")
	target := agentCopyGit(t, spec.Source, "rev-parse", "HEAD")
	tree := agentCopyGit(t, spec.Source, "merge-tree", "--write-tree", target, candidate)
	input := agentCopyGit(t, spec.Source, "commit-tree", tree, "-p", target, "-p", candidate, "-m", "clean input")
	pin := AgentReworkCopyPin{IntentSeq: 21, RuntimeEpoch: 2, LeaseID: "new-lease", OldBaseline: old.Baseline(), OldCheckpointDigest: point.ManifestDigest,
		TargetOID: target, SourceCandidateOID: candidate, InputOID: input, InputTreeOID: tree}
	prepared, err := StageAgentReworkCopy(ctx, spec, pin)
	if err != nil {
		t.Fatal(err)
	}
	w := Workstation{Home: spec.Home, Projects: filepath.Join(spec.Home, "projects")}
	check := func() error { return w.CheckAgentReworkActivation(ctx, spec, prepared, branch) }
	marker := filepath.Join(w.Home, ".ws-session-"+agentGuestUser(spec.Project, spec.Agent))
	if err := check(); !errors.Is(err, ErrAgentFenceUnproven) {
		t.Fatalf("missing old fence was accepted: %v", err)
	}
	fence := old.fenceRecord("10101010-1010-1010-1010-101010101010", "active")
	write := func() {
		t.Helper()
		if err := writeAgentFence(marker, fence); err != nil {
			t.Fatal(err)
		}
	}
	write()
	if err := check(); !errors.Is(err, ErrAgentFenceUnproven) {
		t.Fatalf("undrained copy was accepted: %v", err)
	}
	fence.Phase = "drained"
	fence.Guest = scopedGuestBinding{Name: scopedGuestPrefix + strings.Repeat("a", 24), ID: "scoped-id", Config: strings.Repeat("b", 64), Tools: toolchainPins[0].key()}
	write()
	if err := check(); !errors.Is(err, ErrAgentFenceUnproven) || !strings.Contains(err.Error(), "dedicated Guest") {
		t.Fatalf("static dedicated Guest binding was not refused: %v", err)
	}
	fence.Guest = scopedGuestBinding{}
	write()
	if err := check(); err != nil {
		t.Fatal(err)
	}
	if got, err := readAgentFence(marker); err != nil || got != fence {
		t.Fatalf("read-only check changed the drain fence: %+v (%v)", got, err)
	}
	if got, err := os.ReadFile(filepath.Join(old.work, "a.txt")); err != nil || string(got) != "old result\n" {
		t.Fatalf("retained work changed: %q (%v)", got, err)
	}
	agentCopyGit(t, spec.Source, "update-ref", branch, target, candidate)
	if err := check(); !errors.Is(err, ErrAgentCopyPinDrift) {
		t.Fatalf("changed candidate ref was accepted: %v", err)
	}
}
