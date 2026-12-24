package db

import (
	"strings"
	"testing"
)

// The read seam of the histories. Every case here says what a reader
// sees rather than what the writer wrote: a read combines origins, takes the
// cutoff rather than a clock, and orders by at_ms so two machines reading the
// same file agree.

// seedHistoryRow writes one row of one history table under the named origin, so
// a case can build a file holding both its own rows and a peer's.
func seedHistoryRow(t *testing.T, d *DB, origin string, event LimitEvent, sample LatencySample) {
	t.Helper()
	event.Machine = origin
	addLimitEvent(t, d, event)
	if err := d.InsertLatencySample(origin, sample); err != nil {
		t.Fatalf("InsertLatencySample: %v", err)
	}
}

func TestHistoryReadsCombineOrigins(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)

	own := LimitEvent{ID: NewID(), AtMS: 2000, Kind: "rate_limited", Provider: "own"}
	peer := LimitEvent{ID: NewID(), AtMS: 1000, Kind: "rate_limited", Provider: "peer"}
	seedHistoryRow(t, d, "own-origin", own,
		LatencySample{ID: NewID(), AtMS: 2000, Token: "own/token", Host: "here", TTFTMS: 100, TotalMS: 200})
	seedHistoryRow(t, d, "peer-origin", peer,
		LatencySample{ID: NewID(), AtMS: 1000, Token: "peer/token", Host: "there", TTFTMS: 900, TotalMS: 1200})

	events, err := d.LimitEvents(0)
	if err != nil {
		t.Fatalf("LimitEvents: %v", err)
	}
	// Both origins, oldest first. A read scoped to the reading machine's own
	// origin would return one row and lose the fleet's window.
	if len(events) != 2 {
		t.Fatalf("LimitEvents returned %d rows, want both origins': %+v", len(events), events)
	}
	if events[0].ID != peer.ID || events[1].ID != own.ID {
		t.Errorf("events = [%s %s], want oldest first", events[0].ID, events[1].ID)
	}
	if events[0].Provider != "peer" || events[1].Provider != "own" {
		t.Errorf("providers = [%s %s], want the peer's older row first", events[0].Provider, events[1].Provider)
	}

	samples, err := d.LatencySamples(0)
	if err != nil {
		t.Fatalf("LatencySamples: %v", err)
	}
	if len(samples) != 2 {
		t.Fatalf("LatencySamples returned %d rows, want both origins': %+v", len(samples), samples)
	}
	if samples[0].Token != "peer/token" || samples[1].Token != "own/token" {
		t.Errorf("tokens = [%s %s], want oldest first", samples[0].Token, samples[1].Token)
	}
}

func TestHistoryReadsTakeTheCutoff(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)

	seedHistoryRow(t, d, "m1",
		LimitEvent{ID: NewID(), AtMS: 500, Kind: "rate_limited", Provider: "aged"},
		LatencySample{ID: NewID(), AtMS: 500, Token: "aged/token", TTFTMS: 1, TotalMS: 2})
	seedHistoryRow(t, d, "m1",
		LimitEvent{ID: NewID(), AtMS: 1500, Kind: "rate_limited", Provider: "live"},
		LatencySample{ID: NewID(), AtMS: 1500, Token: "live/token", TTFTMS: 3, TotalMS: 4})

	// The boundary is inclusive: the row at the cutoff is inside the window, the
	// one a millisecond before it is not.
	events, err := d.LimitEvents(1000)
	if err != nil {
		t.Fatalf("LimitEvents: %v", err)
	}
	if len(events) != 1 || events[0].Provider != "live" {
		t.Fatalf("events at cutoff 1000 = %+v, want only the live row", events)
	}
	samples, err := d.LatencySamples(1000)
	if err != nil {
		t.Fatalf("LatencySamples: %v", err)
	}
	if len(samples) != 1 || samples[0].Token != "live/token" {
		t.Fatalf("samples at cutoff 1000 = %+v, want only the live sample", samples)
	}

	// A cutoff below every row returns them all; the read is the cutoff's
	// decision alone and carries no window of its own.
	all, err := d.LimitEvents(0)
	if err != nil {
		t.Fatalf("LimitEvents(0): %v", err)
	}
	if len(all) != 2 {
		t.Errorf("events at cutoff 0 = %d, want 2", len(all))
	}
}

// A nil since_ms is a nil SinceMS: it is a field only a clear carries, and a
// row that has one must not report a zero time as if it did.
func TestLimitEventsReadsSinceOnlyWhenPresent(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)

	since := int64(900)
	addLimitEvent(t, d, LimitEvent{ID: NewID(), AtMS: 2000, Kind: "cleared", Provider: "test", SinceMS: &since})
	addLimitEvent(t, d, LimitEvent{ID: NewID(), AtMS: 1000, Kind: "rate_limited", Provider: "test"})

	events, err := d.LimitEvents(0)
	if err != nil {
		t.Fatalf("LimitEvents: %v", err)
	}
	if len(events) != 2 {
		t.Fatalf("got %d events, want 2", len(events))
	}
	if events[0].SinceMS != nil {
		t.Errorf("the rate_limited row's since_ms = %v, want nil", events[0].SinceMS)
	}
	if events[1].SinceMS == nil || *events[1].SinceMS != since {
		t.Errorf("the cleared row's since_ms = %v, want %d", events[1].SinceMS, since)
	}
}

// TestBothLimitHistoriesReadAsOne pins that what a provider enforced and what this
// machine alone ran into come back in one order of time.
func TestBothLimitHistoriesReadAsOne(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	addLimitEvent(t, d, LimitEvent{ID: "c", AtMS: 3000, Kind: "cleared"})
	addLimitEvent(t, d, LimitEvent{ID: "a", AtMS: 1000, Kind: "rate_limited"})
	for _, e := range []LimitEvent{{ID: "b", AtMS: 2000, Kind: "spawn_failed"}, {ID: "0", AtMS: 1000, Kind: "spawn_failed"}} {
		if err := d.Private().Tx(func(tx *Tx) error { return tx.LocalLimitEventAdd(e) }); err != nil {
			t.Fatalf("LocalLimitEventAdd: %v", err)
		}
	}

	events, err := d.LimitEvents(0)
	if err != nil {
		t.Fatalf("LimitEvents: %v", err)
	}
	var ids []string
	for _, e := range events {
		ids = append(ids, e.ID)
	}
	if got := strings.Join(ids, " "); got != "0 a b c" {
		t.Errorf("order = %q, want by time and then id", got)
	}
}

// TestAWindowIsReadThroughItsIndex pins that a read of a window costs the window and
// not the whole history, which nothing ever shortens.
func TestAWindowIsReadThroughItsIndex(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	for index, q := range map[string]struct {
		file  *DB
		query string
	}{
		"usage_limit_event_at": {d, limitEventsQuery(usageLimitEventTable)},
		"local_limit_event_at": {d.Private(), limitEventsQuery(localLimitEventTable)},
		"latency_sample_at":    {d.Private(), latencySamplesQuery},
	} {
		var id, parent, unused int
		var detail string
		if err := q.file.sqlDB.QueryRow("EXPLAIN QUERY PLAN "+q.query, 1000).Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatalf("explain: %v", err)
		}
		if !strings.Contains(detail, "SEARCH") || !strings.Contains(detail, index) {
			t.Errorf("plan = %q, want a search of %s", detail, index)
		}
	}
}

// TestARoundIsReadThroughItsIndex pins that telling of a round costs the round: it is done
// in the save of each, which must not get slower as its binding gets longer.
func TestARoundIsReadThroughItsIndex(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	for index, query := range map[string]string{"event_round": roundEventsQuery, "round_file_round": roundFilesQuery} {
		var id, parent, unused int
		var detail string
		if err := d.sqlDB.QueryRow("EXPLAIN QUERY PLAN "+query, "b1", 1).Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatalf("explain: %v", err)
		}
		if !strings.Contains(detail, "SEARCH") || !strings.Contains(detail, index) {
			t.Errorf("plan = %q, want a search of %s", detail, index)
		}
	}
}

// TestTheChainOfABindingIsReadThroughItsIndex pins what the daemon asks for each binding every
// few seconds: the documents of all chains are not read for it.
func TestTheChainOfABindingIsReadThroughItsIndex(t *testing.T) {
	t.Parallel()
	d := openTestDB(t)
	var id, parent, unused int
	var detail string
	if err := d.sqlDB.QueryRow("EXPLAIN QUERY PLAN "+chainByColumnsQuery, "m", "", "b", "b", "b", "b").Scan(&id, &parent, &unused, &detail); err != nil {
		t.Fatalf("explain: %v", err)
	}
	if !strings.Contains(detail, "SEARCH") || !strings.Contains(detail, "chain_live_members") {
		t.Errorf("plan = %q, want a search of chain_live_members", detail)
	}
}

// TestAHistoryReadNamesTheTableThatFailed pins that a table that cannot be read is an
// error and never a shorter history.
func TestAHistoryReadNamesTheTableThatFailed(t *testing.T) {
	t.Parallel()
	for _, table := range []string{usageLimitEventTable, localLimitEventTable, "latency_sample"} {
		d := openTestDB(t)
		file := d.Private()
		if table == usageLimitEventTable {
			file = d
		}
		execRaw(t, file, "DROP TABLE "+table)
		_, err := d.LimitEvents(0)
		if table == "latency_sample" {
			_, err = d.LatencySamples(0)
		}
		if err == nil || !strings.Contains(err.Error(), table) {
			t.Errorf("read without %s = %v, want an error that names it", table, err)
		}
	}
}
