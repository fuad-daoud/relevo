package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/fuad-daoud/relevo/internal/hlc"
)

// ServeScope is the scope of the limits a server keeps for the rounds it runs for
// its clients. The machine's own rounds have the empty scope.
const ServeScope = "serve"

// Limit is one subject's usage limits in one scope: a provider's, or one account's.
type Limit struct {
	Scope   string
	Subject string
	// Value is the JSON of the entries, nil once cleared.
	Value json.RawMessage
	// Stamp is the last edit, and Machine where it was made.
	Stamp     hlc.Stamp
	Machine   string
	UpdatedAt time.Time
}

const limitCols = `scope, subject, value, stamp, machine, updated_at`

// LimitPut writes one whole row unless the one that is there is newer, and reports
// whether it did; an empty Machine is this one. A limit read before it was cleared
// must not come back, whoever brings it.
func (t *Tx) LimitPut(l Limit) (bool, error) {
	if l.Stamp == 0 || l.Stamp > math.MaxInt64 {
		return false, fmt.Errorf("db: limit of %s: stamp %s does not fit: %w", l.Subject, l.Stamp, ErrInvalid)
	}
	if l.Machine == "" {
		l.Machine = t.machine
	}
	var value any
	if l.Value != nil {
		value = string(l.Value)
	}
	res, err := t.exec(`INSERT INTO usage_limit (`+limitCols+`)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (scope, subject) DO UPDATE SET value = excluded.value, stamp = excluded.stamp,
			machine = excluded.machine, updated_at = excluded.updated_at
		WHERE (excluded.stamp, excluded.machine) > (usage_limit.stamp, usage_limit.machine)`,
		l.Scope, l.Subject, value, int64(l.Stamp), l.Machine, formatTime(l.UpdatedAt))
	if err != nil {
		return false, fmt.Errorf("db: limit of %s: %w", l.Subject, mapBusy(err))
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("db: limit of %s: %w", l.Subject, err)
	}
	if n > 0 {
		t.touchLimit(l.Scope, l.Subject)
	}
	return n > 0, nil
}

// Limits returns a scope's rows, the cleared ones too, in the order they were last
// edited.
func (d *DB) Limits(scope string) ([]Limit, error) {
	return limits(context.Background(), d.sqlDB, scope)
}

func (t *Tx) Limits(scope string) ([]Limit, error) { return limits(t.ctx, t.conn, scope) }

func limits(ctx context.Context, q queryer, scope string) ([]Limit, error) {
	rows, err := q.QueryContext(ctx, `SELECT `+limitCols+`
		FROM usage_limit WHERE scope = ? ORDER BY stamp, subject`, scope)
	if err != nil {
		return nil, fmt.Errorf("db: limits: %w", mapBusy(err))
	}
	out, err := collectRows(rows, scanLimit)
	if err != nil {
		return nil, fmt.Errorf("db: limits: %w", mapBusy(err))
	}
	return out, nil
}

// LimitValue is the JSON of a subject's entries, nil when it has none.
func (t *Tx) LimitValue(scope, subject string) (json.RawMessage, error) {
	return t.limitValue(`SELECT value FROM usage_limit WHERE scope = ? AND subject = ?`, scope, subject)
}

func scanLimit(s rowScanner) (Limit, error) {
	var l Limit
	var value *string
	var stamp int64
	if err := s.Scan(&l.Scope, &l.Subject, &value, &stamp, &l.Machine, textTime{&l.UpdatedAt}); err != nil {
		return Limit{}, err
	}
	if value != nil {
		l.Value = json.RawMessage(*value)
	}
	l.Stamp = hlc.Stamp(stamp)
	return l, nil
}

// The limits that concern this machine alone are in the private database: a *DB
// read goes there by itself, a transaction has to be one of Private. They have no
// stamp, because no other machine ever has one to compare.

func (t *Tx) LocalLimitPut(scope, subject string, value json.RawMessage) error {
	if _, err := t.exec(`INSERT OR REPLACE INTO local_limit (scope, subject, value) VALUES (?, ?, ?)`,
		scope, subject, string(value)); err != nil {
		return fmt.Errorf("db: local limit of %s: %w", subject, mapBusy(err))
	}
	return nil
}

// LocalLimitValue is LimitValue of this machine's own limits.
func (t *Tx) LocalLimitValue(scope, subject string) (json.RawMessage, error) {
	return t.limitValue(`SELECT value FROM local_limit WHERE scope = ? AND subject = ?`, scope, subject)
}

// LocalLimits returns a scope's rows, of which only the subject and the value are
// set.
func (d *DB) LocalLimits(scope string) ([]Limit, error) {
	rows, err := d.privateHalf().sqlDB.QueryContext(context.Background(),
		`SELECT subject, value FROM local_limit WHERE scope = ? ORDER BY subject`, scope)
	if err != nil {
		return nil, fmt.Errorf("db: local limits: %w", mapBusy(err))
	}
	out, err := collectRows(rows, func(s rowScanner) (Limit, error) {
		l := Limit{Scope: scope}
		var value string
		err := s.Scan(&l.Subject, &value)
		l.Value = json.RawMessage(value)
		return l, err
	})
	if err != nil {
		return nil, fmt.Errorf("db: local limits: %w", mapBusy(err))
	}
	return out, nil
}

func (t *Tx) limitValue(query, scope, subject string) (json.RawMessage, error) {
	var value *string
	err := t.queryRow(query, scope, subject).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && value == nil) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("db: limit of %s: %w", subject, mapBusy(err))
	}
	return json.RawMessage(*value), nil
}
