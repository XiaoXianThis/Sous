package hub

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/XiaoXianThis/Sous/apps/core/internal/autowork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

func TestAgentArtifactMoveRequiresExactFenceAndNeverReplaces(t *testing.T) {
	home := t.TempDir()
	proc := &agentRunnerProcess{out: filepath.Join(home, "attempt")}
	const name = "sous-result-abcdefghijkl"
	from := filepath.Join(proc.out, name)
	to := filepath.Join(home, "auto-results", name)
	if err := os.MkdirAll(from, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(from, "sample"), []byte("artifact"), 0o600); err != nil {
		t.Fatal(err)
	}
	a := store.AgentRef{TaskID: "task", ID: "agent", RuntimeEpoch: 1, SessionIncarnation: 1}
	f := agentFinalResult{result: guestwork.Result{Directory: name}, point: agentCheckpointReceipt{ManifestDigest: "fixture"}}
	if err := moveAgentArtifact(home, proc, a, f); !errors.Is(err, store.ErrBotConflict) {
		t.Fatalf("moved without a matching fence: %v", err)
	}
	f.drain = autowork.AgentDrainEvidence{ID: "proof", Source: "vm", AgentID: a.ID, TaskID: a.TaskID, LeaseID: "lease",
		RuntimeEpoch: a.RuntimeEpoch, SessionIncarnation: a.SessionIncarnation}
	wrong := f
	wrong.drain.SessionIncarnation++
	if err := moveAgentArtifact(home, proc, a, wrong); !errors.Is(err, store.ErrBotConflict) {
		t.Fatalf("moved with a fence from a different session: %v", err)
	}
	if err := os.MkdirAll(to, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := moveAgentArtifact(home, proc, a, f); err == nil {
		t.Fatal("would replace an existing result directory")
	}
	if err := os.Remove(to); err != nil {
		t.Fatal(err)
	}
	if err := moveAgentArtifact(home, proc, a, f); err != nil {
		t.Fatal(err)
	}
	if body, err := os.ReadFile(filepath.Join(to, "sample")); err != nil || string(body) != "artifact" {
		t.Fatalf("result not moved: %v", err)
	}
	if _, err := os.Lstat(from); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("source still exists: %v", err)
	}
	if err := moveAgentArtifact(home, proc, a, f); err != nil {
		t.Fatalf("restart after rename could not reconcile intent: %v", err)
	}
	f.point.ManifestDigest = "other"
	if err := moveAgentArtifact(home, proc, a, f); !errors.Is(err, store.ErrBotConflict) {
		t.Fatalf("a different observation adopted the result: %v", err)
	}
}
