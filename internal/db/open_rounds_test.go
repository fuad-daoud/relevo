package db

import (
	"testing"
	"time"
)

func TestOpenRoundsOnFinishedBindingsCountsDoneAndArchivedOnly(t *testing.T) {
	d := openTestDB(t)
	now := time.Date(2026, 9, 24, 12, 0, 0, 0, time.UTC)

	add := func(name string, mutate func(*Binding), rounds ...string) {
		t.Helper()
		b := newTestBinding(name, now)
		mutate(&b)
		saveBinding(t, d, b)
		for i, outcome := range rounds {
			saveRounds(t, d, newTestRound(b.ID, i+1, outcome))
		}
	}
	add("finished", func(b *Binding) { b.State = "done" }, OutcomeOpen, OutcomeOpen, OutcomeReported)
	add("shelved", func(b *Binding) { b.RemovedAt = &now; b.Doc = `{"archived":true}` }, OutcomeOpen)
	add("live", func(*Binding) {}, OutcomeOpen)
	add("theirs", func(b *Binding) { b.State = "done" }, OutcomeOpen)
	execRaw(t, d, `UPDATE binding SET machine = '01OTHER' WHERE name = 'theirs'`)

	rounds, bindings, err := d.OpenRoundsOnFinishedBindings()
	if err != nil {
		t.Fatalf("OpenRoundsOnFinishedBindings: %v", err)
	}
	if rounds != 3 || bindings != 2 {
		t.Errorf("got %d rounds on %d bindings, want 3 on 2", rounds, bindings)
	}
}
