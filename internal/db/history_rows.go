package db

import (
	"context"
	"fmt"
	"time"
)

// The write seam of the limit and latency histories. A row is written once and
// never changed or deleted, so each insert is a plain INSERT.

// HistoryWindow is how far back what shows a history looks. It lives here so that
// every reader takes the one number.
const HistoryWindow = 30 * 24 * time.Hour

// The two histories of limits. They have the same columns and are in different
// databases: what a provider enforces is in the shared one, and what this machine
// alone ran into, whose reason may name its directories, in the private one.
const (
	usageLimitEventTable = "usage_limit_event"
	localLimitEventTable = "local_limit_event"
)

// UnixMS is the integer a history row's At is stored as: Unix milliseconds in
// UTC. A window compares it as a number because RFC3339 text with mixed offsets
// and fractional widths does not sort by time.
func UnixMS(t time.Time) int64 { return t.UTC().UnixMilli() }

// TimeFromUnixMS is UnixMS read back into a time.Time: the zero millisecond is
// the zero time, so a row without a time reads as a row with no time at all.
func TimeFromUnixMS(ms int64) time.Time {
	if ms == 0 {
		return time.Time{}
	}
	return time.UnixMilli(ms).UTC()
}

// LimitEvent is one line of the limits' history. SinceMS is the at of the oldest
// entry a clear removed, and nil on every other kind.
type LimitEvent struct {
	ID string
	// Machine is where it was observed; empty in an insert is this one.
	Machine  string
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

// LatencySample is one row of latency_sample: one probe of one candidate. The
// samples say how far this machine is from a provider, so they are in the private
// database.
type LatencySample struct {
	ID      string
	AtMS    int64
	Token   string
	Host    string
	TTFTMS  int64
	TotalMS int64
	Err     string
}

// UsageLimitEventAdd writes one line in the transaction of the limit it is about. A
// second write of the same id is refused.
func (t *Tx) UsageLimitEventAdd(e LimitEvent) error { return t.limitEventAdd(usageLimitEventTable, e) }

// UsageLimitEventKnown reports whether the line with this id was written.
func (t *Tx) UsageLimitEventKnown(id string) (bool, error) { return limitEventKnown(t.ctx, t.conn, id) }

func (d *DB) UsageLimitEventKnown(id string) (bool, error) {
	return limitEventKnown(context.Background(), d.sqlDB, id)
}

func limitEventKnown(ctx context.Context, q queryer, id string) (bool, error) {
	rows, err := q.QueryContext(ctx, `SELECT id FROM `+usageLimitEventTable+` WHERE id = ?`, id)
	if err != nil {
		return false, fmt.Errorf("db: find %s %s: %w", usageLimitEventTable, id, mapBusy(err))
	}
	ids, err := collectRows(rows, scanString)
	if err != nil {
		return false, fmt.Errorf("db: find %s %s: %w", usageLimitEventTable, id, mapBusy(err))
	}
	return len(ids) > 0, nil
}

// LocalLimitEventAdd is UsageLimitEventAdd for what concerns this machine alone. The
// transaction has to be one of Private.
func (t *Tx) LocalLimitEventAdd(e LimitEvent) error { return t.limitEventAdd(localLimitEventTable, e) }

func (t *Tx) limitEventAdd(table string, e LimitEvent) error {
	if e.Machine == "" {
		e.Machine = t.machine
	}
	if _, err := t.exec(`INSERT INTO `+quoteIdent(table)+`
		(id, machine, at_ms, kind, provider, account, token, source, binding, note, since_ms)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, e.ID, e.Machine, e.AtMS, e.Kind, e.Provider, e.Account, e.Token,
		e.Source, e.Binding, e.Note, e.SinceMS); err != nil {
		return fmt.Errorf("db: insert %s %s: %w", table, e.ID, mapBusy(err))
	}
	return nil
}

// InsertLatencySample writes one probe result of machine. A second write of the
// same id is refused.
func (d *DB) InsertLatencySample(machine string, s LatencySample) error {
	return d.privateHalf().Tx(func(t *Tx) error {
		if _, err := t.exec(`INSERT INTO latency_sample
			(id, at_ms, token, host, ttft_ms, total_ms, err, machine)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, s.ID, s.AtMS, s.Token, s.Host, s.TTFTMS, s.TotalMS, s.Err, machine); err != nil {
			return fmt.Errorf("db: insert latency_sample %s: %w", s.ID, err)
		}
		return nil
	})
}
