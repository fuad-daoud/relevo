package view

import (
	"testing"
	"time"
)

func names(rows []BindingStatus) []string {
	out := make([]string, len(rows))
	for i, r := range rows {
		out[i] = r.Name
	}
	return out
}

func equalNames(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// TestAttentionRankPaused: PAUSED sorts after ACTIVE and before DONE.
func TestAttentionRankPaused(t *testing.T) {
	t.Parallel()

	if rankOf("PAUSED") <= rankOf("ACTIVE") {
		t.Errorf("PAUSED rank %d must follow ACTIVE rank %d", rankOf("PAUSED"), rankOf("ACTIVE"))
	}
	if rankOf("PAUSED") >= rankOf("DONE") {
		t.Errorf("PAUSED rank %d must precede DONE rank %d", rankOf("PAUSED"), rankOf("DONE"))
	}

	rows := []BindingStatus{
		{Name: "d", Display: "DONE"},
		{Name: "p", Display: "PAUSED"},
		{Name: "a", Display: "ACTIVE"},
	}
	got := names(SortRows(rows))
	want := []string{"a", "p", "d"}
	if !equalNames(got, want) {
		t.Errorf("got %v want %v", got, want)
	}
}

// TestSortRowsAttentionOrder: every display state, in every input order,
// lands NEEDS YOU, ACTIVE, PAUSED, DONE.
func TestSortRowsAttentionOrder(t *testing.T) {
	t.Parallel()

	rows := []BindingStatus{
		{Name: "d", Display: "DONE"},
		{Name: "a", Display: "ACTIVE"},
		{Name: "n", Display: "NEEDS YOU"},
		{Name: "p", Display: "PAUSED"},
	}
	want := []string{"n", "a", "p", "d"}
	// Rotate the input through every starting point: four permutations
	// that each begin with a different state.
	for shift := 0; shift < len(rows); shift++ {
		in := append(append([]BindingStatus{}, rows[shift:]...), rows[:shift]...)
		got := names(SortRows(in))
		if !equalNames(got, want) {
			t.Errorf("shift %d: got %v want %v", shift, got, want)
		}
	}
}

// TestSortRowsWithinGroup: newest Last.TS first, nil Last last, name as
// the tiebreak.
func TestSortRowsWithinGroup(t *testing.T) {
	t.Parallel()

	t0 := time.Date(2026, 9, 17, 14, 0, 0, 0, time.UTC)
	rows := []BindingStatus{
		{Name: "old", Display: "ACTIVE", Last: &LastEvent{TS: t0.Add(-time.Hour)}},
		{Name: "none", Display: "ACTIVE"},
		{Name: "new", Display: "ACTIVE", Last: &LastEvent{TS: t0}},
		{Name: "tie-b", Display: "ACTIVE", Last: &LastEvent{TS: t0.Add(-2 * time.Hour)}},
		{Name: "tie-a", Display: "ACTIVE", Last: &LastEvent{TS: t0.Add(-2 * time.Hour)}},
	}
	got := names(SortRows(rows))
	want := []string{"new", "old", "tie-a", "tie-b", "none"}
	if !equalNames(got, want) {
		t.Errorf("got %v want %v", got, want)
	}
}

// TestSortStaleFirst pins the ordering rule: inside one attention group a
// stale row sorts before a fresh one, even when the fresh row has a newer
// Last.TS.
func TestSortStaleFirst(t *testing.T) {
	t.Parallel()

	t0 := time.Date(2026, 9, 17, 14, 0, 0, 0, time.UTC)
	rows := []BindingStatus{
		{Name: "fresh", Display: "NEEDS YOU", Last: &LastEvent{TS: t0}},
		{Name: "stale", Display: "NEEDS YOU", Stale: "stale 4h 0m", Last: &LastEvent{TS: t0.Add(-time.Hour)}},
	}
	if got, want := names(SortRows(rows)), []string{"stale", "fresh"}; !equalNames(got, want) {
		t.Errorf("attention order: got %v want %v", got, want)
	}
}
