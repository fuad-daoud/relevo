package db

import (
	"testing"
	"time"
)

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
		if !in.FirstSeen.Equal(at) {
			t.Errorf("%s was first seen at %s, want %s", in.Label, in.FirstSeen, at)
		}
	}
}
