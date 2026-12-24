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
	d, err := db.Open(path, db.Options{})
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
			path := filepath.Join(t.TempDir(), "stores")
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
	d := clockDB(t, filepath.Join(t.TempDir(), "stores"))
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

// putPosition stores text as the saved position.
func putPosition(t *testing.T, d *db.DB, text string) {
	t.Helper()
	if err := d.Tx(func(tx *db.Tx) error { return tx.MetaPut("clock", text) }); err != nil {
		t.Fatalf("MetaPut: %v", err)
	}
}

// TestClockRefusesAPositionItCannotRead pins that a stored position of another
// shape stops the edit. Taken for none, it would issue every used stamp again.
func TestClockRefusesAPositionItCannotRead(t *testing.T) {
	for _, stored := range []string{`{"stamp":"7"}`, `"7"`, `soon`, ``} {
		t.Run(stored, func(t *testing.T) {
			d := clockDB(t, filepath.Join(t.TempDir(), "stores"))
			putPosition(t, d, stored)
			if stamp, err := nextStamp(d, time.Now()); !errors.Is(err, hlc.ErrInvalid) {
				t.Errorf("stamp = %d, %v, want %v", stamp, err, hlc.ErrInvalid)
			}
		})
	}
}

// TestClockContinuesFromAStoredPosition pins the row and the text the position
// is kept in: a store goes on above every stamp it ever gave out.
func TestClockContinuesFromAStoredPosition(t *testing.T) {
	d := clockDB(t, filepath.Join(t.TempDir(), "stores"))
	putPosition(t, d, "9000000000000000000")
	if stamp, err := nextStamp(d, time.Now()); err != nil || stamp != 9000000000000000001 {
		t.Errorf("stamp = %d, %v, want 9000000000000000001", stamp, err)
	}
	if text, ok, err := d.MetaGet("clock"); err != nil || !ok || text != "9000000000000000001" {
		t.Errorf("stored position = %q, %v, %v", text, ok, err)
	}
}

// TestTheClockIsOnlyInTheSharedFile pins that a private transaction cannot keep
// a second position: two would issue one stamp twice.
func TestTheClockIsOnlyInTheSharedFile(t *testing.T) {
	d := clockDB(t, filepath.Join(t.TempDir(), "stores"))
	if stamp, err := nextStamp(d.Private(), time.Now()); err == nil {
		t.Errorf("a private transaction was given stamp %d, want an error", stamp)
	}
}
