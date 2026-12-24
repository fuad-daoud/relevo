package db_test

import (
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/db/dbtest"
)

// TestARoundThatDidNotChangeIsNotWritten pins that computing a round again costs the
// disk nothing while its log says the same: every save computes the rounds it touched,
// and another machine is sent each row that is written. A changed value is written.
func TestARoundThatDidNotChangeIsNotWritten(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stores")
	d, err := db.Open(path, db.Options{})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	binding := db.Binding{ID: "b1", Name: "w3-c5", State: "active", Doc: "{}", CreatedAt: time.Date(2026, 10, 2, 9, 0, 0, 0, time.UTC)}
	started := time.Date(2026, 10, 2, 10, 0, 0, 0, time.UTC)
	closed := started.Add(time.Hour)
	cost := 0.42
	round := db.Round{Number: 1, StartedAt: started, ClosedAt: &closed, Outcome: db.OutcomeReported, CostUSD: &cost}
	save := func(b db.Binding) {
		t.Helper()
		if err := d.Tx(func(tx *db.Tx) error {
			return tx.BindingSave(db.BindingWrite{Binding: b, Rounds: []db.Round{round}})
		}); err != nil {
			t.Fatalf("BindingSave: %v", err)
		}
	}
	save(binding)
	writes := dbtest.CountWrites(t, path)

	save(db.Binding{ID: "b1"})
	if got := writes.Rows(t); len(got) != 0 {
		t.Fatalf("a round that did not change wrote %v, want nothing", got)
	}
	save(binding)
	if got, want := writes.Rows(t), []string{"UPDATE binding"}; !slices.Equal(got, want) {
		t.Errorf("a save of the binding wrote %v, want %v", got, want)
	}
	round.Switches = 1
	save(db.Binding{ID: "b1"})
	if got, want := writes.Rows(t, "binding", "round"), []string{"UPDATE binding", "UPDATE round"}; !slices.Equal(got, want) {
		t.Errorf("a changed round wrote %v, want %v", got, want)
	}
}
