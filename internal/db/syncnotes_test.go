package db_test

import (
	"errors"
	"reflect"
	"testing"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/entry"
)

// TestSyncNotesArePrivate pins that the notes of this machine's exchanges change nothing in the
// shared database, and are out of reach for a handle on that one alone.
func TestSyncNotesArePrivate(t *testing.T) {
	t.Parallel()
	d := openedList(t)
	if n, err := d.SyncNotes(); err != nil || !reflect.DeepEqual(n, db.SyncNotes{}) {
		t.Errorf("the notes of a new store = %+v, %v, want none", n, err)
	}
	before, err := d.ListHeads()
	if err != nil {
		t.Fatal(err)
	}
	want := db.SyncNotes{OldCopy: &entry.Head{List: "01A", Machine: thisMachine, Number: 7, Hash: [32]byte{1, 2}}, Stopped: map[string][]string{otherMachine: {"01B"}}}
	if err := d.NoteSync(func(n *db.SyncNotes) { *n = want }); err != nil {
		t.Fatal(err)
	}
	if n, err := d.SyncNotes(); err != nil || !reflect.DeepEqual(n, want) {
		t.Errorf("SyncNotes = %+v, %v, want %+v", n, err, want)
	}
	if err := d.NoteSync(func(n *db.SyncNotes) { n.OldCopy = nil }); err != nil {
		t.Fatal(err)
	}
	if n, err := d.SyncNotes(); err != nil || n.OldCopy != nil || len(n.Stopped) != 1 {
		t.Errorf("SyncNotes = %+v, %v, want the lists that stop and no old copy", n, err)
	}
	if after, err := d.ListHeads(); err != nil || !reflect.DeepEqual(before, after) {
		t.Errorf("the lists went from %+v to %+v, %v", before, after, err)
	}

	if _, err := d.SharedOnly().SyncNotes(); !errors.Is(err, db.ErrSharedOnly) {
		t.Errorf("SyncNotes without the private database = %v, want ErrSharedOnly", err)
	}
	if err := d.SharedOnly().NoteSync(func(*db.SyncNotes) {}); !errors.Is(err, db.ErrSharedOnly) {
		t.Errorf("NoteSync without the private database = %v, want ErrSharedOnly", err)
	}
	if err := d.KVPut("sync.notes", []byte(`[]`)); err != nil {
		t.Fatal(err)
	}
	if _, err := d.SyncNotes(); err == nil {
		t.Error("notes that cannot be read are no error")
	}
	if old, err := d.OldCopy(); err == nil || old {
		t.Errorf("OldCopy = %t, %v, want that nobody can tell", old, err)
	}
	if err := d.NoteSync(func(*db.SyncNotes) {}); err == nil {
		t.Error("notes that cannot be read are written over")
	}
}
