package dbtest

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/fuad-daoud/relevo/internal/db"
)

// TestInstallSetsAndClears pins the contract a TestMain depends on: a fresh
// Open is a copy of the template, and cleanup removes the template directory.
func TestInstallSetsAndClears(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)

	cleanup, err := Install()
	if err != nil {
		t.Fatalf("Install: %v", err)
	}
	t.Cleanup(cleanup)

	entries, err := os.ReadDir(tmp)
	if err != nil {
		t.Fatalf("read temp dir: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("Install left %d entries in the temp dir, want 1", len(entries))
	}
	dir := filepath.Join(tmp, entries[0].Name())
	tplBytes, err := os.ReadFile(filepath.Join(dir, "template.db"))
	if err != nil {
		t.Fatalf("read template: %v", err)
	}

	fresh := filepath.Join(tmp, "fresh.db")
	d, err := db.Open(fresh)
	if err != nil {
		t.Fatalf("Open fresh: %v", err)
	}
	if err := d.Close(); err != nil {
		t.Fatalf("Close fresh: %v", err)
	}
	freshBytes, err := os.ReadFile(fresh)
	if err != nil {
		t.Fatalf("read fresh: %v", err)
	}
	if !bytes.Equal(freshBytes, tplBytes) {
		t.Errorf("a fresh Open is not a byte copy of the template")
	}

	cleanup()

	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("template directory still present after cleanup: %v", err)
	}
}

// TestRawOpenUsesTheSelectedEngine pins the raw-driver seam: RawOpen hands back
// a working pool on the caller's path, without migrating it.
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
	d, err := db.Open(filepath.Join(t.TempDir(), "left-open.db"))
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
