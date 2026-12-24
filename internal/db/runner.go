package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// ErrRunnerOpen reports that an earlier start of the same part has yet to be settled.
var ErrRunnerOpen = errors.New("an earlier start is not settled")

// Runner is a process relevo may have started. The rows are in the private file.
type Runner struct {
	Key   RunnerKey
	Owner string
	Token string
	Unit  string
	Site  string
	// Running is false until the start returned a pid.
	Running   bool
	PID       int
	StartedAt int64
	Log       string
	At        time.Time
	// Intent is what the start was about to save, empty once that is saved.
	Intent string
}

// RunnerKey names one part of one round of a binding, or one check of a chain.
type RunnerKey struct {
	Binding string
	Round   int
	Part    string
}

const runnerCols = `binding_id, round, part, owner, token, unit, site, state, pid, started_at, log_path, at, intent`

// RunnerStart writes the row of a process that is about to be started. A row of the
// same part that is still open is kept, and is ErrRunnerOpen: what it names may be
// running. One that was saved as running is replaced, since whoever starts this part
// again has judged the process its record names.
func (d *DB) RunnerStart(r Runner) error {
	return d.Private().Tx(func(t *Tx) error {
		var open int
		if err := t.queryRow(`SELECT count(*) FROM runner WHERE binding_id = ? AND part = ? AND intent IS NOT NULL`,
			r.Key.Binding, r.Key.Part).Scan(&open); err != nil {
			return runnerErr(r.Key, err)
		}
		if open > 0 {
			return runnerErr(r.Key, ErrRunnerOpen)
		}
		_, err := t.exec(`INSERT OR REPLACE INTO runner (binding_id, round, part, owner, token, unit, site, state, log_path, at, intent)
			VALUES (?, ?, ?, ?, ?, ?, ?, 'starting', ?, ?, ?)`,
			r.Key.Binding, r.Key.Round, r.Key.Part, r.Owner, r.Token, r.Unit, r.Site, r.Log, formatTime(r.At), r.Intent)
		return runnerErr(r.Key, err)
	})
}

// RunnerRunning records the process of a started row.
func (d *DB) RunnerRunning(k RunnerKey, pid int, startedAt int64) error {
	return d.runnerExec(k, `UPDATE runner SET state = 'running', pid = ?, started_at = ? WHERE binding_id = ? AND round = ? AND part = ?`,
		pid, startedAt, k.Binding, k.Round, k.Part)
}

// RunnerSettled records that the binding or the check now names this process.
func (d *DB) RunnerSettled(k RunnerKey, pid int, startedAt int64) error {
	return d.runnerExec(k, `UPDATE runner SET state = 'running', pid = ?, started_at = ?, intent = NULL
		WHERE binding_id = ? AND round = ? AND part = ?`, pid, startedAt, k.Binding, k.Round, k.Part)
}

// RunnerDelete removes one row.
func (d *DB) RunnerDelete(k RunnerKey) error {
	return d.runnerExec(k, `DELETE FROM runner WHERE binding_id = ? AND round = ? AND part = ?`, k.Binding, k.Round, k.Part)
}

// RunnersDeleteSettled removes every row of a binding but those still open.
func (d *DB) RunnersDeleteSettled(id string) error {
	return d.runnerExec(RunnerKey{Binding: id}, `DELETE FROM runner WHERE binding_id = ? AND intent IS NULL`, id)
}

func (d *DB) runnerExec(k RunnerKey, query string, args ...any) error {
	return d.Private().Tx(func(t *Tx) error {
		_, err := t.exec(query, args...)
		return runnerErr(k, err)
	})
}

// RunnersOpen returns the rows of one owner whose start has yet to be settled.
func (d *DB) RunnersOpen(owner string) ([]Runner, error) {
	return d.runners(`owner = ? AND intent IS NOT NULL`, owner)
}

// RunnersOf returns every row of a binding or a chain.
func (d *DB) RunnersOf(id string) ([]Runner, error) { return d.runners(`binding_id = ?`, id) }

func (d *DB) runners(where, arg string) ([]Runner, error) {
	rows, err := d.Private().sqlDB.QueryContext(context.Background(),
		`SELECT `+runnerCols+` FROM runner WHERE `+where+` ORDER BY at, binding_id, part, round`, arg)
	if err != nil {
		return nil, fmt.Errorf("db: runners: %w", mapBusy(err))
	}
	out, err := collectRows(rows, scanRunner)
	if err != nil {
		return nil, fmt.Errorf("db: runners: %w", mapBusy(err))
	}
	return out, nil
}

func scanRunner(s rowScanner) (Runner, error) {
	var r Runner
	var state string
	var intent sql.NullString
	err := s.Scan(&r.Key.Binding, &r.Key.Round, &r.Key.Part, &r.Owner, &r.Token, &r.Unit, &r.Site, &state,
		&r.PID, &r.StartedAt, &r.Log, textTime{&r.At}, &intent)
	r.Running, r.Intent = state == "running", intent.String
	return r, err
}

func runnerErr(k RunnerKey, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("db: runner %s of %s: %w", k.Part, k.Binding, mapBusy(err))
}
