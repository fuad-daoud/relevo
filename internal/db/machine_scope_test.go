package db

import (
	"errors"
	"testing"
	"time"
)

// openTwoMachines opens one database file through two handles with distinct
// machines, so a test can show what each installation sees and writes.
func openTwoMachines(t *testing.T, path string) (*DB, *DB) {
	t.Helper()
	a, err := Open(path, Options{Machine: "01AAAAAAAAAAAAAAAAAAAAAAAA"})
	if err != nil {
		t.Fatalf("Open a: %v", err)
	}
	t.Cleanup(func() { _ = a.Close() })
	b, err := Open(path, Options{Machine: "01BBBBBBBBBBBBBBBBBBBBBBBB"})
	if err != nil {
		t.Fatalf("Open b: %v", err)
	}
	t.Cleanup(func() { _ = b.Close() })
	return a, b
}

// TestInstallationTouchUpserts pins the directory row the daemon writes: the
// first touch starts it, a later touch keeps first_seen and moves the label and
// last_seen, and an empty id is refused rather than written.
func TestInstallationTouchUpserts(t *testing.T) {
	d := openTestDB(t)
	first := time.Date(2026, 9, 29, 12, 0, 0, 0, time.UTC)
	second := first.Add(time.Hour)

	touch := func(id, label string, at time.Time) error {
		return d.Tx(func(tx *Tx) error { return tx.InstallationTouch(id, label, at) })
	}

	if err := touch("01INSTALLATION", "laptop", first); err != nil {
		t.Fatalf("InstallationTouch: %v", err)
	}
	if err := touch("01INSTALLATION", "zen", second); err != nil {
		t.Fatalf("second InstallationTouch: %v", err)
	}

	var label, firstSeen, lastSeen string
	if err := d.sqlDB.QueryRow(`SELECT label, first_seen, last_seen FROM installation WHERE id = ?`, "01INSTALLATION").
		Scan(&label, &firstSeen, &lastSeen); err != nil {
		t.Fatalf("select installation: %v", err)
	}
	if label != "zen" {
		t.Errorf("label = %q, want zen", label)
	}
	if firstSeen != formatTime(first) {
		t.Errorf("first_seen = %q, want %q (kept)", firstSeen, formatTime(first))
	}
	if lastSeen != formatTime(second) {
		t.Errorf("last_seen = %q, want %q", lastSeen, formatTime(second))
	}

	if err := touch("", "laptop", first); !errors.Is(err, ErrInvalid) {
		t.Errorf("empty id error = %v, want ErrInvalid", err)
	}
}
