package store

import (
	"context"
	"database/sql"
	"fmt"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
)

const (
	botSchemaVersion              = 30
	botAgentsSchemaVersion        = 31
	botDeliverySchemaVersion      = 32
	botMessagingSchemaVersion     = 33
	botMergeApprovalSchemaVersion = 34
	botBlockedWorkSchemaVersion   = 35
	botAgentProgressSchemaVersion = 36
	botReviewInputSchemaVersion   = 37
)

// backupBeforeBotMigration uses the first gate crossed, so a workspace
// upgrading across several gates keeps just one snapshot of its original schema.
// It runs outside the migration transaction under the Hub's workspace lock.
func (s *Store) backupBeforeBotMigration(ctx context.Context, path string) error {
	v, err := backupVersion(ctx, s.db)
	if err != nil || v <= 0 || v >= botReviewInputSchemaVersion {
		return err
	}
	gate := botReviewInputSchemaVersion
	if v < botSchemaVersion {
		gate = botSchemaVersion
	} else if v < botAgentsSchemaVersion {
		gate = botAgentsSchemaVersion
	} else if v < botDeliverySchemaVersion {
		gate = botDeliverySchemaVersion
	} else if v < botMessagingSchemaVersion {
		gate = botMessagingSchemaVersion
	} else if v < botMergeApprovalSchemaVersion {
		gate = botMergeApprovalSchemaVersion
	} else if v < botBlockedWorkSchemaVersion {
		gate = botBlockedWorkSchemaVersion
	} else if v < botAgentProgressSchemaVersion {
		gate = botAgentProgressSchemaVersion
	}
	if err := s.backupBotSchema(ctx, path, v, gate); err != nil {
		return fmt.Errorf("pre-v%d backup: %w", gate, err)
	}
	return nil
}

func (s *Store) backupBotSchema(ctx context.Context, path string, v int64, gate int) error {
	identity, err := backupIdentity(ctx, s.db)
	if err != nil {
		return err
	}
	// Reserve a private directory, not just a filename. SQLite creates
	// the snapshot inside it; other processes cannot replace the target.
	parent := filepath.Dir(path)
	dir, err := os.MkdirTemp(parent, fmt.Sprintf("hub-pre-v%d-", gate))
	if err != nil {
		return err
	}
	staged := filepath.Join(dir, "pending.db")
	final := filepath.Join(dir, "hub.db")
	published := false
	defer func() {
		if !published {
			_ = os.Remove(staged)
			_ = os.Remove(final)
			_ = os.Remove(dir)
		}
	}()
	if err := s.Backup(ctx, staged); err != nil {
		return err
	}
	if err := os.Chmod(staged, 0o600); err != nil {
		return err
	}
	if err := verifyBotBackup(ctx, staged, v, identity); err != nil {
		return err
	}
	if err := syncBackupPath(staged); err != nil {
		return err
	}
	if err := os.Rename(staged, final); err != nil {
		return err
	}
	// Windows cannot portably sync directory handles through os.File.Sync.
	if runtime.GOOS != "windows" {
		if err := syncBackupPath(dir); err != nil {
			return err
		}
		if err := syncBackupPath(parent); err != nil {
			return err
		}
	}
	published = true
	return nil
}

func syncBackupPath(path string) error {
	f, err := os.OpenFile(path, os.O_RDONLY, 0)
	if runtime.GOOS == "windows" {
		// FlushFileBuffers on Windows requires a writable file handle.
		if err == nil {
			_ = f.Close()
		}
		f, err = os.OpenFile(path, os.O_RDWR, 0)
	}
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

func backupVersion(ctx context.Context, db *sql.DB) (int64, error) {
	var exists bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='schema_version')`).Scan(&exists); err != nil || !exists {
		return 0, err
	}
	var count int
	var v sql.NullInt64
	if err := db.QueryRowContext(ctx, `SELECT count(*),min(version) FROM schema_version`).Scan(&count, &v); err != nil {
		return 0, err
	}
	if count > 1 || count == 1 && (!v.Valid || v.Int64 < 0) {
		return 0, fmt.Errorf("database has invalid schema version records")
	}
	return v.Int64, nil
}

func backupIdentity(ctx context.Context, db *sql.DB) (map[string]string, error) {
	rows, err := db.QueryContext(ctx, `SELECT key,value FROM settings WHERE key GLOB 'workspace.*'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			return nil, err
		}
		out[key] = value
	}
	return out, rows.Err()
}

func verifyBotBackup(ctx context.Context, path string, version int64, identity map[string]string) error {
	abs, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	name := filepath.ToSlash(abs)
	if runtime.GOOS == "windows" {
		name = "/" + name
	}
	uri := url.URL{Scheme: "file", Path: name, RawQuery: "mode=ro&immutable=1"}
	db, err := sql.Open("sqlite", uri.String())
	if err != nil {
		return err
	}
	defer db.Close()
	var integrity string
	if err := db.QueryRowContext(ctx, `PRAGMA quick_check`).Scan(&integrity); err != nil {
		return err
	}
	if integrity != "ok" {
		return fmt.Errorf("backup failed SQLite quick_check")
	}
	v, err := backupVersion(ctx, db)
	if err != nil {
		return err
	}
	if v != version {
		return fmt.Errorf("backup schema version %d does not match source %d", v, version)
	}
	got, err := backupIdentity(ctx, db)
	if err != nil {
		return err
	}
	if !maps.Equal(got, identity) {
		return fmt.Errorf("backup workspace identity does not match source")
	}
	return nil
}
