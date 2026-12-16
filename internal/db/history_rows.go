package db

import (
	"fmt"
	"time"
)

// The write and retention seam of the two history tables. Both are append-only:
// a row is never updated and is deleted only by age.
//
// The insert is a plain INSERT rather than an upsert, because a row here is
// written once and never rewritten.

// HistoryWindow is how long a row of the availability or latency history is
// kept. It lives here, beside the prune that enforces it, so both histories and
// every reader take the one number.
const HistoryWindow = 30 * 24 * time.Hour

// The columns the history tables' rows are keyed and aged by, named here so a
// caller passes a column and not a literal, and so renaming one fails to
// compile rather than comparing the wrong column.
const (
	historyAtColumn = "at_ms"
	// AvailabilityEventTable and LatencySampleTable are the two append-only
	// tables. The events are in the shared database; the samples say how far this
	// machine is from a provider, so they are in the private one.
	AvailabilityEventTable = "availability_event"
	LatencySampleTable     = "latency_sample"
)

// UnixMS is the integer a history row's At is stored as: Unix milliseconds in
// UTC. The age prune and the arrival window compare it as a number because
// RFC3339 text with mixed offsets and fractional widths does not sort by time.
func UnixMS(t time.Time) int64 { return t.UTC().UnixMilli() }

// TimeFromUnixMS is UnixMS read back into a time.Time: the zero millisecond is
// the zero time, so a row without a time reads as a row with no time at all.
func TimeFromUnixMS(ms int64) time.Time {
	if ms == 0 {
		return time.Time{}
	}
	return time.UnixMilli(ms).UTC()
}

// AvailabilityEvent is one row of availability_event. SinceMS is the at of the
// oldest ledger entry a clear removed, and nil on every other kind, which is how
// a cleared event that cleared nothing reads.
type AvailabilityEvent struct {
	ID       string
	AtMS     int64
	Kind     string
	Provider string
	Account  string
	Token    string
	Source   string
	Binding  string
	Note     string
	SinceMS  *int64
}

// LatencySample is one row of latency_sample: one probe of one candidate.
type LatencySample struct {
	ID      string
	AtMS    int64
	Token   string
	Host    string
	TTFTMS  int64
	TotalMS int64
	Err     string
}

// InsertAvailabilityEvent writes one availability observation of machine. A
// second write of the same id is refused.
func (d *DB) InsertAvailabilityEvent(machine string, e AvailabilityEvent) error {
	return d.Tx(func(t *Tx) error {
		if _, err := t.exec(`INSERT INTO availability_event
			(id, at_ms, kind, provider, account, token, source, binding, note, since_ms, machine)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, e.ID, e.AtMS, e.Kind, e.Provider, e.Account, e.Token,
			e.Source, e.Binding, e.Note, e.SinceMS, machine); err != nil {
			return fmt.Errorf("db: insert availability_event %s: %w", e.ID, err)
		}
		return nil
	})
}

// InsertLatencySample writes one probe result of machine. A second write of the
// same id is refused.
func (d *DB) InsertLatencySample(machine string, s LatencySample) error {
	return d.Private().Tx(func(t *Tx) error {
		if _, err := t.exec(`INSERT INTO latency_sample
			(id, at_ms, token, host, ttft_ms, total_ms, err, machine)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, s.ID, s.AtMS, s.Token, s.Host, s.TTFTMS, s.TotalMS, s.Err, machine); err != nil {
			return fmt.Errorf("db: insert latency_sample %s: %w", s.ID, err)
		}
		return nil
	})
}

// HistoryPruned is how many rows a retention pass removed from each table.
type HistoryPruned struct {
	Events  int64
	Samples int64
}

// PruneHistory deletes every row of both history tables older than cutoffMS,
// for every machine rather than this one alone: the file can hold a peer's
// history, and a peer's row ages out here on the same clock as this machine's.
//
// The tables are in different databases, so this is two transactions. What a
// failure between them leaves is old rows in one table, which the next pass
// deletes: the cutoff only moves forward. The counts say what was deleted, also
// beside an error.
func (d *DB) PruneHistory(cutoffMS int64) (HistoryPruned, error) {
	var out HistoryPruned
	var err error
	if out.Events, err = d.pruneHistoryTable(AvailabilityEventTable, cutoffMS); err != nil {
		return out, err
	}
	out.Samples, err = d.Private().pruneHistoryTable(LatencySampleTable, cutoffMS)
	return out, err
}

func (d *DB) pruneHistoryTable(tbl string, cutoffMS int64) (n int64, err error) {
	err = d.Tx(func(t *Tx) error {
		n, err = t.pruneHistoryTable(tbl, cutoffMS)
		return err
	})
	if err != nil {
		return 0, err
	}
	return n, nil
}

func (t *Tx) pruneHistoryTable(tbl string, cutoffMS int64) (int64, error) {
	query := "DELETE FROM " + quoteIdent(tbl) + " WHERE " + quoteIdent(historyAtColumn) + " < ?"
	res, err := t.exec(query, cutoffMS)
	if err != nil {
		return 0, fmt.Errorf("db: prune %s: %w", tbl, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("db: prune %s: count: %w", tbl, err)
	}
	return n, nil
}
