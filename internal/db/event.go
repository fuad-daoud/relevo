package db

import (
	"context"
	"database/sql"
	"fmt"
)

// Events returns bindingID's events, restricted to round when it is non-zero.
func (d *DB) Events(bindingID string, round int) ([]Event, error) {
	return listEvents(context.Background(), d.sqlDB, bindingID, round)
}

func (t *Tx) Events(bindingID string, round int) ([]Event, error) {
	return listEvents(t.ctx, t.conn, bindingID, round)
}

func listEvents(ctx context.Context, q queryer, bindingID string, round int) ([]Event, error) {
	query := `SELECT id, binding_id, round_id, seq, ts, kind, direction, note, path, delivered_at,
			confirmed, late, flagged, flagged_by, entry_json
		FROM event WHERE binding_id = ?`
	args := []any{bindingID}
	if round != 0 {
		query += ` AND round_id IN (SELECT id FROM round WHERE binding_id = ? AND number = ?)`
		args = append(args, bindingID, round)
	}
	query += ` ORDER BY seq ASC`

	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("db: events: %w", err)
	}
	out, err := collectRows(rows, scanEvent)
	if err != nil {
		return nil, fmt.Errorf("db: events: %w", err)
	}
	return out, nil
}

func scanEvent(s rowScanner) (Event, error) {
	var e Event
	var roundID sql.Null[string]
	var ts string
	var note, path, deliveredAt sql.Null[string]
	var confirmed, late int64
	var flagged sql.Null[int64]
	var flaggedBy sql.Null[string]

	if err := s.Scan(&e.ID, &e.BindingID, &roundID, &e.Seq, &ts, &e.Kind, &e.Direction, &note, &path, &deliveredAt,
		&confirmed, &late, &flagged, &flaggedBy, &e.EntryJSON); err != nil {
		return Event{}, fmt.Errorf("scan: %w", err)
	}

	t, err := parseTime(ts)
	if err != nil {
		return Event{}, fmt.Errorf("parse ts: %w", err)
	}
	e.TS = t
	e.RoundID = ptrIfValid(roundID)
	e.Note = ptrIfValid(note)
	e.Path = ptrIfValid(path)
	if deliveredAt.Valid {
		dt, err := parseTime(deliveredAt.V)
		if err != nil {
			return Event{}, fmt.Errorf("parse delivered_at: %w", err)
		}
		e.DeliveredAt = &dt
	}
	e.Confirmed = confirmed != 0
	e.Late = late != 0
	e.Flagged = intPtr(flagged)
	e.FlaggedBy = ptrIfValid(flaggedBy)

	return e, nil
}
