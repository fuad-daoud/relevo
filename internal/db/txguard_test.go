package db

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

// fillingDB opens a database with one empty probe table.
func fillingDB(t *testing.T) *DB {
	t.Helper()
	d := directOpen(t, filepath.Join(t.TempDir(), "relevo.db"), Options{})
	if _, err := d.sqlDB.Exec(`CREATE TABLE probe (body BLOB)`); err != nil {
		t.Fatalf("create probe: %v", err)
	}
	return d
}

func requireNoProbeRows(t *testing.T, d *DB) {
	t.Helper()
	var rows int
	if err := d.sqlDB.QueryRow(`SELECT COUNT(*) FROM probe`).Scan(&rows); err != nil {
		t.Fatalf("count probe: %v", err)
	}
	if rows != 0 {
		t.Errorf("the failed transaction kept %d rows, want 0", rows)
	}
}

// fillUp makes the open transaction run out of room and returns the error.
func fillUp(tx *Tx) error {
	if _, err := tx.exec(`PRAGMA max_page_count = 1`); err != nil {
		return err
	}
	_, err := tx.exec(`INSERT INTO probe (body) VALUES (zeroblob(1000000))`)
	if err == nil {
		return errors.New("the database took a blob it has no room for")
	}
	// The connection has room again, so only the guard can refuse what follows.
	_, _ = tx.conn.ExecContext(context.Background(), `PRAGMA max_page_count = 1000000`)
	return err
}

// TestNothingIsSavedAfterTheEngineEndsTheTransaction pins the worst case: the
// callback drops the full database's error and writes a row that would fit. The
// engine is in autocommit by then, so without the guard that row is saved
// although the transaction it belongs to is gone.
func TestNothingIsSavedAfterTheEngineEndsTheTransaction(t *testing.T) {
	tests := []struct {
		name  string
		write func(tx *Tx) error
	}{
		{"exec", func(tx *Tx) error {
			_, err := tx.exec(`INSERT INTO probe (body) VALUES ('small')`)
			return err
		}},
		{"query row", func(tx *Tx) error {
			var n int
			return tx.queryRow(`INSERT INTO probe (body) VALUES ('small') RETURNING 1`).Scan(&n)
		}},
		{"query on the connection", func(tx *Tx) error {
			rows, err := tx.conn.QueryContext(tx.ctx, `INSERT INTO probe (body) VALUES ('small') RETURNING 1`)
			if err != nil {
				return err
			}
			return rows.Close()
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := fillingDB(t)
			var first, later error
			err := d.Tx(func(tx *Tx) error {
				if _, err := tx.exec(`INSERT INTO probe (body) VALUES ('before')`); err != nil {
					return err
				}
				first = fillUp(tx)
				later = tt.write(tx)
				return nil
			})
			requireFullAlone(t, err)
			requireFullAlone(t, first)
			if !errors.Is(later, first) {
				t.Errorf("a later statement = %v, want the first error %v", later, first)
			}
			if !errors.Is(err, first) {
				t.Errorf("Tx = %v, want the first error %v", err, first)
			}
			requireNoProbeRows(t, d)
			requirePooledConnBegins(t, d)
		})
	}
}

// TestAStatementPreparedBeforeTheEndIsRefusedToo pins the statement's own check:
// one prepared while the transaction was open never goes through Prepare again.
func TestAStatementPreparedBeforeTheEndIsRefusedToo(t *testing.T) {
	d := fillingDB(t)
	err := d.Tx(func(tx *Tx) error {
		insert, err := tx.conn.PrepareContext(tx.ctx, `INSERT INTO probe (body) VALUES ('small')`)
		if err != nil {
			return err
		}
		defer func() { _ = insert.Close() }()
		first := fillUp(tx)
		if _, err := insert.ExecContext(tx.ctx); !errors.Is(err, first) {
			t.Errorf("prepared exec = %v, want the first error %v", err, first)
		}
		var n int
		if err := insert.QueryRowContext(tx.ctx).Scan(&n); !errors.Is(err, first) {
			t.Errorf("prepared query = %v, want the first error %v", err, first)
		}
		return nil
	})
	requireFullAlone(t, err)
	requireNoProbeRows(t, d)
}

// endlessSelect returns its first row at once and never finishes the second.
const endlessSelect = `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n) SELECT count(*) FROM n`

func TestAnInterruptedStatementEndsTheTransaction(t *testing.T) {
	d := fillingDB(t)
	err := d.Tx(func(tx *Tx) error {
		if _, err := tx.exec(`INSERT INTO probe (body) VALUES ('before')`); err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(tx.ctx, 50*time.Millisecond)
		defer cancel()
		var n int
		if err := tx.conn.QueryRowContext(ctx, endlessSelect).Scan(&n); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("endless select = %v, want the deadline", err)
		}
		_, _ = tx.exec(`INSERT INTO probe (body) VALUES ('after')`)
		return nil
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Tx = %v, want the interrupt's error", err)
	}
	requireNoProbeRows(t, d)
	requirePooledConnBegins(t, d)
}

// TestAFailedStatementAloneDoesNotEndTheTransaction pins the other side: an
// error after which SQLite keeps the transaction open still commits the rest.
func TestAFailedStatementAloneDoesNotEndTheTransaction(t *testing.T) {
	d := fillingDB(t)
	err := d.Tx(func(tx *Tx) error {
		if _, err := tx.exec(`INSERT INTO absent (body) VALUES (1)`); err == nil {
			t.Error("an insert into a missing table succeeded")
		}
		_, err := tx.exec(`INSERT INTO probe (body) VALUES ('kept')`)
		return err
	})
	if err != nil {
		t.Fatalf("Tx: %v", err)
	}
	var rows int
	if err := d.sqlDB.QueryRow(`SELECT COUNT(*) FROM probe`).Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("probe holds %d rows, %v, want 1", rows, err)
	}
}

// TestARefusedCommitLeavesNoOpenTransaction pins that a COMMIT SQLite refuses is
// rolled back, so the pooled connection can begin again.
func TestARefusedCommitLeavesNoOpenTransaction(t *testing.T) {
	d := fillingDB(t)
	// One connection, so the one that failed is the one that begins next.
	d.sqlDB.SetMaxOpenConns(1)
	if _, err := d.sqlDB.Exec(`CREATE TABLE child (of INTEGER REFERENCES probe(rowid) DEFERRABLE INITIALLY DEFERRED)`); err != nil {
		t.Fatalf("create child: %v", err)
	}
	err := d.Tx(func(tx *Tx) error {
		if _, err := tx.exec(`DROP TABLE child`); err != nil {
			return err
		}
		if _, err := tx.exec(`CREATE TABLE parent (id INTEGER PRIMARY KEY)`); err != nil {
			return err
		}
		if _, err := tx.exec(`CREATE TABLE child (of INTEGER REFERENCES parent(id) DEFERRABLE INITIALLY DEFERRED)`); err != nil {
			return err
		}
		_, err := tx.exec(`INSERT INTO child (of) VALUES (7)`)
		return err
	})
	if err == nil || !strings.Contains(err.Error(), "db: tx commit") {
		t.Fatalf("Tx = %v, want the refused commit", err)
	}
	requirePooledConnBegins(t, d)
}

// TestGuardFollowsEveryTransactionEdge pins that END commits like COMMIT and
// that a finished transaction's error does not reach the next one.
func TestGuardFollowsEveryTransactionEdge(t *testing.T) {
	d := fillingDB(t)
	conn, err := d.sqlDB.Conn(t.Context())
	if err != nil {
		t.Fatalf("Conn: %v", err)
	}
	defer func() { _ = conn.Close() }()
	run := func(stmt string) error {
		_, err := conn.ExecContext(t.Context(), stmt)
		return err
	}
	mustRun := func(stmt string) {
		t.Helper()
		if err := run(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	mustRun("BEGIN IMMEDIATE")
	mustRun("INSERT INTO probe (body) VALUES ('one')")
	mustRun("END")
	// Outside a transaction a failure is that statement's alone.
	_ = fillUp(&Tx{conn: conn, ctx: t.Context()})
	mustRun("DELETE FROM probe")
	mustRun("INSERT INTO probe (body) VALUES ('one')")

	mustRun("-- a comment first\n begin immediate")
	first := fillUp(&Tx{conn: conn, ctx: t.Context()})
	if err := run("COMMIT"); !errors.Is(err, first) {
		t.Errorf("COMMIT = %v, want the first error %v", err, first)
	}
	if err := rollback(t.Context(), conn); err != nil {
		t.Errorf("rollback = %v, want nil", err)
	}
	mustRun("INSERT INTO probe (body) VALUES ('two')")
	var rows int
	if err := conn.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM probe`).Scan(&rows); err != nil || rows != 2 {
		t.Fatalf("probe holds %d rows, %v, want 2", rows, err)
	}
}

// TestMigrationGivesUpAfterTheEngineEndsIt covers the writers that hold their
// own connection instead of a Tx.
func TestMigrationGivesUpAfterTheEngineEndsIt(t *testing.T) {
	d := fillingDB(t)
	conn, err := d.sqlDB.Conn(t.Context())
	if err != nil {
		t.Fatalf("Conn: %v", err)
	}
	defer func() { _ = conn.Close() }()
	if err := beginImmediate(t.Context(), conn); err != nil {
		t.Fatalf("begin: %v", err)
	}
	first := fillUp(&Tx{conn: conn, ctx: t.Context()})
	if _, err := conn.ExecContext(t.Context(), `INSERT INTO schema_version (version, applied_at) VALUES (9999, '')`); !errors.Is(err, first) {
		t.Errorf("recording the version = %v, want the first error %v", err, first)
	}
	_ = rollback(t.Context(), conn)

	fsys := fstest.MapFS{"migrations/9999_x.sql": {Data: []byte(
		`PRAGMA max_page_count = 1; INSERT INTO probe (body) VALUES (zeroblob(1000000));`)}}
	requireFullAlone(t, applyOneMigration(d.sqlDB, fsys, "9999_x.sql", 9999))
	var version sql.Null[int]
	if err := d.sqlDB.QueryRow(`SELECT MAX(version) FROM schema_version`).Scan(&version); err != nil || version.V == 9999 {
		t.Errorf("schema version = %v, %v, want the failed migration absent", version.V, err)
	}
}
