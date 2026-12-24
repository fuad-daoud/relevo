package relevo

import (
	"context"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/availability"
	"github.com/fuad-daoud/relevo/internal/db"
)

// TestNothingPrunesHistory pins that the histories only grow: a daemon that ticks for
// days over rows of every age and machine leaves each one, while what reads them still
// shows the last 30 days.
func TestNothingPrunesHistory(t *testing.T) {
	t.Parallel()
	rt := newRuntime(t)
	d := rt.History
	rt.DB = d
	now := time.Date(2026, time.October, 14, 12, 0, 0, 0, time.UTC)
	rt.Now = func() time.Time { return now }

	const day = 24 * time.Hour
	ages := []time.Duration{time.Hour, db.HistoryWindow + time.Hour, 3 * 365 * day}
	for _, age := range ages {
		for _, machine := range []string{d.Machine(), "m2"} {
			at := db.UnixMS(now.Add(-age))
			for _, file := range []*db.DB{d, d.Private()} {
				add := (*db.Tx).UsageLimitEventAdd
				if file != d {
					add = (*db.Tx).LocalLimitEventAdd
				}
				if err := file.Tx(func(tx *db.Tx) error {
					return add(tx, db.LimitEvent{ID: db.NewID(), Machine: machine, AtMS: at, Kind: "rate_limited", Provider: "test", Source: "relevo"})
				}); err != nil {
					t.Fatalf("add an event: %v", err)
				}
			}
			if err := d.InsertLatencySample(machine, db.LatencySample{ID: db.NewID(), AtMS: at, Token: testClaudeRef}); err != nil {
				t.Fatalf("add a sample: %v", err)
			}
		}
	}

	daemon := NewDaemon(rt, time.Second)
	for range 3 {
		if err := daemon.Tick(context.Background()); err != nil {
			t.Fatalf("Tick: %v", err)
		}
		now = now.Add(day)
	}

	events, err := d.LimitEvents(0)
	if err != nil || len(events) != 4*len(ages) {
		t.Errorf("events = %d, %v, want all %d kept", len(events), err, 4*len(ages))
	}
	samples, err := d.LatencySamples(0)
	if err != nil || len(samples) != 2*len(ages) {
		t.Errorf("samples = %d, %v, want all %d kept", len(samples), err, 2*len(ages))
	}

	deps := AvailabilityDeps(rt)
	if h, err := availability.LoadHistory(deps); err != nil || len(h.Events) != 4 {
		t.Errorf("shown events = %d, %v, want the 4 of the last 30 days", len(h.Events), err)
	}
	if h, err := availability.LoadLatency(deps); err != nil || len(h.Samples) != 2 {
		t.Errorf("shown samples = %d, %v, want the 2 of the last 30 days", len(h.Samples), err)
	}
}
