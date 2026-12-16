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
	path := filepath.Join(t.TempDir(), "relevo.db")
	d, err := db.OpenSplit(path, db.Options{})
	if err != nil {
		t.Fatalf("OpenSplit: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	raw := RawOpen(t, path)
	mustExec(t, raw, `INSERT INTO kv (key, value_json, updated_at) VALUES ('before', '0', '')`)

	w := CountWrites(t, path)
	if got := w.Rows(t); len(got) != 0 {
		t.Fatalf("a new recorder holds %v, want nothing", got)
	}
	mustExec(t, raw, `UPDATE kv SET value_json = value_json WHERE key = 'before'`)
	if err := d.Local().KVPut("here", []byte(`1`)); err != nil {
		t.Fatalf("KVPut: %v", err)
	}
	if got, want := w.Rows(t, "kv"), []string{"UPDATE kv", "INSERT kv"}; !slices.Equal(got, want) {
		t.Errorf("Rows(kv) = %v, want %v", got, want)
	}
	if got := w.Rows(t, "binding"); len(got) != 0 {
		t.Errorf("Rows(binding) = %v, want nothing", got)
	}
	w.Reset(t)
	if got := w.Rows(t); len(got) != 0 {
		t.Errorf("after a reset the recorder holds %v, want nothing", got)
	}
}
