package doctor

import (
	"testing"

	"github.com/fuad-daoud/relevo/internal/db"
)

// TestEngineCheckNamesTheEngine pins the row a report carries: the engine this
// build opens databases with, and never a warning about it.
func TestEngineCheckNamesTheEngine(t *testing.T) {
	c := engineCheck(db.EngineStatus(t.TempDir()))
	if c.Severity != SevOK || c.Detail != "sqlite" || c.Fix != "" {
		t.Errorf("engine row = %+v, want an ok row naming sqlite", c)
	}
}
