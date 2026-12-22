package relevo

import (
	"testing"

	"github.com/fuad-daoud/relevo/internal/db/dbtest"
	"github.com/fuad-daoud/relevo/internal/spawn"
)

// TestTheFakesWatchForOpenTransactions pins that every call out of the process
// this package's tests make is one the transaction lint sees.
func TestTheFakesWatchForOpenTransactions(t *testing.T) {
	dbtest.RequireTxLint[Git](t, &fakeGit{})
	dbtest.RequireTxLint[RemoteClient](t, &fakeRemote{})
	dbtest.RequireTxLint[spawn.Runner](t, newFakeRunner())
	dbtest.RequireTxLint[spawn.AliveBatchProber](t, newFakeRunner())
	dbtest.RequireTxLint[spawn.TokenFinder](t, newFakeRunner())
	dbtest.RequireTxLint[spawn.ScopeProber](t, newFakeRunner())
	dbtest.RequireTxLint[spawn.ScopeStopper](t, newFakeRunner())
	dbtest.RequireTxLint[spawn.ScopeResultProber](t, newFakeRunner())
}
