package db_test

import (
	"os"
	"testing"

	"github.com/fuad-daoud/relevo/internal/db/dbtest"
)

// TestMain runs this package as every database-backed package runs
// (dbtest.Main): a fresh Open copies a once-migrated template instead of
// migrating. The helper dispatch runs first, so a child process installs no
// template and opens its database the way a real one does.
func TestMain(m *testing.M) {
	if mode := os.Getenv(childModeEnv); mode != "" {
		os.Exit(runChild(mode))
	}
	os.Exit(dbtest.Main(m))
}
