package db

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The history tables' own seam: the two conversions and the inserts. Every case
// here goes through this package's surface rather than through a caller of it,
// because the values are the part a caller cannot check for itself: a time stored
// as text orders two events wrongly.

// addLimitEvent writes one line of the shared history.
func addLimitEvent(t *testing.T, d *DB, e LimitEvent) {
	t.Helper()
	if err := d.Tx(func(tx *Tx) error { return tx.UsageLimitEventAdd(e) }); err != nil {
		t.Fatalf("UsageLimitEventAdd(%s): %v", e.ID, err)
	}
}

func openHistoryDB(t *testing.T) *DB {
	t.Helper()
	d, err := Open(filepath.Join(t.TempDir(), "stores"), Options{Machine: "m1"})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d
}

// The time column is an integer, and it orders two events that an RFC3339
// rendering misorders: the same instant written in two offsets.
func TestUnixMSOrdersWhatTextMisorders(t *testing.T) {
	t.Parallel()
	east := time.Date(2026, time.October, 14, 10, 0, 0, 0, time.FixedZone("+03:00", 3*3600))
	utc := time.Date(2026, time.October, 14, 7, 0, 0, 0, time.UTC)
	if UnixMS(east) != UnixMS(utc) {
		t.Fatalf("UnixMS of %s = %d and of %s = %d, want the same instant",
			east, UnixMS(east), utc, UnixMS(utc))
	}
	if got := UnixMS(east); got <= UnixMS(east.Add(-time.Millisecond)) {
		t.Fatalf("UnixMS = %d, want a millisecond before it to be smaller", got)
	}
	if got := TimeFromUnixMS(UnixMS(east)); !got.Equal(east.UTC()) {
		t.Fatalf("TimeFromUnixMS = %s, want %s", got, east.UTC())
	}
	// A row with no time reads as a row with no time rather than as 1970.
	if got := TimeFromUnixMS(0); !got.IsZero() {
		t.Fatalf("TimeFromUnixMS(0) = %s, want the zero time", got)
	}
}

func TestALimitEventIsOneRow(t *testing.T) {
	t.Parallel()
	d := openHistoryDB(t)
	at := time.Date(2026, time.October, 14, 9, 0, 0, 0, time.UTC)
	since := at.Add(-2 * time.Hour)
	for _, row := range []LimitEvent{
		{ID: NewID(), Machine: "m2", AtMS: UnixMS(at), Kind: "rate_limited", Provider: "test", Source: "relevo"},
		{ID: NewID(), AtMS: UnixMS(at), Kind: "cleared", Provider: "test", Source: "relevo", SinceMS: ptr(UnixMS(since))},
	} {
		addLimitEvent(t, d, row)
	}
	// A line says which machine it is of, and one that does not is this one's.
	if got := queryStrings(t, d, `SELECT machine || ' ' || kind FROM usage_limit_event ORDER BY kind`); len(got) != 2 ||
		got[0] != "m1 cleared" || got[1] != "m2 rate_limited" {
		t.Fatalf("the file holds %q, want the peer's line and this machine's", got)
	}
}

func TestInsertLatencySampleWritesOneRow(t *testing.T) {
	t.Parallel()
	d := openHistoryDB(t)
	at := time.Date(2026, time.October, 14, 9, 0, 0, 0, time.UTC)
	row := LatencySample{ID: NewID(), AtMS: UnixMS(at), Token: "claude/test/m", Host: "laptop", TTFTMS: 120, TotalMS: 900}
	if err := d.InsertLatencySample("m1", row); err != nil {
		t.Fatalf("InsertLatencySample: %v", err)
	}
	got := queryStrings(t, d.Private(), `SELECT machine || ' ' || at_ms FROM latency_sample`)
	if want := fmt.Sprintf("m1 %d", UnixMS(at)); len(got) != 1 || got[0] != want {
		t.Fatalf("latency samples = %v, want the one row %q", got, want)
	}
}

// A row this machine already holds is a caller's own failure, so the insert names
// the row it could not write: these tables are append-only, and a row is written
// once or not at all.
func TestInsertHistoryRowRefusesASecondWrite(t *testing.T) {
	t.Parallel()
	d := openHistoryDB(t)
	at := UnixMS(time.Now())
	event := LimitEvent{
		ID: NewID(), AtMS: at, Kind: "rate_limited", Provider: "test", Source: "relevo",
	}
	addLimitEvent(t, d, event)
	if err := d.Tx(func(tx *Tx) error { return tx.UsageLimitEventAdd(event) }); err == nil || !strings.Contains(err.Error(), event.ID) {
		t.Fatalf("a second write of one id = %v, want it refused by its name", err)
	}
	sample := LatencySample{ID: event.ID, AtMS: at, Token: "claude/test/m", TTFTMS: 1, TotalMS: 2}
	if err := d.InsertLatencySample("m1", sample); err != nil {
		t.Fatalf("InsertLatencySample: %v", err)
	}
	if err := d.InsertLatencySample("m1", sample); err == nil {
		t.Fatal("InsertLatencySample wrote the same id twice, want the second refused")
	}
}
