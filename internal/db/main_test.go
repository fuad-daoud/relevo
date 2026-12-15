package db_test

import (
	"fmt"
	"os"
	"testing"

	"github.com/fuad-daoud/relevo/internal/db/dbtest"
)

// The lock-helper protocol turns the test binary into the second process the
// open-lock tests need: it takes the named path's open lock and blocks until the
// parent kills it.
const (
	lockHelperEnv      = "RELEVO_LOCK_HELPER"
	lockHelperPathEnv  = "RELEVO_LOCK_HELPER_PATH"
	lockHelperReadyEnv = "RELEVO_LOCK_HELPER_READY"
)

// runLockHelper is the test binary acting as a second process: it holds
// relevo's open lock file with no engine at all, writes the ready file and then
// blocks until killed.
func runLockHelper() int {
	path := os.Getenv(lockHelperPathEnv)
	// The database file exists, so a read-only open reaches the lock instead of
	// stopping at the missing file, but no engine holds it.
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		fmt.Fprintln(os.Stderr, "lock helper create db:", err)
		return 1
	}
	f, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		fmt.Fprintln(os.Stderr, "lock helper open lock file:", err)
		return 1
	}
	if err := lockFileFlock(f); err != nil {
		fmt.Fprintln(os.Stderr, "lock helper flock:", err)
		return 1
	}
	if ready := os.Getenv(lockHelperReadyEnv); ready != "" {
		if werr := os.WriteFile(ready, []byte("ready\n"), 0o600); werr != nil {
			fmt.Fprintln(os.Stderr, "lock helper ready:", werr)
			return 1
		}
	}
	select {}
}

// TestMain runs this package as every database-backed package runs
// (dbtest.Main): a fresh Open copies a once-migrated template instead of
// migrating, and RELEVO_DBTEST_OWNER reaches every database through an
// in-process owner. The helper dispatch runs first, so a child process opens
// its database directly and installs nothing.
func TestMain(m *testing.M) {
	if os.Getenv(lockHelperEnv) != "" {
		os.Exit(runLockHelper())
	}
	os.Exit(dbtest.Main(m))
}
