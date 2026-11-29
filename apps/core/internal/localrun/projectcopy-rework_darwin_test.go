package localrun

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestReworkPrivateCopyStagesWithoutReplacingRetainedCopy(t *testing.T) {
	ctx := t.Context()
	spec := agentCopyTestRepo(t)
	base, err := ResolveAgentCopyPin(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	spec.PhysicalKey = base.PhysicalKey
	old, err := PrepareAgentCopy(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	putCopyFile(t, old.work, "a.txt", "original candidate\n")
	point, err := old.Checkpoint(ctx)
	if err != nil {
		t.Fatal(err)
	}
	agentCopyGit(t, spec.Source, "switch", "-c", "sous/fixture")
	putCopyFile(t, spec.Source, "a.txt", "original candidate\n")
	agentCopyGit(t, spec.Source, "commit", "-qam", "candidate")
	candidate := agentCopyGit(t, spec.Source, "rev-parse", "HEAD")
	agentCopyGit(t, spec.Source, "switch", "main")
	putCopyFile(t, spec.Source, "new.txt", "target-only content\n")
	agentCopyGit(t, spec.Source, "add", "new.txt")
	agentCopyGit(t, spec.Source, "commit", "-qm", "target advanced")
	target := agentCopyGit(t, spec.Source, "rev-parse", "HEAD")
	tree := agentCopyGit(t, spec.Source, "merge-tree", "--write-tree", target, candidate)
	input := agentCopyGit(t, spec.Source, "commit-tree", tree, "-p", target, "-p", candidate, "-m", "clean input")
	pin := AgentReworkCopyPin{IntentSeq: 11, RuntimeEpoch: 2, LeaseID: "new-lease", OldBaseline: old.Baseline(), OldCheckpointDigest: point.ManifestDigest,
		TargetOID: target, SourceCandidateOID: candidate, InputOID: input, InputTreeOID: tree}
	_, where, err := reworkCopyPaths(spec, pin)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(where, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := ObserveAgentReworkCopy(ctx, spec, pin); !errors.Is(err, ErrAgentCopyPinDrift) {
		t.Fatalf("partial stage observed: %v", err)
	}
	if _, err := StageAgentReworkCopy(ctx, spec, pin); err == nil {
		t.Fatal("overwrote incomplete generation")
	}
	if err := os.Remove(where); err != nil {
		t.Fatal(err)
	}
	prepared, err := StageAgentReworkCopy(ctx, spec, pin)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := ObserveAgentReworkCopy(ctx, spec, pin); err != nil || got != prepared {
		t.Fatalf("staged observation %+v (%v)", got, err)
	}
	unjournaled := pin
	unjournaled.InputOID, unjournaled.InputTreeOID = "", ""
	if got, err := ObserveAgentReworkCopy(ctx, spec, unjournaled); err != nil || got != prepared {
		t.Fatalf("restart could not observe published stage: %+v (%v)", got, err)
	}
	checkBytes := func(dir, name, want string) {
		t.Helper()
		if got, err := os.ReadFile(filepath.Join(dir, name)); err != nil || string(got) != want {
			t.Fatalf("%s=%q, want %q (%v)", name, got, want, err)
		}
	}
	checkBytes(filepath.Join(where, "base"), "a.txt", "clean\n")
	checkBytes(filepath.Join(where, "work"), "a.txt", "original candidate\n")
	checkBytes(filepath.Join(where, "work"), "new.txt", "target-only content\n")
	checkBytes(old.work, "a.txt", "original candidate\n")
	if _, err := os.Stat(filepath.Join(old.work, "new.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("retained copy changed: %v", err)
	}
	wrong := pin
	wrong.LeaseID = "unrelated-lease"
	if _, err := ObserveAgentReworkCopy(ctx, spec, wrong); !errors.Is(err, ErrAgentCopyPinDrift) {
		t.Fatalf("wrong lease observed: %v", err)
	}
	putCopyFile(t, filepath.Join(where, "work"), "a.txt", "tampered\n")
	if _, err := ObserveAgentReworkCopy(ctx, spec, pin); !errors.Is(err, ErrAgentCopyPinDrift) {
		t.Fatalf("tampered stage observed: %v", err)
	}
	if status := agentCopyGit(t, spec.Source, "status", "--porcelain"); status != "" {
		t.Fatalf("user checkout changed: %q", status)
	}
}
