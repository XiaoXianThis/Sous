package cloudsvc

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite"
)

// The cloud service keeps its own database (cloud.db in data_dir). It is
// not a workspace store and has no event log: accounts and usage are plain
// tables, and inbox payloads are sealed to the owner's device.
const schema = `
CREATE TABLE IF NOT EXISTS accounts (
	id TEXT PRIMARY KEY,
	email TEXT NOT NULL UNIQUE,
	github_id INTEGER UNIQUE,
	created_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS login_codes (
	email TEXT PRIMARY KEY,
	code_hash TEXT NOT NULL,
	expires_at INTEGER NOT NULL,
	attempts INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS sessions (
	token_hash TEXT PRIMARY KEY,
	account_id TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
	csrf TEXT NOT NULL,
	created_at INTEGER NOT NULL,
	expires_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS device_grants (
	device_code_hash TEXT PRIMARY KEY,
	user_code TEXT NOT NULL UNIQUE,
	name TEXT NOT NULL,
	public_key TEXT NOT NULL,
	expires_at INTEGER NOT NULL,
	interval_s INTEGER NOT NULL,
	last_poll INTEGER NOT NULL DEFAULT 0,
	account_id TEXT REFERENCES accounts(id) ON DELETE CASCADE,
	denied INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS devices (
	id TEXT PRIMARY KEY,
	account_id TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
	name TEXT NOT NULL,
	token_hash TEXT NOT NULL UNIQUE,
	public_key TEXT NOT NULL,
	created_at INTEGER NOT NULL,
	last_seen INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS usage_weeks (
	account_id TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
	week INTEGER NOT NULL,
	tokens INTEGER NOT NULL,
	PRIMARY KEY (account_id, week)
);
CREATE TABLE IF NOT EXISTS usage_events (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	account_id TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
	device_id TEXT NOT NULL,
	at INTEGER NOT NULL,
	model TEXT NOT NULL,
	path TEXT NOT NULL,
	status INTEGER NOT NULL,
	input_tokens INTEGER NOT NULL,
	output_tokens INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS usage_events_account ON usage_events(account_id, at);
CREATE TABLE IF NOT EXISTS inboxes (
	id TEXT PRIMARY KEY,
	account_id TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
	device_id TEXT NOT NULL REFERENCES devices(id) ON DELETE CASCADE,
	hook_hash TEXT NOT NULL UNIQUE,
	mail_hash TEXT NOT NULL UNIQUE,
	created_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS inbox_items (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	inbox_id TEXT NOT NULL REFERENCES inboxes(id) ON DELETE CASCADE,
	received_at INTEGER NOT NULL,
	sealed BLOB NOT NULL
);
CREATE INDEX IF NOT EXISTS inbox_items_inbox ON inbox_items(inbox_id, id);
`

type db struct{ *sql.DB }

func openDB(dir string) (*db, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	// Sessions, token hashes and sealed items: owner-only, like the Hub.
	if err := os.Chmod(dir, 0o700); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, "cloud.db")
	d, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=synchronous(FULL)")
	if err != nil {
		return nil, err
	}
	d.SetMaxOpenConns(1)
	if _, err := d.Exec(schema); err != nil {
		d.Close()
		return nil, err
	}
	_ = os.Chmod(path, 0o600)
	return &db{d}, nil
}

var errNotFound = errors.New("not found")

// nowFunc is the clock; tests move it to check expiry.
var nowFunc = time.Now

func now() int64 { return nowFunc().Unix() }

// randomToken is 32 random bytes, URL-safe.
func randomToken(prefix string) string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return prefix + base64.RawURLEncoding.EncodeToString(b)
}

// randomID is 128 random bits in lowercase hex.
func randomID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func hashOf(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		h.Write([]byte(p))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

type account struct {
	ID    string
	Email string
}

func (d *db) accountByEmail(ctx context.Context, email string) (account, error) {
	var a account
	err := d.QueryRowContext(ctx, `SELECT id, email FROM accounts WHERE email = ?`, email).Scan(&a.ID, &a.Email)
	if errors.Is(err, sql.ErrNoRows) {
		return a, errNotFound
	}
	return a, err
}

func (d *db) accountByID(ctx context.Context, id string) (account, error) {
	var a account
	err := d.QueryRowContext(ctx, `SELECT id, email FROM accounts WHERE id = ?`, id).Scan(&a.ID, &a.Email)
	if errors.Is(err, sql.ErrNoRows) {
		return a, errNotFound
	}
	return a, err
}

// ensureAccount returns the account of email, creating it on first login.
func (d *db) ensureAccount(ctx context.Context, email string) (account, error) {
	a, err := d.accountByEmail(ctx, email)
	if err == nil || !errors.Is(err, errNotFound) {
		return a, err
	}
	a = account{ID: randomID(), Email: email}
	if _, err := d.ExecContext(ctx, `INSERT INTO accounts(id, email, created_at) VALUES(?, ?, ?) ON CONFLICT(email) DO NOTHING`, a.ID, email, now()); err != nil {
		return a, err
	}
	return d.accountByEmail(ctx, email)
}

// deleteAccount removes the account and, through the foreign keys, its
// sessions, devices, grants, usage, inboxes and stored items.
func (d *db) deleteAccount(ctx context.Context, a account) error {
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, q := range []string{
		`DELETE FROM inbox_items WHERE inbox_id IN (SELECT id FROM inboxes WHERE account_id = ?)`,
		`DELETE FROM inboxes WHERE account_id = ?`,
		`DELETE FROM usage_events WHERE account_id = ?`,
		`DELETE FROM usage_weeks WHERE account_id = ?`,
		`DELETE FROM device_grants WHERE account_id = ?`,
		`DELETE FROM devices WHERE account_id = ?`,
		`DELETE FROM sessions WHERE account_id = ?`,
		`DELETE FROM accounts WHERE id = ?`,
	} {
		if _, err := tx.ExecContext(ctx, q, a.ID); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM login_codes WHERE email = ?`, a.Email); err != nil {
		return err
	}
	return tx.Commit()
}

// purge drops expired codes, sessions, grants and inbox items past
// retention.
func (d *db) purge(ctx context.Context, retention time.Duration) error {
	t := now()
	for _, q := range []string{
		`DELETE FROM login_codes WHERE expires_at < ?`,
		`DELETE FROM sessions WHERE expires_at < ?`,
		`DELETE FROM device_grants WHERE expires_at < ?`,
	} {
		if _, err := d.ExecContext(ctx, q, t); err != nil {
			return err
		}
	}
	_, err := d.ExecContext(ctx, `DELETE FROM inbox_items WHERE received_at < ?`, t-int64(retention/time.Second))
	return err
}
