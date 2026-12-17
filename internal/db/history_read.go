package db

import (
	"cmp"
	"context"
	"fmt"
	"slices"
)

// The read seam of the histories. The tables keep every row for ever, so each read
// takes a cutoff, which the index on at_ms answers. It takes it as a number and not
// a clock: the caller decides the window once.
//
// No read scopes to a machine. The file can hold another machine's history, and
// what it shows is the window across all of them. What decides a pick reads the
// limits and never comes here.

// LimitEvents returns every line of both limit histories no older than cutoffMS,
// oldest first, and the id breaks a tie so that every read has one order.
func (d *DB) LimitEvents(cutoffMS int64) ([]LimitEvent, error) {
	shared, err := limitEvents(d.sqlDB, usageLimitEventTable, cutoffMS)
	if err != nil {
		return nil, err
	}
	local, err := limitEvents(d.privateHalf().sqlDB, localLimitEventTable, cutoffMS)
	if err != nil {
		return nil, err
	}
	out := append(shared, local...)
	slices.SortFunc(out, func(a, b LimitEvent) int {
		return cmp.Or(cmp.Compare(a.AtMS, b.AtMS), cmp.Compare(a.ID, b.ID))
	})
	return out, nil
}

// limitEventsQuery reads one of the two tables from a cutoff on.
func limitEventsQuery(table string) string {
	return `SELECT id, machine, at_ms, kind, provider, account, token, source, binding, note, since_ms
		FROM ` + quoteIdent(table) + ` WHERE at_ms >= ?`
}

func limitEvents(q queryer, table string, cutoffMS int64) ([]LimitEvent, error) {
	rows, err := q.QueryContext(context.Background(), limitEventsQuery(table), cutoffMS)
	if err != nil {
		return nil, fmt.Errorf("db: read %s: %w", table, mapBusy(err))
	}
	out, err := collectRows(rows, func(s rowScanner) (LimitEvent, error) {
		var e LimitEvent
		err := s.Scan(&e.ID, &e.Machine, &e.AtMS, &e.Kind, &e.Provider, &e.Account, &e.Token,
			&e.Source, &e.Binding, &e.Note, &e.SinceMS)
		return e, err
	})
	if err != nil {
		return nil, fmt.Errorf("db: read %s: %w", table, mapBusy(err))
	}
	return out, nil
}

// latencySamplesQuery reads the probe results from a cutoff on.
const latencySamplesQuery = `SELECT id, at_ms, token, host, ttft_ms, total_ms, err
	FROM latency_sample WHERE at_ms >= ? ORDER BY at_ms, id`

// LatencySamples returns every latency_sample row no older than cutoffMS, for
// every machine, oldest first.
func (d *DB) LatencySamples(cutoffMS int64) ([]LatencySample, error) {
	rows, err := d.privateHalf().sqlDB.QueryContext(context.Background(), latencySamplesQuery, cutoffMS)
	if err != nil {
		return nil, fmt.Errorf("db: read latency_sample: %w", mapBusy(err))
	}
	out, err := collectRows(rows, func(r rowScanner) (LatencySample, error) {
		var s LatencySample
		err := r.Scan(&s.ID, &s.AtMS, &s.Token, &s.Host, &s.TTFTMS, &s.TotalMS, &s.Err)
		return s, err
	})
	if err != nil {
		return nil, fmt.Errorf("db: read latency_sample: %w", mapBusy(err))
	}
	return out, nil
}
