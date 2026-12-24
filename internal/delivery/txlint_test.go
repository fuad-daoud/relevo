package delivery

import (
	"net/http"
	"testing"

	"github.com/fuad-daoud/relevo/internal/db/dbtest"
	"github.com/fuad-daoud/relevo/internal/usage"
)

// TestTheFakesWatchForOpenTransactions pins that every process this package's
// tests start, and every request they make, is one the transaction lint sees.
func TestTheFakesWatchForOpenTransactions(t *testing.T) {
	dbtest.RequireTxLint[usage.Exec](t, &fakeSqliteExec{})
	dbtest.RequireTxLint[usage.Exec](t, &fakeFinderExec{})
	dbtest.RequireTxLint[EnvExec](t, &fakeEnvExec{})
	dbtest.RequireTxLint[http.RoundTripper](t, http.DefaultTransport)
}
