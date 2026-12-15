package db

import (
	"testing"
	"time"
)

// seedRecord puts one binding_record row in, with its link columns as given.
func seedRecord(t *testing.T, d *DB, owner, name, linkOrigin, linkID string) {
	t.Helper()
	if _, err := d.RecordPut(Record{
		Owner: owner, Name: name, State: "open",
		JSON:      `{}`,
		CreatedAt: time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC),
		UpdatedAt: time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC),
		// A row that predates the link columns carries NULL in both; a bound
		// row carries the other installation's id in both.
		LinkOrigin: linkOrigin,
		LinkID:     linkID,
	}); err != nil {
		t.Fatalf("seed record %s/%s: %v", owner, name, err)
	}
}

// TestInstallationListIsUnscoped pins that the directory names the other
// installations too. A list scoped to the reader's own origin would be one row
// long and would say nothing about who else has written here.
func TestInstallationListIsUnscoped(t *testing.T) {
	d := openTestDB(t)
	at := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	if err := d.Tx(func(tx *Tx) error { return tx.InstallationTouch("02INSTALL", "zen", at) }); err != nil {
		t.Fatalf("touch zen: %v", err)
	}
	if err := d.Tx(func(tx *Tx) error { return tx.InstallationTouch("01INSTALL", "laptop", at) }); err != nil {
		t.Fatalf("touch laptop: %v", err)
	}

	got, err := d.InstallationList()
	if err != nil {
		t.Fatalf("InstallationList: %v", err)
	}
	want := []string{"laptop", "zen"} // label-ordered
	if len(got) != len(want) {
		t.Fatalf("got %d rows, want %d: %+v", len(got), len(want), got)
	}
	for i, in := range got {
		if in.Label != want[i] {
			t.Errorf("row %d is %q, want %q", i, in.Label, want[i])
		}
		if in.LastSeen.IsZero() {
			t.Errorf("%s has no last_seen", in.Label)
		}
	}
}
