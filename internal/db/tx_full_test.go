package db

import (
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
)

// sqliteFull is the code of a write that found no room, as on a full disk.
const sqliteFull = 13

// requireFullAlone fails the test unless err is the full database's own error,
// with no word of a rollback: SQLite has ended the transaction by then, so the
// rollback has nothing left to undo and that is not a second failure.
func requireFullAlone(t *testing.T, err error) {
	t.Helper()
	if code, _, ok := errCode(err); !ok || code&0xff != sqliteFull {
		t.Fatalf("error = %v, want one carrying the full code", err)
	}
	if strings.Contains(err.Error(), "rollback") {
		t.Errorf("error = %v, want the full database's error alone", err)
	}
}

func TestTxOnAFullDatabaseReportsOnlyTheFullError(t *testing.T) {
	d := directOpen(t, filepath.Join(t.TempDir(), "relevo.db"), Options{})
	if _, err := d.sqlDB.Exec(`CREATE TABLE probe (body BLOB)`); err != nil {
		t.Fatalf("create probe: %v", err)
	}

	err := d.Tx(func(tx *Tx) error {
		if _, err := tx.exec(`INSERT INTO probe (body) VALUES ('small')`); err != nil {
			return err
		}
		// The limit holds per connection, and SQLite raises one below the
		// file's size to that size, so the next page is already too many.
		if _, err := tx.exec(`PRAGMA max_page_count = 1`); err != nil {
			return err
		}
		_, err := tx.exec(`INSERT INTO probe (body) VALUES (zeroblob(1000000))`)
		return err
	})
	requireFullAlone(t, err)

	var rows int
	if err := d.sqlDB.QueryRow(`SELECT COUNT(*) FROM probe`).Scan(&rows); err != nil {
		t.Fatalf("count probe: %v", err)
	}
	if rows != 0 {
		t.Errorf("the failed transaction kept %d rows, want 0", rows)
	}
	requirePooledConnBegins(t, d)
}

func TestMigrationOnAFullDatabaseReportsOnlyTheFullError(t *testing.T) {
	d := directOpen(t, filepath.Join(t.TempDir(), "relevo.db"), Options{})
	if _, err := d.sqlDB.Exec(`CREATE TABLE probe (body BLOB)`); err != nil {
		t.Fatalf("create probe: %v", err)
	}

	fsys := fstest.MapFS{"migrations/9999_x.sql": {Data: []byte(
		`PRAGMA max_page_count = 1; INSERT INTO probe (body) VALUES (zeroblob(1000000));`)}}
	err := applyOneMigration(d.sqlDB, fsys, "9999_x.sql", 9999)
	requireFullAlone(t, err)
	if !strings.Contains(err.Error(), "apply migration 9999_x.sql") {
		t.Errorf("error = %v, want it to name the migration", err)
	}
	requirePooledConnBegins(t, d)
}

// TestRollbackReportsAConnectionItCannotUse pins that only the reply for an
// already ended transaction is ignored.
func TestRollbackReportsAConnectionItCannotUse(t *testing.T) {
	d := directOpen(t, filepath.Join(t.TempDir(), "relevo.db"), Options{})
	conn, err := d.sqlDB.Conn(t.Context())
	if err != nil {
		t.Fatalf("Conn: %v", err)
	}
	if err := rollback(t.Context(), conn); err != nil {
		t.Errorf("rollback with no transaction open = %v, want nil", err)
	}
	if err := conn.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if err := rollback(t.Context(), conn); err == nil {
		t.Error("rollback on a closed connection = nil, want its error")
	}
}
