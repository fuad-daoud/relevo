package db

import (
	"context"
	"fmt"
	"strings"
	"time"
)

const eventCols = `binding_id, seq, round, ts, kind, direction, entry, path, confirmed, delivered_at, route, admitted_at`

func scanEvent(s rowScanner) (Event, error) {
	var e Event
	err := s.Scan(&e.BindingID, &e.Seq, &e.Round, textTime{&e.TS}, &e.Kind, &e.Direction, &e.Entry,
		orEmpty{&e.Path}, &e.Confirmed, textTimePtr{&e.DeliveredAt}, orEmpty{&e.Route}, textTimePtr{&e.AdmittedAt})
	return e, err
}

func listEvents(ctx context.Context, q queryer, bindingID, where string, args ...any) ([]Event, error) {
	return readEvents(ctx, q, bindingID, `SELECT `+eventCols+` FROM event WHERE binding_id = ? `+where+` ORDER BY seq ASC`, args...)
}

// roundEventsQuery reads one round of a binding, which the plus makes SQLite find by the
// index of the rounds: it would read the whole log of the binding to have it in order.
const roundEventsQuery = `SELECT ` + eventCols + ` FROM event WHERE binding_id = ? AND round = ? ORDER BY +seq ASC`

func roundEvents(ctx context.Context, q queryer, bindingID string, round int) ([]Event, error) {
	return readEvents(ctx, q, bindingID, roundEventsQuery, round)
}

func readEvents(ctx context.Context, q queryer, bindingID, query string, args ...any) ([]Event, error) {
	rows, err := q.QueryContext(ctx, query, append([]any{bindingID}, args...)...)
	if err != nil {
		return nil, fmt.Errorf("db: events of %s: %w", bindingID, mapBusy(err))
	}
	out, err := collectRows(rows, scanEvent)
	if err != nil {
		return nil, fmt.Errorf("db: events of %s: %w", bindingID, mapBusy(err))
	}
	return out, nil
}

// Events returns a binding's log in order, restricted to one round when round is not 0.
func (d *DB) Events(bindingID string, round int) ([]Event, error) {
	if round == 0 {
		return listEvents(context.Background(), d.sqlDB, bindingID, "")
	}
	return roundEvents(context.Background(), d.sqlDB, bindingID, round)
}

// EventsAfter returns the entries of a binding's log that follow one of them.
func (d *DB) EventsAfter(bindingID string, seq int) ([]Event, error) {
	return listEvents(context.Background(), d.sqlDB, bindingID, `AND seq > ?`, seq)
}

// EventsFor returns what some rounds of a binding are computed from: their own
// entries, and every entry of the kinds that count for the rounds after them.
func (t *Tx) EventsFor(bindingID string, rounds []int, kinds ...string) ([]Event, error) {
	args := make([]any, 0, len(rounds)+len(kinds))
	for _, n := range rounds {
		args = append(args, n)
	}
	for _, k := range kinds {
		args = append(args, k)
	}
	return listEvents(t.ctx, t.conn, bindingID,
		`AND (round IN (`+marks(len(rounds))+`) OR kind IN (`+marks(len(kinds))+`))`, args...)
}

// marks is a list of n placeholders.
func marks(n int) string { return strings.TrimSuffix(strings.Repeat("?, ", n), ", ") }

func (t *Tx) appendEvent(bindingID string, e Event) error {
	r, err := t.touchRound(bindingID, e.Round)
	if err != nil {
		return err
	}
	if _, err := t.exec(`INSERT INTO event (`+eventCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		bindingID, e.Seq, e.Round, formatTime(e.TS), e.Kind, e.Direction, e.Entry, nullIfEmpty(e.Path),
		e.Confirmed, timeOrNull(e.DeliveredAt), nullIfEmpty(e.Route), timeOrNull(e.AdmittedAt)); err != nil {
		return fmt.Errorf("db: event %s#%d: %w", bindingID, e.Seq, mapBusy(err))
	}
	r.change(true)
	return nil
}

// EventConfirm marks one entry delivered at a time, by route when that is not empty.
// The entry itself says nothing about its delivery and is never written again.
func (t *Tx) EventConfirm(bindingID string, seq int, at time.Time, route string) error {
	if _, err := t.exec(`UPDATE event SET confirmed = 1, delivered_at = ?, route = ? WHERE binding_id = ? AND seq = ?`,
		formatTime(at), nullIfEmpty(route), bindingID, seq); err != nil {
		return fmt.Errorf("db: confirm event %s#%d: %w", bindingID, seq, mapBusy(err))
	}
	return nil
}

// EventAdmit records when a push route took one entry, or with nil that it did not.
func (t *Tx) EventAdmit(bindingID string, seq int, at *time.Time) error {
	if _, err := t.exec(`UPDATE event SET admitted_at = ? WHERE binding_id = ? AND seq = ?`,
		timeOrNull(at), bindingID, seq); err != nil {
		return fmt.Errorf("db: admit event %s#%d: %w", bindingID, seq, mapBusy(err))
	}
	return nil
}

// EventMaxSeq returns the number of the newest entry of a binding's log, 0 for none.
func (t *Tx) EventMaxSeq(bindingID string) (n int, err error) {
	if err := t.queryRow(`SELECT MAX(seq) FROM event WHERE binding_id = ?`, bindingID).Scan(orZero[int]{&n}); err != nil {
		return 0, fmt.Errorf("db: newest event of %s: %w", bindingID, mapBusy(err))
	}
	return n, nil
}
