package db_test

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/hlc"
)

// clockDB opens the database at path, closed when the test ends.
func clockDB(t *testing.T, path string) *db.DB {
	t.Helper()
	d, err := db.Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d
}

// nextStamp issues one stamp in a transaction of its own.
func nextStamp(d *db.DB, now time.Time) (hlc.Stamp, error) {
	var stamp hlc.Stamp
	err := d.Tx(func(tx *db.Tx) error {
		var err error
		stamp, err = hlc.Next(tx.Clock(), now)
		return err
	})
	return stamp, err
}

func printStamps(d *db.DB, n int) error {
	lag, err := time.ParseDuration(os.Getenv(childLagEnv))
	if err != nil {
		return err
	}
	for range n {
		stamp, err := nextStamp(d, time.Now().Add(-lag))
		if err != nil {
			return err
		}
		fmt.Println(stamp)
	}
	return nil
}

// TestTwoProcessesNeverShareAStamp runs three processes that stamp at once on
// one file, one of them with a wall clock an hour behind. No stamp is issued
// twice, none is at or below the position saved before they started, and every
// process sees its own stamps rise. It holds too when the saved position is
// ahead of every wall clock, where only the counter tells stamps apart.
func TestTwoProcessesNeverShareAStamp(t *testing.T) {
	for name, ahead := range map[string]time.Duration{
		"the saved position is behind the wall clock": -time.Hour,
		"the saved position is ahead of every clock":  24 * time.Hour,
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "relevo.db")
			d := clockDB(t, path)
			saved, err := nextStamp(d, time.Now().Add(ahead))
			if err != nil {
				t.Fatalf("the saved position: %v", err)
			}

			var children []*child
			for _, lag := range []string{"0s", "0s", "1h"} {
				t.Setenv(childLagEnv, lag)
				children = append(children, startChild(t, childStamps, path))
			}
			for _, c := range children {
				_ = c.start.Close()
			}

			var all []hlc.Stamp
			for i, c := range children {
				if err := c.wait(); err != nil {
					t.Fatalf("process %d: %v: %s", i, err, c.errOut)
				}
				last := saved
				for _, line := range strings.Fields(c.out.String()) {
					stamp, err := hlc.ParseStamp(line)
					if err != nil {
						t.Fatalf("process %d: %v", i, err)
					}
					if stamp <= last {
						t.Fatalf("process %d was given %d after %d", i, stamp, last)
					}
					last = stamp
					all = append(all, stamp)
				}
			}
			slices.Sort(all)
			if got, want := len(slices.Compact(slices.Clone(all))), len(children)*childTxs; got != want {
				t.Errorf("%d different stamps, want %d: one was issued twice", got, want)
			}
			if next, err := nextStamp(d, time.Unix(0, 0)); err != nil || next <= all[len(all)-1] {
				t.Errorf("the next stamp = %d, %v, want it above %d", next, err, all[len(all)-1])
			}
		})
	}
}

// TestARolledBackEditGivesItsStampBack pins that the position moves with the
// transaction: one whose write was undone leaves no gap and spends nothing.
func TestARolledBackEditGivesItsStampBack(t *testing.T) {
	d := clockDB(t, filepath.Join(t.TempDir(), "relevo.db"))
	now := time.Date(2026, 10, 12, 9, 0, 0, 0, time.UTC)
	first, err := nextStamp(d, now)
	if err != nil {
		t.Fatalf("first stamp: %v", err)
	}
	undone := errors.New("the edit failed")
	if err := d.Tx(func(tx *db.Tx) error {
		if _, err := hlc.Next(tx.Clock(), now); err != nil {
			return err
		}
		return undone
	}); !errors.Is(err, undone) {
		t.Fatalf("Tx = %v, want %v", err, undone)
	}
	if next, err := nextStamp(d, now); err != nil || next != first+1 {
		t.Errorf("stamp after the rollback = %d, %v, want %d", next, err, first+1)
	}
}

// TestClockRefusesAPositionItCannotRead pins that a stored position of another
// shape stops the edit. Taken for none, it would issue every used stamp again.
func TestClockRefusesAPositionItCannotRead(t *testing.T) {
	for stored, want := range map[string]error{
		`7`:             db.ErrInvalid,
		`{"stamp":"7"}`: db.ErrInvalid,
		`"soon"`:        hlc.ErrInvalid,
		`""`:            hlc.ErrInvalid,
	} {
		t.Run(stored, func(t *testing.T) {
			d := clockDB(t, filepath.Join(t.TempDir(), "relevo.db"))
			if err := d.KVPut("sync.hybrid_clock.v1", []byte(stored)); err != nil {
				t.Fatalf("KVPut: %v", err)
			}
			if stamp, err := nextStamp(d, time.Now()); !errors.Is(err, want) {
				t.Errorf("stamp = %d, %v, want %v", stamp, err, want)
			}
		})
	}
}

// TestClockContinuesFromAStoredPosition pins the row and the text the position
// is kept in: a file written before this build goes on above its own stamps.
func TestClockContinuesFromAStoredPosition(t *testing.T) {
	d := clockDB(t, filepath.Join(t.TempDir(), "relevo.db"))
	if err := d.KVPut("sync.hybrid_clock.v1", []byte(`"9000000000000000000"`)); err != nil {
		t.Fatalf("KVPut: %v", err)
	}
	if stamp, err := nextStamp(d, time.Now()); err != nil || stamp != 9000000000000000001 {
		t.Errorf("stamp = %d, %v, want 9000000000000000001", stamp, err)
	}
	if raw, ok, err := d.KVGet("sync.hybrid_clock.v1"); err != nil || !ok || string(raw) != `"9000000000000000001"` {
		t.Errorf("stored position = %s, %v, %v", raw, ok, err)
	}
}
