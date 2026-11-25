package store

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func v30AgentDatabase(t *testing.T, path string) *sql.DB {
	t.Helper()
	db := oldBotDatabase(t, path)
	if _, err := db.Exec(migrations[29]); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE schema_version SET version=30; PRAGMA wal_checkpoint(TRUNCATE);`); err != nil {
		t.Fatal(err)
	}
	return db
}

func v31AgentBackups(t *testing.T, path string) []string {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(filepath.Dir(path), "hub-pre-v31-*", "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	return paths
}

func TestBotAgentsV31BacksUpWALAndReopensDisabled(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "hub.db")
	db := v30AgentDatabase(t, path)
	if _, err := db.Exec(`INSERT INTO threads(id,title,kind,created_at,updated_at) VALUES('old','Wal data','main',1,1);
 INSERT INTO messages(id,thread_id,role,content,event_seq,created_at) VALUES('m','old','user','committed v30 WAL',1,1)`); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(path + "-wal"); err != nil || info.Size() == 0 {
		t.Fatalf("fixture has no WAL: %v", err)
	}
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	if v, err := backupVersion(ctx, st.db); err != nil || v != botBlockedWorkSchemaVersion || st.BotAgentsEnabled() {
		t.Fatalf("unexpected schema or opt-in: %d %v", v, err)
	}
	paths := v31AgentBackups(t, path)
	if len(paths) != 1 || len(backups(t, path)) != 0 {
		t.Fatalf("expected just the pre-v31 snapshot: %v", paths)
	}
	identity := map[string]string{"workspace.local_identity": "local-v1"}
	if err := verifyBotBackup(ctx, paths[0], 30, identity); err != nil {
		t.Fatal(err)
	}
	if verifyBotBackup(ctx, paths[0], 31, identity) == nil || verifyBotBackup(ctx, paths[0], 30, nil) == nil {
		t.Fatal("accepted wrong schema or identity")
	}
	data, err := os.ReadFile(paths[0])
	if err != nil {
		t.Fatal(err)
	}
	restore := filepath.Join(t.TempDir(), "hub.db")
	if err := os.WriteFile(restore, data, 0o600); err != nil {
		t.Fatal(err)
	}
	restored, err := Open(restore)
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	if msgs, err := restored.Messages(ctx, "old", 0, 10); err != nil || len(msgs) != 1 || msgs[0].Content != "committed v30 WAL" {
		t.Fatalf("restored messages: %+v %v", msgs, err)
	}
	botWrite(t, st, func(w *Writer) error {
		if err := w.EnableBotChat(); err != nil {
			return err
		}
		return w.EnableBotAgents()
	})
	if !st.BotAgentsEnabled() {
		t.Fatal("opt-in was not published after commit")
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if reopened.BotAgentsEnabled() || len(v31AgentBackups(t, path)) != 1 {
		t.Fatal("reopening persisted the runtime opt-in or copied an up-to-date database")
	}
}

func TestBotDeliveryV32BacksUpV31(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "hub.db")
	db := v30AgentDatabase(t, path)
	if _, err := db.Exec(migrations[30] + `UPDATE schema_version SET version=31;`); err != nil {
		t.Fatal(err)
	}
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if version, err := backupVersion(ctx, st.db); err != nil || version != botBlockedWorkSchemaVersion {
		t.Fatalf("v32 upgrade: %d %v", version, err)
	}
	paths, err := filepath.Glob(filepath.Join(filepath.Dir(path), "hub-pre-v32-*", "hub.db"))
	if err != nil || len(paths) != 1 || len(v31AgentBackups(t, path)) != 0 {
		t.Fatalf("v32 backup: %v %v", paths, err)
	}
	if err := verifyBotBackup(ctx, paths[0], botAgentsSchemaVersion, map[string]string{"workspace.local_identity": "local-v1"}); err != nil {
		t.Fatal(err)
	}
}

func TestBotMessagingV33BacksUpV32(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "hub.db")
	db := v30AgentDatabase(t, path)
	if _, err := db.Exec(migrations[30] + migrations[31] + `UPDATE schema_version SET version=32;`); err != nil {
		t.Fatal(err)
	}
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if version, err := backupVersion(ctx, st.db); err != nil || version != botBlockedWorkSchemaVersion {
		t.Fatalf("v33 upgrade: %d %v", version, err)
	}
	paths, err := filepath.Glob(filepath.Join(filepath.Dir(path), "hub-pre-v33-*", "hub.db"))
	if err != nil || len(paths) != 1 {
		t.Fatalf("v33 backup: %v %v", paths, err)
	}
	if err := verifyBotBackup(ctx, paths[0], botDeliverySchemaVersion, map[string]string{"workspace.local_identity": "local-v1"}); err != nil {
		t.Fatal(err)
	}
}

func TestBotMergeApprovalV34BacksUpV33(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "hub.db")
	db := v30AgentDatabase(t, path)
	for i := botSchemaVersion; i < botMessagingSchemaVersion; i++ {
		if _, err := db.Exec(migrations[i]); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`UPDATE schema_version SET version=?`, botMessagingSchemaVersion); err != nil {
		t.Fatal(err)
	}
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if version, err := backupVersion(ctx, st.db); err != nil || version != botBlockedWorkSchemaVersion {
		t.Fatalf("v34 upgrade: %d %v", version, err)
	}
	paths, err := filepath.Glob(filepath.Join(filepath.Dir(path), "hub-pre-v34-*", "hub.db"))
	if err != nil || len(paths) != 1 {
		t.Fatalf("v34 backup: %v %v", paths, err)
	}
	if err := verifyBotBackup(ctx, paths[0], botMessagingSchemaVersion, map[string]string{"workspace.local_identity": "local-v1"}); err != nil {
		t.Fatal(err)
	}
}

func TestBotAgentsV31FailureLeavesV30Unchanged(t *testing.T) {
	for _, tt := range []struct{ name, sabotage, reason string }{
		{"backup", `ALTER TABLE settings RENAME TO old_settings`, "pre-v31 backup"},
		{"projection schema", `CREATE TABLE bot_agent_turns(dummy TEXT)`, "migration 31"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "hub.db")
			db := v30AgentDatabase(t, path)
			if _, err := db.Exec(tt.sabotage); err != nil {
				t.Fatal(err)
			}
			if st, err := Open(path); err == nil || !strings.Contains(err.Error(), tt.reason) {
				if st != nil {
					st.Close()
				}
				t.Fatalf("expected %s failure, got %v", tt.reason, err)
			}
			v, err := backupVersion(context.Background(), db)
			if err != nil || v != 30 {
				t.Fatalf("failed upgrade left v%d: %v", v, err)
			}
			var partial int
			if err := db.QueryRow(`SELECT count(*) FROM pragma_table_info('auto_work') WHERE name='execution_protocol'`).Scan(&partial); err != nil || partial != 0 {
				t.Fatalf("left partial v31 DDL: %d %v", partial, err)
			}
			count := len(v31AgentBackups(t, path))
			if tt.name == "backup" && count != 0 || tt.name != "backup" && count != 1 {
				t.Fatalf("wrong backup disposition after failure: %d", count)
			}
		})
	}
}
