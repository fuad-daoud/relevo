package config

import (
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/db/dbtest"
	"github.com/fuad-daoud/relevo/internal/entry"
	"github.com/fuad-daoud/relevo/internal/hlc"
)

// TestConflictsAreToldUntilSeen pins the names, the times and that one which came while the
// list was shown is still told.
func TestConflictsAreToldUntilSeen(t *testing.T) {
	t.Parallel()
	s := openBoundStore(t)
	if _, err := dbtest.RawOpen(t, db.SharedPath(s.db.Dir())).Exec(`UPDATE machine SET name = 'tower' WHERE id = ?`, s.db.Machine()); err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	add := func(key string, rev int64) {
		t.Helper()
		if err := s.db.Tx(func(tx *db.Tx) error {
			return tx.ConflictAdd(db.Conflict{
				Key: key, LostRev: rev, At: at,
				Kept: entry.Edit{Stamp: hlc.At(at.Add(time.Minute)), Machine: s.db.Machine()},
				Lost: entry.Edit{Stamp: hlc.At(at), Machine: "01GONE"},
			})
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.ConflictsSeen(nil); err != nil {
		t.Fatal(err)
	}
	add("policy", 3)
	shown, err := s.Conflicts()
	if err != nil || len(shown) != 1 {
		t.Fatalf("Conflicts = %+v, %v, want one", shown, err)
	}
	c := shown[0]
	if c.Key != "policy" || c.Rev != 3 || c.Lost != (Edit{"01GONE", at}) || c.Kept != (Edit{"tower", at.Add(time.Minute)}) {
		t.Errorf("the conflict is %+v", c)
	}
	add("servers/zen", 4)
	if err := s.ConflictsSeen(shown); err != nil {
		t.Fatal(err)
	}
	if left, err := s.Conflicts(); err != nil || len(left) != 1 || left[0].Key != "servers/zen" {
		t.Errorf("Conflicts = %+v, %v, want the one that came since", left, err)
	}
}
