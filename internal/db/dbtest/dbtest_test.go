package dbtest

import (
	"path/filepath"
	"testing"

	"github.com/fuad-daoud/relevo/internal/db"
)

// TestRawOpenUsesTheSelectedEngine pins the raw-driver seam: RawOpen hands back
// a working pool on the caller's path, without giving it a schema.
func TestRawOpenUsesTheSelectedEngine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "raw.db")
	pool := RawOpen(t, path)
	if _, err := pool.Exec(`CREATE TABLE t (n INTEGER)`); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := pool.Exec(`INSERT INTO t (n) VALUES (1)`); err != nil {
		t.Fatalf("insert: %v", err)
	}
	var n int
	if err := pool.QueryRow(`SELECT count(*) FROM t`).Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 1 {
		t.Errorf("count = %d, want 1", n)
	}
}

// TestCheckNoOpenHandlesFailsOnAHandleLeftOpen pins the guard Main runs after
// the tests: a handle still open fails the binary, and closing it clears it.
func TestCheckNoOpenHandlesFailsOnAHandleLeftOpen(t *testing.T) {
	if code := checkNoOpenHandles(); code != 0 {
		t.Fatalf("checkNoOpenHandles with nothing open = %d, want 0", code)
	}
	d, err := db.Open(filepath.Join(t.TempDir(), "left-open.db"), db.Options{})
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	if code := checkNoOpenHandles(); code != 1 {
		t.Errorf("checkNoOpenHandles with a handle open = %d, want 1", code)
	}
	if err := d.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if code := checkNoOpenHandles(); code != 0 {
		t.Errorf("checkNoOpenHandles after the close = %d, want 0", code)
	}
}
