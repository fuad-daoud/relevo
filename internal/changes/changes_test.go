package changes_test

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/changes"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/entry"
	"github.com/fuad-daoud/relevo/internal/keys"
)

// TestAListIsReadAndCheckedWithoutSecrets takes a list the way one that sends it does: from
// a handle that cannot read this machine's secrets, entry by entry up to the head, each
// following the one before it under the key that the head names.
func TestAListIsReadAndCheckedWithoutSecrets(t *testing.T) {
	full, err := db.Open(filepath.Join(t.TempDir(), "stores"), db.Options{Machine: "01MACHINE", Label: "laptop"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = full.Close() })
	d, now := full.SharedOnly(), time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	for i, want := range []bool{true, false} {
		if made, err := changes.Open(d, now); err != nil || made != want {
			t.Fatalf("open %d = %v, %v, want %v", i+1, made, err, want)
		}
	}
	var last changes.Entry
	for _, state := range []string{"present", "removed"} {
		if err := d.Tx(func(tx *db.Tx) (err error) {
			last, err = changes.Append(tx, now, entry.KindMachine, "01FAR", entry.Machine{Name: "far", State: state}, nil)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}

	heads, err := changes.Heads(d)
	if err != nil || len(heads) != 1 || heads[0].Number != 3 || heads[0].Hash != last.Hash || heads[0].Machine != "01MACHINE" {
		t.Fatalf("Heads = %+v, %v, want one list that ends with entry 3", heads, err)
	}
	var prev [32]byte
	for n := int64(0); n < heads[0].Number; n++ {
		got, err := changes.Read(d, heads[0].List, n, 1)
		if err != nil || len(got) != 1 || got[0].Number != n+1 {
			t.Fatalf("Read after %d = %+v, %v, want the next one", n, got, err)
		}
		if err := changes.Verify(heads[0].PublicKey, prev, got[0]); err != nil {
			t.Errorf("entry %d: %v", n+1, err)
		}
		if changes.Verify(heads[0].PublicKey, [32]byte{1}, got[0]) == nil {
			t.Errorf("entry %d follows anything", n+1)
		}
		if prev = changes.Hash(prev, got[0]); prev != got[0].Hash {
			t.Errorf("entry %d has another hash than its own", n+1)
		}
	}
}

// TestResignMakesOneListUnderTheNewKey signs a list again and checks it as another machine
// would, from its first entry.
func TestResignMakesOneListUnderTheNewKey(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "stores"), db.Options{Machine: "01MACHINE", Label: "laptop"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	for _, name := range []string{"laptop", "lap"} {
		if err := d.Tx(func(tx *db.Tx) error { return tx.InstallationTouch("01MACHINE", name, now) }); err != nil {
			t.Fatal(err)
		}
	}
	key, err := keys.Generate()
	if err != nil {
		t.Fatal(err)
	}
	before, err := changes.Heads(d)
	if err == nil {
		err = d.Tx(func(tx *db.Tx) error { return changes.Resign(tx, key) })
	}
	if err != nil {
		t.Fatal(err)
	}
	heads, err := changes.Heads(d)
	if err != nil || len(heads) != 1 || len(before) != 1 || heads[0].Number != before[0].Number ||
		heads[0].PublicKey != keys.MarshalPublic(key.Public, "") || heads[0].PublicKey == before[0].PublicKey {
		t.Fatalf("Heads = %+v, %v, want the list of %+v under the new key", heads, err, before)
	}
	all, err := changes.Read(d, heads[0].List, 0, 1<<20)
	if err != nil || int64(len(all)) != heads[0].Number {
		t.Fatalf("Read = %d entries, %v", len(all), err)
	}
	var prev [32]byte
	for _, e := range all {
		if err := changes.Verify(heads[0].PublicKey, prev, e); err != nil {
			t.Errorf("entry %d: %v", e.Number, err)
		}
		prev = e.Hash
	}
}
