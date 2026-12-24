// Package dbtest holds what every database-backed test binary checks of itself,
// and the helpers that look at a database from outside.
package dbtest

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/fuad-daoud/relevo/internal/db"
)

// Main runs the tests and returns their exit code, failing a binary that left a
// database open, took its locks in the wrong order, left the process inside a write
// transaction or wrote a shared row that the list of changes does not tell of. A binary's TestMain is os.Exit(dbtest.Main(m)).
func Main(m *testing.M) int {
	watchLockOrder()
	watchTold()
	code := m.Run()
	if code == 0 {
		code = max(checkNoOpenHandles(), lockOrder.check(), outside.check(), untold.check())
	}
	return code
}

// checkNoOpenHandles fails the binary when a test left a database open: each
// leaked handle keeps the engine's page cache and descriptors for the rest of
// the run, and a package's leaks together outgrow the machines that run it.
func checkNoOpenHandles() int {
	open := db.OpenHandles()
	if len(open) == 0 {
		return 0
	}
	fmt.Fprintf(os.Stderr, "dbtest: %d database handle(s) still open after the tests; close each store (storetest.New) and handle (t.Cleanup):\n", len(open))
	for _, p := range open {
		fmt.Fprintln(os.Stderr, "  "+p)
	}
	return 1
}

// RawOpen opens one database file with the package's engine and no schema, so a
// test can drive the raw driver directly. It registers a cleanup that closes the pool. What
// is written this way is in no list, so nobody checks that such a database tells of it.
func RawOpen(t testing.TB, path string) *sql.DB {
	t.Helper()
	handWritten.Store(filepath.Dir(path), true)
	pool, err := db.OpenRaw(path)
	if err != nil {
		t.Fatalf("OpenRaw: %v", err)
	}
	t.Cleanup(func() { _ = pool.Close() })
	return pool
}
