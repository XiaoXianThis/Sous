package store

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func oldBotDatabase(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", path+"?_pragma=journal_mode(WAL)&_pragma=wal_autocheckpoint(0)")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	for _, q := range migrations[:29] {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`CREATE TABLE schema_version(version INTEGER NOT NULL); INSERT INTO schema_version VALUES(29);
	 INSERT INTO settings VALUES('workspace.local_identity','local-v1')`); err != nil {
		t.Fatal(err)
	}
	return db
}

func backups(t *testing.T, path string) []string {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(filepath.Dir(path), "hub-pre-v30-*", "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	return matches
}

func TestBotMigrationBacksUpCommittedWALAndCanRestore(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "hub.db")
	db := oldBotDatabase(t, path)
	if _, err := db.Exec(`PRAGMA wal_checkpoint(TRUNCATE);
	 INSERT INTO threads(id,title,kind,created_at,updated_at) VALUES('old','Wal data','main',1,1);
	 INSERT INTO messages(id,thread_id,role,content,event_seq,created_at) VALUES('m','old','user','in WAL',1,1)`); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path + "-wal")
	if err != nil || info.Size() == 0 {
		t.Fatal("fixture did not leave a committed WAL", err)
	}
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if v, err := backupVersion(ctx, st.db); err != nil || v != botBlockedWorkSchemaVersion {
		t.Fatalf("schema=%d: %v", v, err)
	}
	copies := backups(t, path)
	if len(copies) != 1 {
		t.Fatalf("backups: %v", copies)
	}
	if err := verifyBotBackup(ctx, copies[0], 29, map[string]string{"workspace.local_identity": "local-v1"}); err != nil {
		t.Fatal(err)
	}
	if err := verifyBotBackup(ctx, copies[0], 30, nil); err == nil {
		t.Fatal("wrong version passed backup verification")
	}
	if err := verifyBotBackup(ctx, copies[0], 29, nil); err == nil {
		t.Fatal("wrong identity passed backup verification")
	}
	if runtime.GOOS != "windows" {
		for _, name := range []string{filepath.Dir(copies[0]), copies[0]} {
			info, err := os.Stat(name)
			if err != nil || info.Mode().Perm()&0o077 != 0 {
				t.Fatal("backup was not private", name, err)
			}
		}
	}
	snapshot, err := os.ReadFile(copies[0])
	if err != nil {
		t.Fatal(err)
	}
	restoredPath := filepath.Join(t.TempDir(), "restored.db")
	if err := os.WriteFile(restoredPath, snapshot, 0o600); err != nil {
		t.Fatal(err)
	}
	restored, err := Open(restoredPath)
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	if msgs, err := restored.Messages(ctx, "old", 0, 10); err != nil || len(msgs) != 1 || msgs[0].Content != "in WAL" {
		t.Fatalf("restored messages: %+v, %v", msgs, err)
	}
	second, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	second.Close()
	if got := backups(t, path); len(got) != 1 {
		t.Fatalf("v30 reopened and created another backup: %v", got)
	}
}

func TestBotMigrationNewDatabaseDoesNotBackUpOrEnable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hub.db")
	st, err := OpenInitialized(path, "workspace.local_identity", "local-v1", false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if st.BotChatEnabled() || len(backups(t, path)) != 0 {
		t.Fatal("migration seeded or backed up a new workspace")
	}
	bots, err := st.Bots(context.Background(), true)
	if err != nil || len(bots) != 0 {
		t.Fatalf("bots=%+v: %v", bots, err)
	}
}

func TestBotMigrationFailureLeavesOldVersion(t *testing.T) {
	for _, tc := range []struct{ name, corrupt, reason string }{
		{"backup", `ALTER TABLE settings RENAME TO old_settings`, "pre-v30 backup"},
		{"schema", `CREATE TABLE bot_turn_steps(fixture TEXT)`, "migration 30"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "hub.db")
			db := oldBotDatabase(t, path)
			if _, err := db.Exec(tc.corrupt); err != nil {
				t.Fatal(err)
			}
			if st, err := Open(path); err == nil || !strings.Contains(err.Error(), tc.reason) {
				if st != nil {
					st.Close()
				}
				t.Fatalf("want %s failure, got %v", tc.reason, err)
			}
			v, err := backupVersion(context.Background(), db)
			if err != nil || v != 29 {
				t.Fatalf("failed upgrade left schema %d: %v", v, err)
			}
			var n int
			if err := db.QueryRow(`SELECT count(*) FROM sqlite_schema WHERE name='bots'`).Scan(&n); err != nil || n != 0 {
				t.Fatalf("failed upgrade left a new table: %d %v", n, err)
			}
			if tc.name == "backup" && len(backups(t, path)) != 0 || tc.name == "schema" && len(backups(t, path)) != 1 {
				t.Fatal("failed backup published or verified backup disappeared after transaction failure")
			}
		})
	}
}

func TestBotBackupCannotReplaceExistingTarget(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "hub.db")
	db := oldBotDatabase(t, path)
	st := &Store{db: db}
	blocker := filepath.Join(dir, "existing")
	if err := os.WriteFile(blocker, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := st.backupBeforeBotMigration(ctx, filepath.Join(blocker, "hub.db")); err == nil {
		t.Fatal("backup did not fail in a non-directory")
	}
	if got, err := os.ReadFile(blocker); err != nil || string(got) != "keep" {
		t.Fatalf("existing target changed: %q %v", got, err)
	}
}
