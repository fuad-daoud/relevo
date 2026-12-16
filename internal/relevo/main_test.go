package relevo

import (
	"os"
	"testing"

	"github.com/fuad-daoud/relevo/internal/git"

	"github.com/fuad-daoud/relevo/internal/db/dbtest"
)

func TestMain(m *testing.M) {
	git.SetObserver(dbtest.TxLint)
	os.Exit(dbtest.Main(m))
}
