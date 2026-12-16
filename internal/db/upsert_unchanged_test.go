package db_test

import (
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/db/dbtest"
)

// TestUpsertOfAnUnchangedRowWritesNothing pins that writing a binding or a
// round with the values it already holds writes no row, while a changed value
// still does: the daemon re-ingests a binding whenever its revision moves, and
// every row it rewrites costs the disk for nothing.
func TestUpsertOfAnUnchangedRowWritesNothing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stores")
	d, err := db.Open(path, db.Options{})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	server := "zen"
	binding := db.Binding{
		Name: "w3-c5", CWD: "/home/x/w3", BuilderMode: "headless", Server: &server,
		CreatedAt: time.Date(2026, 10, 2, 9, 0, 0, 0, time.UTC), IngestSource: db.IngestLive,
	}
	bindingID, err := d.UpsertBinding(binding)
	if err != nil {
		t.Fatalf("UpsertBinding: %v", err)
	}
	started := time.Date(2026, 10, 2, 10, 0, 0, 0, time.UTC)
	closed := started.Add(time.Hour)
	cost := 0.42
	round := db.Round{
		BindingID: bindingID, Number: 1, StartedAt: started, ClosedAt: &closed,
		Outcome: db.OutcomeReported, CostUSD: &cost,
	}
	if _, err := d.UpsertRound(round); err != nil {
		t.Fatalf("UpsertRound: %v", err)
	}
	writes := dbtest.CountWrites(t, path)

	if _, err := d.UpsertBinding(binding); err != nil {
		t.Fatalf("UpsertBinding again: %v", err)
	}
	if _, err := d.UpsertRound(round); err != nil {
		t.Fatalf("UpsertRound again: %v", err)
	}
	if got := writes.Rows(t); len(got) != 0 {
		t.Fatalf("an unchanged re-upsert wrote %v, want nothing", got)
	}

	done := "done"
	binding.FinalState = &done
	if _, err := d.UpsertBinding(binding); err != nil {
		t.Fatalf("UpsertBinding changed: %v", err)
	}
	round.Switches = 1
	if _, err := d.UpsertRound(round); err != nil {
		t.Fatalf("UpsertRound changed: %v", err)
	}
	if got, want := writes.Rows(t, "binding", "round"), []string{"UPDATE binding", "UPDATE round"}; !slices.Equal(got, want) {
		t.Errorf("a changed re-upsert wrote %v, want %v", got, want)
	}
}
