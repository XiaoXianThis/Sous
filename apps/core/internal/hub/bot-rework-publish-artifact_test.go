package hub

import (
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

func TestReworkArtifactUsesHistoricalProducer(t *testing.T) {
	ctx := t.Context()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	encode := func(v any) string {
		t.Helper()
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	exec(`CREATE TABLE bot_agent_checkpoints(seq INTEGER,copy_id TEXT,record TEXT);
	CREATE TABLE bot_work_leases(task_id TEXT,kind TEXT,state TEXT,acquired_seq INTEGER,record TEXT);
	CREATE TABLE events(seq INTEGER,task_id TEXT,type TEXT,payload TEXT)`)
	base := store.MergeCandidate{TaskID: "task", ProjectID: "project", CopyID: "copy", Revision: 1, RuntimeEpoch: 3, SourceCheckpointSeq: 4, Version: 5, TargetRef: "refs/heads/main", State: "branch_intended"}
	cp := store.Checkpoint{CopyID: "copy", Seq: 4, CandidateRev: 1, RuntimeEpoch: 3, ManifestDigest: "old-copy-digest", Paths: []string{"old.txt"}}
	exec(`INSERT INTO bot_agent_checkpoints VALUES(4,'copy',?)`, encode(cp))
	lease := store.ResourceLease{ID: "old-lease", TaskID: "task", ProjectID: "project", BotID: "bot", RuntimeEpoch: 3, AcquiredSeq: 3, ReleasedSeq: 8}
	release := store.LeaseRelease{LeaseID: lease.ID, RuntimeEpoch: 3, Kind: "exited", EvidenceID: "vm-fence:agent:3:old-lease"}
	leaseRecord := func() string {
		return encode(struct {
			store.ResourceLease
			Release store.LeaseRelease `json:"release"`
		}{lease, release})
	}
	exec(`INSERT INTO bot_work_leases VALUES('task','execution','released',3,?)`, leaseRecord())
	addOwner := func(seq, epoch, inc int64) {
		owner := map[string]any{"value": map[string]any{"ID": "agent", "State": "ended", "TaskID": "task", "CopyID": "copy", "BotID": "bot", "ProjectID": "project", "RuntimeEpoch": epoch, "SessionIncarnation": inc, "acp_session_id": "session"}}
		exec(`INSERT INTO events VALUES(?,'task',?,?)`, seq, event.BotAgentSessionPut, encode(owner))
	}
	addOwner(7, 3, 2)
	addOwner(21, 4, 3)
	p, err := readReworkArtifactProof(ctx, db, base)
	if err != nil || p.agentID != "agent" || p.incarnation != 2 || p.leaseID != "old-lease" {
		t.Fatalf("historical proof = %+v, %v", p, err)
	}
	wrong := base
	wrong.Revision++
	if _, err := readReworkArtifactProof(ctx, db, wrong); !errors.Is(err, store.ErrBotConflict) {
		t.Fatalf("wrong revision = %v", err)
	}
	home := t.TempDir()
	oldRun := filepath.Join(home, "agent-runs", "agent-3-load")
	newRun := filepath.Join(home, "agent-runs", "agent-4-rework")
	write := func(dir, name string, v any) {
		t.Helper()
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(encode(v)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	old := agentArtifactTransfer{Name: "sous-result-aaaaaaaaaaaa", TaskID: "task", AgentID: "agent", LeaseID: "old-lease", RuntimeEpoch: 3, Incarnation: 2, Digest: cp.ManifestDigest}
	write(oldRun, "artifact-transfer.json", old)
	write(oldRun, "copy-checkpoint.json", agentCheckpointReceipt{ManifestDigest: cp.ManifestDigest, Paths: cp.Paths})
	write(oldRun, "copy-result.json", guestwork.Result{Directory: old.Name, Changes: 1})
	write(newRun, "artifact-transfer.json", agentArtifactTransfer{Name: "sous-result-bbbbbbbbbbbb", RuntimeEpoch: 4, Incarnation: 3})
	if r, err := readReworkArtifactReceipts(home, p); err != nil || r.Directory != old.Name {
		t.Fatalf("wrong result: %+v (%v)", r, err)
	}
	old.LeaseID = "forged"
	write(oldRun, "artifact-transfer.json", old)
	if _, err := readReworkArtifactReceipts(home, p); !errors.Is(err, store.ErrBotConflict) {
		t.Fatalf("forged receipt = %v", err)
	}
	if err := os.Remove(filepath.Join(oldRun, "artifact-transfer.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := readReworkArtifactReceipts(home, p); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("missing old receipt = %v", err)
	}
	release.Kind = "paused"
	exec(`UPDATE bot_work_leases SET record=?`, leaseRecord())
	if _, err := readReworkArtifactProof(ctx, db, base); !errors.Is(err, store.ErrBotConflict) {
		t.Fatalf("missing drain = %v", err)
	}
}
