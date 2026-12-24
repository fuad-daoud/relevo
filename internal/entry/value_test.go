package entry_test

import (
	"testing"

	"github.com/fuad-daoud/relevo/internal/entry"
)

// TestOneOfTwoEditsHolds pins that every machine keeps the same one of two edits, in whichever
// order they come, and that no edit replaces itself.
func TestOneOfTwoEditsHolds(t *testing.T) {
	early, late, sameTime := entry.Edit{Stamp: 1, Machine: "b"}, entry.Edit{Stamp: 2, Machine: "a"}, entry.Edit{Stamp: 1, Machine: "c"}
	for _, c := range []struct{ holds, over entry.Edit }{{late, early}, {sameTime, early}, {late, sameTime}} {
		if !c.holds.Newer(c.over) || c.over.Newer(c.holds) {
			t.Errorf("%+v does not hold over %+v", c.holds, c.over)
		}
	}
	if early.Newer(early) {
		t.Error("an edit is newer than itself")
	}
}
