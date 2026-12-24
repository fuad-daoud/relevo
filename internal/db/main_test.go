package db_test

import (
	"os"
	"testing"

	"github.com/fuad-daoud/relevo/internal/db/dbtest"
)

// TestMain runs this package as every database-backed package runs
// (dbtest.Main). The helper dispatch runs first, so a child process is one
// relevo and not another run of the tests.
func TestMain(m *testing.M) {
	if mode := os.Getenv(childModeEnv); mode != "" {
		os.Exit(runChild(mode))
	}
	os.Exit(dbtest.Main(m))
}
