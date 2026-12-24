package dbtest

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/fuad-daoud/relevo/internal/db"
)

// TestCountWritesSeesBothFilesAndAnUnchangedRow pins what the ceiling tests rest on: a
// write to either file is recorded under its table, so is an update that changes
// nothing, and what came before the recorder or a reset is not.
func TestCountWritesSeesBothFilesAndAnUnchangedRow(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stores")
	d, err := db.Open(path, db.Options{})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	raw := RawOpen(t, db.SharedPath(path))
	mustExec(t, raw, `INSERT INTO store_meta (key, value) VALUES ('before', '0')`)

	w := CountWrites(t, path)
	if got := w.Rows(t); len(got) != 0 {
		t.Fatalf("a new recorder holds %v, want nothing", got)
	}
	mustExec(t, raw, `UPDATE store_meta SET value = value WHERE key = 'before'`)
	if err := d.KVPut("here", []byte(`1`)); err != nil {
		t.Fatalf("KVPut: %v", err)
	}
	if got, want := w.Rows(t, "store_meta", "kv"), []string{"UPDATE store_meta", "INSERT kv"}; !slices.Equal(got, want) {
		t.Errorf("Rows(store_meta, kv) = %v, want %v", got, want)
	}
	if got := w.Rows(t, "binding"); len(got) != 0 {
		t.Errorf("Rows(binding) = %v, want nothing", got)
	}
	w.Reset(t)
	if got := w.Rows(t); len(got) != 0 {
		t.Errorf("after a reset the recorder holds %v, want nothing", got)
	}
}
