package db

import (
	"os"
	"path/filepath"
	"testing"
	"time"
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

// TestSecretStoreKeepsSecretsInTheLocalFile pins which file a secret lands in: the
// machine's own, and never the shared one beside it.
func TestSecretStoreKeepsSecretsInTheLocalFile(t *testing.T) {
	d, err := OpenSplit(filepath.Join(t.TempDir(), "relevo.db"), Options{})
	if err != nil {
		t.Fatalf("OpenSplit: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	s := SecretStore{DB: d}
	if err := s.SecretPut("client.key", []byte("k"), time.Now()); err != nil {
		t.Fatalf("SecretPut: %v", err)
	}
	if got, ok, err := s.SecretGet("client.key"); err != nil || !ok || string(got) != "k" {
		t.Errorf("SecretGet = %q, %v, %v, want the stored value", got, ok, err)
	}
	if names, err := s.SecretNames(); err != nil || len(names) != 1 {
		t.Errorf("SecretNames = %v, %v, want the one name", names, err)
	}
	if _, ok, err := d.SecretGet("client.key"); err != nil || ok {
		t.Errorf("the shared file holds the secret (present %v, err %v)", ok, err)
	}
	if err := s.SecretDelete("client.key"); err != nil {
		t.Fatalf("SecretDelete: %v", err)
	}
	if _, ok, err := s.SecretGet("client.key"); err != nil || ok {
		t.Errorf("SecretGet after the delete = present %v, %v, want absent", ok, err)
	}
}
