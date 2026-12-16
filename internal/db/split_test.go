package db

import (
	"os"
	"path/filepath"
	"testing"
)

// TestSplitOpen pins that one split open yields two files at the same schema
// version: the same migrations run on both, so placement is a routing
// decision and never a schema fork.
func TestSplitOpen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "relevo.db")
	d, err := OpenSplit(path, Options{})
	if err != nil {
		t.Fatalf("OpenSplit: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })

	local := d.Local()
	if local == nil {
		t.Fatal("Local() = nil, want the machine-local file beside the database")
	}
	if got := SplitPath(path); got != filepath.Join(filepath.Dir(path), "relevo-local.db") {
		t.Errorf("SplitPath = %s, want the -local name beside the database", got)
	}
	if _, serr := os.Stat(local.Path()); serr != nil {
		t.Fatalf("stat the local file: %v", serr)
	}

	want := embeddedVersion(t)
	sharedHave, sharedKnow := d.SchemaVersions()
	localHave, localKnow := local.SchemaVersions()
	if sharedHave != want || localHave != want {
		t.Errorf("schema versions = shared %d, local %d, want both %d", sharedHave, localHave, want)
	}
	if sharedKnow != localKnow {
		t.Errorf("embedded migrations = shared %d, local %d, want the same binary's", sharedKnow, localKnow)
	}
	if sharedHave != localHave {
		t.Errorf("schema versions differ: shared %d, local %d", sharedHave, localHave)
	}
}

// TestSplitDonePinsTheGuardRead pins the read the re-exec guard stands on: false
// without the marker, true with it in the machine-local file, and false on a
// handle with no local file or none at all.
func TestSplitDonePinsTheGuardRead(t *testing.T) {
	d, err := OpenSplit(filepath.Join(t.TempDir(), "relevo.db"), Options{})
	if err != nil {
		t.Fatalf("OpenSplit: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	if err := d.KVPut(splitKVKey, []byte(`{}`)); err != nil {
		t.Fatalf("KVPut shared: %v", err)
	}
	if d.SplitDone() {
		t.Error("SplitDone = true with the marker on the shared file only, want false")
	}
	if err := d.Local().KVPut(splitKVKey, []byte(`{}`)); err != nil {
		t.Fatalf("KVPut local: %v", err)
	}
	if !d.SplitDone() {
		t.Error("SplitDone = false with the marker in the local file, want true")
	}
	if d.Local().SplitDone() {
		t.Error("SplitDone on a handle with no local file = true, want false")
	}
	var nilDB *DB
	if nilDB.SplitDone() {
		t.Error("SplitDone on a nil handle = true, want false")
	}
}

// TestOriginSchemaIsKeptInTheLocalFile pins where the schema versions other
// installations were seen at live: they describe this machine's view.
func TestOriginSchemaIsKeptInTheLocalFile(t *testing.T) {
	d, err := OpenSplit(filepath.Join(t.TempDir(), "relevo.db"), Options{})
	if err != nil {
		t.Fatalf("OpenSplit: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	if err := d.NoteOriginSchema("zen", 31); err != nil {
		t.Fatalf("NoteOriginSchema: %v", err)
	}
	if _, ok, err := d.KVGet(originSchemaKey); err != nil || ok {
		t.Errorf("shared file holds %s (present %t, err %v), want it only in the local file", originSchemaKey, ok, err)
	}
	if got, err := d.OriginSchemas(); err != nil || got["zen"] != 31 {
		t.Errorf("OriginSchemas = (%v, %v), want zen at 31", got, err)
	}
}
