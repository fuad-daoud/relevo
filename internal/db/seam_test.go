package db

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
)

// TestForeignKeysAreOnForEveryPooledConnection pins the per-connection pragma:
// every connection the pool hands out enforces foreign keys, not only the first,
// so a delete cascades from binding_record to its round_file rows.
func TestForeignKeysAreOnForEveryPooledConnection(t *testing.T) {
	d := openTestDB(t)
	ctx := context.Background()

	conns := make([]*sql.Conn, 0, 3)
	for i := 0; i < 3; i++ {
		c, err := d.sqlDB.Conn(ctx)
		if err != nil {
			t.Fatalf("Conn %d: %v", i, err)
		}
		conns = append(conns, c)
		t.Cleanup(func() { _ = c.Close() })
	}
	for i, c := range conns {
		var fk int
		if err := c.QueryRowContext(ctx, `PRAGMA foreign_keys`).Scan(&fk); err != nil {
			t.Fatalf("connection %d: PRAGMA foreign_keys: %v", i, err)
		}
		if fk != 1 {
			t.Errorf("connection %d: foreign_keys = %d, want 1", i, fk)
		}
	}

	recordID, err := d.RecordPut(testRecord("cascade"))
	if err != nil {
		t.Fatalf("RecordPut: %v", err)
	}
	insertPlainRoundFile(t, d, recordID, "cascade.jsonl", "body\n")

	if _, err := d.sqlDB.ExecContext(ctx, `DELETE FROM binding_record WHERE id = ?`, recordID); err != nil {
		t.Fatalf("delete binding_record: %v", err)
	}
	var n int
	if err := d.sqlDB.QueryRowContext(ctx, `SELECT count(*) FROM round_file WHERE record_id = ?`, recordID).Scan(&n); err != nil {
		t.Fatalf("count round_file: %v", err)
	}
	if n != 0 {
		t.Errorf("round_file rows = %d, want 0: the foreign-key cascade is off", n)
	}
}

// TestReadOnlyHandleRefusesWritesOnEveryConnection pins that a read-only handle
// refuses a write on each pooled connection, not only the first.
func TestReadOnlyHandleRefusesWritesOnEveryConnection(t *testing.T) {
	path := filepath.Join(t.TempDir(), "relevo.db")
	d, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := d.Close(); err != nil {
		t.Fatalf("close the writable handle: %v", err)
	}

	ro, err := OpenReadOnly(path)
	if err != nil {
		t.Fatalf("OpenReadOnly: %v", err)
	}
	t.Cleanup(func() { _ = ro.Close() })

	ctx := context.Background()
	conns := make([]*sql.Conn, 0, 3)
	for i := 0; i < 3; i++ {
		c, err := ro.sqlDB.Conn(ctx)
		if err != nil {
			t.Fatalf("Conn %d: %v", i, err)
		}
		conns = append(conns, c)
		t.Cleanup(func() { _ = c.Close() })
	}
	for i, c := range conns {
		if _, err := c.ExecContext(ctx, `INSERT INTO schema_version (version, applied_at) VALUES (99999, '2026-01-01T00:00:00.000Z')`); err == nil {
			t.Errorf("connection %d accepted a write, want a refusal", i)
		}
	}
}

// handlesOn is how many open handles this process holds on path.
func handlesOn(path string) int {
	openHandles.Lock()
	defer openHandles.Unlock()
	return openHandles.paths[canonicalPath(path)]
}

// TestTwoHandlesOnOnePathAreCounted pins the per-path handle count.
func TestTwoHandlesOnOnePathAreCounted(t *testing.T) {
	path := filepath.Join(t.TempDir(), "relevo.db")
	d1 := directOpen(t, path, Options{})
	d2 := directOpen(t, path, Options{})

	if got := handlesOn(path); got != 2 {
		t.Errorf("handlesOn with two handles = %d, want 2", got)
	}
	if err := d1.Close(); err != nil {
		t.Fatalf("close d1: %v", err)
	}
	if got := handlesOn(path); got != 1 {
		t.Errorf("handlesOn after one close = %d, want 1", got)
	}
	if err := d2.Close(); err != nil {
		t.Fatalf("close d2: %v", err)
	}
	if got := handlesOn(path); got != 0 {
		t.Errorf("handlesOn after both close = %d, want 0", got)
	}
}
