package availability

import (
	"fmt"
	"slices"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
)

// The read seam of the two histories: what LoadHistory and LoadLatency read
// from the history tables.
//
// A read combines every machine's rows inside the window that is shown, because the
// file can hold a peer's history beside this machine's and what a display shows is
// the window across the fleet.
//
// What a read must never become is an input to a decision. Nothing here reaches
// a pick: resolveCandidate and resolveRole read availability.Gates, which is
// the live ledger. A peer's outages and latencies are a display concern and not a
// scheduling one.

// LoadHistory reads the availability history for display: the window before d's
// clock, with every machine's rows combined and ordered oldest first. A Deps
// with no stores -- a test, or a runtime built with no database open -- reads
// as empty; a read that fails is an error the caller reports, the same rule
// Gates applies to the ledger.
func LoadHistory(d Deps) (History, error) {
	if d.History == nil {
		return History{}, nil
	}
	rows, err := d.History.LimitEvents(historyCutoffMS(d.Now()))
	if err != nil {
		return History{}, fmt.Errorf("read availability history: %w", err)
	}
	events := make([]Event, 0, len(rows))
	for _, row := range rows {
		events = append(events, eventOf(row))
	}
	return History{Events: events}.Prune(d.Now()), nil
}

// LoadLatency reads the latency history for display: every machine's samples
// inside the window, oldest first, under the same rule LoadHistory
// reads events by.
func LoadLatency(d Deps) (LatencyHistory, error) {
	if d.History == nil {
		return LatencyHistory{}, nil
	}
	rows, err := d.History.LatencySamples(historyCutoffMS(d.Now()))
	if err != nil {
		return LatencyHistory{}, fmt.Errorf("read latency history: %w", err)
	}
	samples := make([]Sample, 0, len(rows))
	for _, row := range rows {
		samples = append(samples, Sample{
			At:      db.TimeFromUnixMS(row.AtMS),
			Token:   row.Token,
			Host:    row.Host,
			TTFTMS:  row.TTFTMS,
			TotalMS: row.TotalMS,
			Err:     row.Err,
		})
	}
	return LatencyHistory{Samples: samples}.Prune(d.Now()), nil
}

// historyCutoffMS is the oldest row the window admits, as the integer the tables
// order and compare by.
func historyCutoffMS(now time.Time) int64 {
	return db.UnixMS(now.Add(-HistoryShownWindow))
}

// eventOf is one row of the limits' history as the Event every reader takes. A
// nil since_ms reads as a zero Since, which is what it means on every kind but
// a clear.
func eventOf(row db.LimitEvent) Event {
	ev := Event{
		At:       db.TimeFromUnixMS(row.AtMS),
		Kind:     Kind(row.Kind),
		Provider: row.Provider,
		Account:  row.Account,
		Token:    row.Token,
		Source:   row.Source,
		Binding:  row.Binding,
		Note:     row.Note,
	}
	if row.SinceMS != nil {
		ev.Since = db.TimeFromUnixMS(*row.SinceMS)
	}
	return ev
}

// LimitRecorded reports whether this machine's history since a time holds the rate limit
// e: of the same binding, provider and account and with the same reason, also when its
// gate was cleared or ran out after that. A server's clients can give two bindings one
// name, so the name counts with its owner.
func LimitRecorded(d Deps, e Entry, since time.Time) (bool, error) {
	if d.History == nil {
		return false, nil
	}
	rows, err := d.History.LimitEvents(db.UnixMS(since))
	if err != nil {
		return false, fmt.Errorf("read availability history: %w", err)
	}
	e.Note = LimitNote(d, e.Note)
	want := FromEntry(e, ProviderOf)
	return slices.ContainsFunc(rows, func(row db.LimitEvent) bool {
		return Kind(row.Kind) == want.Kind && row.Binding == want.Binding && row.Provider == want.Provider &&
			row.Account == want.Account && row.Note == want.Note && row.Machine == d.History.Machine() && ownerOfEvent(row.ID) == e.Owner
	}), nil
}
