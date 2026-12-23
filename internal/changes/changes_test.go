package changes_test

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/changes"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/entry"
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
	for after, want := range map[int64]int{0: 3, 2: 1, 3: 0} {
		if got, err := changes.Batch(d, heads[0].List, after); err != nil || len(got) != want {
			t.Errorf("a batch after %d has %d entries, %v, want %d", after, len(got), err, want)
		}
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
