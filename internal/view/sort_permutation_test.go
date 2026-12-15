package view

import (
	"fmt"
	"math/rand"
	"testing"
	"time"
)

// sortFixtureRows covers every rank the attention ordering names -- the two
// states that rank with ACTIVE, and the one display word no table names -- so
// the attention groups, the stale-first rule, the nil-Last rule and the name
// tiebreak are all on one input.
func sortFixtureRows() []BindingStatus {
	t0 := time.Date(2026, 10, 5, 12, 0, 0, 0, time.UTC)
	return []BindingStatus{
		{Name: "zeta", Display: "DONE", Last: &LastEvent{TS: t0}},
		{Name: "alpha", Display: "ACTIVE", Last: &LastEvent{TS: t0}},
		{Name: "mid-done", Display: "DONE", Last: &LastEvent{TS: t0}},
		{Name: "you-stale", Display: "NEEDS YOU", Stale: "stale 4h 0m", Last: &LastEvent{TS: t0.Add(-time.Hour)}},
		{Name: "you-fresh", Display: "NEEDS YOU", Last: &LastEvent{TS: t0}},
		{Name: "held", Display: "HALTED"},
		{Name: "stopped", Display: "STOPPED"},
		{Name: "paused", Display: "PAUSED"},
		{Name: "odd", Display: "QUEUED"},
		{Name: "last", Display: "ACTIVE"},
	}
}

// TestSortRowsOrderIsStableUnderShuffle pins the order the rules name, and pins
// it under input order: 50 shuffles land on the same order every time. A sort
// that is merely correct but not stable moves a row whenever the input moves
// it, and the listing would drift from one read to the next.
func TestSortRowsOrderIsStableUnderShuffle(t *testing.T) {
	t.Parallel()

	want := []string{"you-stale", "you-fresh", "alpha", "held", "last", "stopped", "paused", "mid-done", "zeta", "odd"}
	rng := rand.New(rand.NewSource(1))
	for run := 0; run < 50; run++ {
		in := sortFixtureRows()
		rng.Shuffle(len(in), func(i, j int) { in[i], in[j] = in[j], in[i] })
		if got := names(SortRows(in)); !equalNames(got, want) {
			t.Fatalf("run %d: got %v want %v", run, got, want)
		}
	}
}

// TestSortRowsDoesNotMutateItsInput: the caller keeps its own slice, and the
// result is a fresh one -- the sort orders a permutation and never writes
// through to the rows it was handed.
func TestSortRowsDoesNotMutateItsInput(t *testing.T) {
	t.Parallel()

	in := sortFixtureRows()
	before := fmt.Sprint(in)
	out := SortRows(in)
	if after := fmt.Sprint(in); after != before {
		t.Errorf("the input was mutated:\nbefore %s\nafter  %s", before, after)
	}
	if &out[0] == &in[0] {
		t.Error("SortRows returned the caller's own slice")
	}
}
