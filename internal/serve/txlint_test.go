package serve

import (
	"path/filepath"
	"testing"

	"github.com/fuad-daoud/relevo/internal/db/dbtest"
	"github.com/fuad-daoud/relevo/internal/git"
	"github.com/fuad-daoud/relevo/internal/relevo"
	"github.com/fuad-daoud/relevo/internal/spawn"
)

// TestTheSeamsWatchForOpenTransactions pins that every call out of the process
// this package's tests make is one the transaction lint sees, the real git's
// included.
func TestTheSeamsWatchForOpenTransactions(t *testing.T) {
	// A program that is not there: this calls every method, the destructive ones
	// included.
	dbtest.RequireTxLint[relevo.Git](t, git.NewClient(filepath.Join(t.TempDir(), "no-git"), 0, 0))
	dbtest.RequireTxLint[spawn.Runner](t, newScriptRunner())
	dbtest.RequireTxLint[spawn.Runner](t, aliveRunner{})
}
