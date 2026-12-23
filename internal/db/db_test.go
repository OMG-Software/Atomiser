package db_test

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OMG-Software/Atomiser/internal/db"
)

func open(t *testing.T) *sql.DB {
	t.Helper()
	conn, err := db.Open(filepath.Join(t.TempDir(), "with space.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

func load(t *testing.T, conn *sql.DB, fixture string) {
	t.Helper()
	script, err := os.ReadFile(filepath.Join("testdata", fixture))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(string(script)); err != nil {
		t.Fatal(err)
	}
}

// snapshot renders every row of every table, using only the named columns.
func snapshot(t *testing.T, conn *sql.DB, columns map[string][]string) map[string][]string {
	t.Helper()
	out := map[string][]string{}
	for table, cols := range columns {
		quoted := make([]string, len(cols))
		for i, c := range cols {
			quoted[i] = "quote(" + c + ")" // exact stored bytes, bypassing driver conversion
		}
		rows, err := conn.Query("SELECT " + strings.Join(quoted, " || '|' || ") + " FROM " + table + " ORDER BY 1")
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var s string
			if err := rows.Scan(&s); err != nil {
				t.Fatal(err)
			}
			out[table] = append(out[table], s)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		rows.Close()
	}
	return out
}

func columns(t *testing.T, conn *sql.DB) map[string][]string {
	t.Helper()
	rows, err := conn.Query(`
		SELECT m.name, c.name FROM sqlite_master m, pragma_table_info(m.name) c
		WHERE m.type = 'table' AND m.name NOT LIKE 'sqlite_%' ORDER BY m.name, c.cid`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string][]string{}
	for rows.Next() {
		var table, column string
		if err := rows.Scan(&table, &column); err != nil {
			t.Fatal(err)
		}
		out[table] = append(out[table], column)
	}
	return out
}

// Every database the Python releases could have left behind must upgrade in
// place, repeatedly, without changing one stored value.
func TestMigrateKeepsExistingData(t *testing.T) {
	fresh := open(t)
	if err := db.Migrate(t.Context(), fresh); err != nil {
		t.Fatal(err)
	}
	want := columns(t, fresh)

	for _, fixture := range []string{"python_first.sql", "python_final.sql"} {
		t.Run(fixture, func(t *testing.T) {
			conn := open(t)
			load(t, conn, fixture)
			before := columns(t, conn)
			rows := snapshot(t, conn, before)

			for range 3 {
				if err := db.Migrate(t.Context(), conn); err != nil {
					t.Fatal(err)
				}
			}

			after := snapshot(t, conn, before)
			for table := range before {
				if !slices.Equal(rows[table], after[table]) {
					t.Errorf("%s changed:\nbefore %q\nafter  %q", table, rows[table], after[table])
				}
			}
			got := columns(t, conn)
			for table, cols := range want {
				for _, c := range cols {
					if !slices.Contains(got[table], c) {
						t.Errorf("missing column %s.%s", table, c)
					}
				}
			}
			var problem string
			if err := conn.QueryRow("PRAGMA integrity_check").Scan(&problem); err != nil || problem != "ok" {
				t.Errorf("integrity_check: %q, %v", problem, err)
			}
		})
	}
}

// The final Python release and this one share a schema, so rolling back needs
// no database work.
func TestSchemaMatchesFinalPythonRelease(t *testing.T) {
	conn := open(t)
	load(t, conn, "python_final.sql")
	before := columns(t, conn)
	if err := db.Migrate(t.Context(), conn); err != nil {
		t.Fatal(err)
	}
	if after := columns(t, conn); fmt.Sprint(before) != fmt.Sprint(after) {
		t.Errorf("schema changed:\nbefore %v\nafter  %v", before, after)
	}
}

func TestMigrateFailureLeavesDatabaseUntouched(t *testing.T) {
	conn := open(t)
	// A view where a table is expected makes a later migration step fail.
	if _, err := conn.Exec("CREATE VIEW transcode_jobs AS SELECT 1 AS id"); err != nil {
		t.Fatal(err)
	}
	if err := db.Migrate(t.Context(), conn); err == nil {
		t.Fatal("expected an error")
	}
	if got := columns(t, conn); len(got) != 0 {
		t.Errorf("partial migration left tables behind: %v", got)
	}
}

func TestMigrateMarksEarliestConfiguratorAsBootstrap(t *testing.T) {
	conn := open(t)
	if err := db.Migrate(t.Context(), conn); err != nil {
		t.Fatal(err)
	}
	for _, role := range []string{"member", "configurator", "configurator"} {
		if _, err := conn.Exec("INSERT INTO users (email, password_hash, role) VALUES (hex(randomblob(4)), 'x', ?)", role); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Migrate(t.Context(), conn); err != nil {
		t.Fatal(err)
	}
	var ids string
	if err := conn.QueryRow("SELECT group_concat(id) FROM users WHERE is_bootstrap = 1").Scan(&ids); err != nil || ids != "2" {
		t.Errorf("bootstrap users = %q, %v; want 2", ids, err)
	}
}

func TestTimeScansEveryStoredFormat(t *testing.T) {
	conn := open(t)
	if _, err := conn.Exec("CREATE TABLE t (id INTEGER PRIMARY KEY, at TIMESTAMP)"); err != nil {
		t.Fatal(err)
	}
	want := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	for _, stored := range []any{
		"2026-01-02 03:04:05", "2026-01-02T03:04:05+00:00", "2026-01-02T03:04:05.000000+00:00",
		"2026-01-02T03:04:05Z", "2026-01-02T04:04:05+01:00", db.Stamp(want), db.Time{Time: want},
		"2026-01-02 03:04:05 UTC", "2026-01-02 03:04:05Z", "2026-01-02 03:04:05+0000", want.Unix(), // edited by hand
	} {
		var got db.Time
		if err := conn.QueryRow("INSERT INTO t (at) VALUES (?) RETURNING at", stored).Scan(&got); err != nil || !got.Equal(want) {
			t.Errorf("%v scanned as %v, %v", stored, got, err)
		}
	}
	var null db.Time
	if err := conn.QueryRow("INSERT INTO t (at) VALUES (NULL) RETURNING at").Scan(&null); err != nil || null.Valid() {
		t.Errorf("NULL scanned as %v, %v", null, err)
	}
}

// Queries compare timestamps as strings, so a new stamp must sort correctly
// against the ones Python wrote.
func TestStampSortsWithPythonTimestamps(t *testing.T) {
	at := time.Date(2026, 1, 2, 3, 4, 5, 123456789, time.UTC)
	if got, want := db.Stamp(at), "2026-01-02T03:04:05.123456+00:00"; got != want {
		t.Fatalf("Stamp = %q, want %q", got, want)
	}
	if !(db.Stamp(at) > "2026-01-02T03:04:05.123455+00:00" && db.Stamp(at) < "2026-01-02T03:04:06+00:00") {
		t.Error("stamp sorts wrongly")
	}
}

func TestConnectionsEnforceForeignKeysAndWAL(t *testing.T) {
	conn := open(t)
	var fk int
	var mode string
	if err := conn.QueryRow("PRAGMA foreign_keys").Scan(&fk); err != nil || fk != 1 {
		t.Errorf("foreign_keys = %d, %v", fk, err)
	}
	if err := conn.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil || mode != "wal" {
		t.Errorf("journal_mode = %q, %v", mode, err)
	}
}

// Several processes may create the database together, and a transaction that reads
// before it writes has to wait for its turn rather than fail.
func TestProcessesShareADatabase(t *testing.T) {
	for range 10 {
		path := filepath.Join(t.TempDir(), "new.db")
		var wg sync.WaitGroup
		for range 6 {
			wg.Go(func() {
				conn, err := db.Open(path)
				if err != nil {
					t.Error(err)
					return
				}
				defer conn.Close()
				if err := db.Migrate(t.Context(), conn); err != nil {
					t.Error(err)
				}
				err = db.InTx(t.Context(), conn, func(tx *sql.Tx) error {
					var n int
					if err := tx.QueryRow("SELECT COUNT(*) FROM audit_log").Scan(&n); err != nil {
						return err
					}
					time.Sleep(time.Millisecond)
					_, err := tx.Exec("INSERT INTO audit_log (action, target_id) VALUES ('n', ?)", n)
					return err
				})
				if err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		conn, err := db.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		var distinct int
		if err := conn.QueryRow("SELECT COUNT(DISTINCT target_id) FROM audit_log").Scan(&distinct); err != nil || distinct != 6 {
			t.Errorf("%d of 6 transactions saw their own state, %v", distinct, err)
		}
		conn.Close()
	}
}
