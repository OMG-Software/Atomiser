// Package db opens the SQLite database and applies migrations.
package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"slices"
	"time"

	"modernc.org/sqlite" // also registers the "sqlite" driver
	sqlite3 "modernc.org/sqlite/lib"

	"github.com/OMG-Software/Atomiser/db/migrations"
)

// Querier is satisfied by *sql.DB, *sql.Conn and *sql.Tx, so helpers can run
// inside or outside a transaction.
type Querier interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// Open connects to the database file, creating it if needed. Transactions take
// the write lock up front (BEGIN IMMEDIATE), so a read-then-write transaction
// waits for its turn instead of failing with SQLITE_BUSY halfway through.
func Open(path string) (*sql.DB, error) {
	q := url.Values{}
	q.Add("_pragma", "busy_timeout(30000)")
	q.Add("_pragma", "foreign_keys(1)")
	q.Add("_pragma", "journal_mode(WAL)")
	q.Set("_txlock", "immediate")
	dsn := (&url.URL{Scheme: "file", Path: path, RawQuery: q.Encode()}).String()
	conn, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	// Switching a new file to WAL ignores the busy timeout, so processes that
	// create the database at the same moment have to take turns here.
	err = conn.Ping()
	for wait := time.Millisecond; isBusy(err) && wait < 5*time.Second; wait *= 2 {
		time.Sleep(wait)
		err = conn.Ping()
	}
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("opening %s: %w", path, err)
	}
	return conn, nil
}

func isBusy(err error) bool {
	var e *sqlite.Error
	return errors.As(err, &e) && e.Code()&0xff == sqlite3.SQLITE_BUSY
}

// InTx runs fn in a transaction, rolling back if it returns an error.
func InTx(ctx context.Context, conn *sql.DB, fn func(*sql.Tx) error) error {
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() // no-op once committed
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

type column struct{ table, name, definition string }

// addedColumns lists columns introduced after a table was first created. SQLite
// has no ADD COLUMN IF NOT EXISTS, so they are applied here once the .sql
// migrations have run. Every definition must be nullable or carry a default, so
// a database upgraded by this release stays usable by the previous one.
var addedColumns = []column{
	{"users", "is_bootstrap", "INTEGER NOT NULL DEFAULT 0"},
	// Set while an account is locked out after repeated failed logins.
	{"users", "locked_until", "TIMESTAMP"},
	// Email me when someone posts a new site-visible video. Opt-out.
	{"users", "notify_new_videos", "INTEGER NOT NULL DEFAULT 1"},
	// Per-user secret in the unsubscribe link. Grants nothing else.
	{"users", "notify_token", "TEXT"},
	// Size of the original upload, kept after the file itself is purged.
	{"videos", "raw_size_bytes", "INTEGER"},
	// Set once new-video notifications are queued, so nobody is mailed twice.
	{"videos", "notified_at", "TIMESTAMP"},
	// 'session' for a real login, 'webauthn' for a pending passkey challenge.
	// Only 'session' rows may ever authenticate a request.
	{"sessions", "purpose", "TEXT NOT NULL DEFAULT 'session'"},
	// Which process holds a job, and until when.
	{"transcode_jobs", "worker_id", "TEXT"},
	{"transcode_jobs", "lease_expires_at", "TIMESTAMP"},
	{"email_queue", "worker_id", "TEXT"},
	{"email_queue", "lease_expires_at", "TIMESTAMP"},
	{"invites", "note", "TEXT"},
	{"invites", "revoked_at", "TIMESTAMP"},
}

// Migrate brings the database up to the current schema. It is idempotent and
// never drops or rewrites existing data. The whole upgrade is one transaction,
// so a failure leaves the database exactly as it was.
func Migrate(ctx context.Context, conn *sql.DB) error {
	names, err := fs.Glob(migrations.FS, "*.sql")
	if err != nil {
		return err
	}
	slices.Sort(names)
	return InTx(ctx, conn, func(tx *sql.Tx) error {
		for _, name := range names {
			script, err := migrations.FS.ReadFile(name)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, string(script)); err != nil {
				return fmt.Errorf("migration %s: %w", name, err)
			}
		}
		for _, c := range addedColumns {
			if err := ensureColumn(ctx, tx, c); err != nil {
				return fmt.Errorf("column %s.%s: %w", c.table, c.name, err)
			}
		}
		// The earliest configurator is the immutable bootstrap user.
		_, err := tx.ExecContext(ctx, `
			UPDATE users SET is_bootstrap = 1
			WHERE id = (SELECT MIN(id) FROM users WHERE role = 'configurator') AND is_bootstrap = 0`)
		return err
	})
}

func ensureColumn(ctx context.Context, tx *sql.Tx, c column) error {
	var n int
	err := tx.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM pragma_table_info(?) WHERE name = ?", c.table, c.name).Scan(&n)
	if err != nil || n > 0 {
		return err
	}
	_, err = tx.ExecContext(ctx, fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s", c.table, c.name, c.definition))
	return err
}

// SiteTitle returns the configured site title.
func SiteTitle(ctx context.Context, q Querier) string {
	var title string
	if err := q.QueryRowContext(ctx, "SELECT site_title FROM config WHERE id = 1").Scan(&title); err != nil {
		return "Atomiser"
	}
	return title
}
