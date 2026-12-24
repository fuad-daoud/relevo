package relevo

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/config"
	"github.com/fuad-daoud/relevo/internal/db"
)

// auditStore is a store over a fresh database, with a pinned clock, for the
// tests that write real revisions.
func auditStore(t *testing.T) *config.Store {
	t.Helper()
	d, err := db.Open(filepath.Join(t.TempDir(), "stores"), db.Options{Machine: "01MACHINE"})
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return config.Open(d).WithClock(func() time.Time { return time.Date(2026, 9, 26, 12, 0, 0, 0, time.UTC) })
}
