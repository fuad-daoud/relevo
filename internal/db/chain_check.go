package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// chain_check records one check step's run for a chain. A run is identified
// by the chain and a run number the caller allocates with ChainCheckNextRun,
// so a re-run never overwrites an earlier row.

type ChainCheckRow struct {
	ChainID    string
	Run        int
	Step       string
	Visit      int
	Command    string
	PID        int
	StartedAt  int64
	Attempt    int
	Result     string
	ExitCode   int
	DurationMS int64
	Log        string
	Note       string
	CreatedAt  time.Time
}

const chainCheckCols = `chain_id, run, step, visit, command, pid, started_at, attempt, result, exit_code, duration_ms, log, note, created_at`

// ChainCheckPut writes one check row, replacing any row with the same chain
// and run.
func (t *Tx) ChainCheckPut(c ChainCheckRow) error {
	createdAt := c.CreatedAt
	if createdAt.IsZero() {
		createdAt = time.Now()
	}
	if err := t.touchChain(c.ChainID); err != nil {
		return err
	}
	if _, err := t.exec(`INSERT OR REPLACE INTO chain_check
			(chain_id, run, step, visit, command, pid, started_at, attempt, result, exit_code, duration_ms, log, note, created_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		c.ChainID, c.Run, c.Step, c.Visit, c.Command, c.PID, c.StartedAt, c.Attempt,
		c.Result, c.ExitCode, c.DurationMS, c.Log, c.Note, formatTime(createdAt)); err != nil {
		return fmt.Errorf("db: chain check put %s/%d: %w", c.ChainID, c.Run, mapBusy(err))
	}
	return nil
}

// ChainCheckGet returns chain id's check run, and whether it was found.
func (d *DB) ChainCheckGet(id string, run int) (ChainCheckRow, bool, error) {
	c, err := scanChainCheck(d.sqlDB.QueryRowContext(context.Background(),
		`SELECT `+chainCheckCols+` FROM chain_check WHERE chain_id = ? AND run = ?`, id, run))
	if errors.Is(err, sql.ErrNoRows) {
		return ChainCheckRow{}, false, nil
	}
	if err != nil {
		return ChainCheckRow{}, false, fmt.Errorf("db: chain check get %s/%d: %w", id, run, mapBusy(err))
	}
	return c, true, nil
}

// ChainCheckOpen returns every check row still running for owner's chains: a
// row with no result and a recorded process. Settled rows and rows whose
// process was never recorded are not running.
func (d *DB) ChainCheckOpen(owner string) ([]ChainCheckRow, error) {
	rows, err := d.sqlDB.QueryContext(context.Background(),
		`SELECT cc.chain_id, cc.run, cc.step, cc.visit, cc.command, cc.pid,
			cc.started_at, cc.attempt, cc.result, cc.exit_code, cc.duration_ms,
			cc.log, cc.note, cc.created_at
		FROM chain_check cc JOIN chain ch ON ch.id = cc.chain_id
		WHERE ch.machine = ? AND ch.owner = ? AND ch.removed_at IS NULL AND cc.result = '' AND cc.pid != 0`,
		d.machine, owner)
	if err != nil {
		return nil, fmt.Errorf("db: chain check open %s: %w", owner, mapBusy(err))
	}
	out, err := collectRows(rows, scanChainCheck)
	if err != nil {
		return nil, fmt.Errorf("db: chain check open %s: %w", owner, mapBusy(err))
	}
	return out, nil
}

// chainChecks returns every run of a chain in order.
func chainChecks(ctx context.Context, q queryer, id string) ([]ChainCheckRow, error) {
	rows, err := q.QueryContext(ctx, `SELECT `+chainCheckCols+` FROM chain_check WHERE chain_id = ? ORDER BY run`, id)
	if err != nil {
		return nil, fmt.Errorf("db: chain checks %s: %w", id, mapBusy(err))
	}
	out, err := collectRows(rows, scanChainCheck)
	if err != nil {
		return nil, fmt.Errorf("db: chain checks %s: %w", id, mapBusy(err))
	}
	return out, nil
}

// ChainCheckNextRun returns the next run number for chain id. The count rises
// with every recorded run, so a re-run never reuses a number.
func (t *Tx) ChainCheckNextRun(id string) (int, error) {
	var next int
	if err := t.queryRow(`SELECT COALESCE(MAX(run), 0) + 1 FROM chain_check WHERE chain_id = ?`, id).Scan(&next); err != nil {
		return 0, fmt.Errorf("db: chain check next run %s: %w", id, mapBusy(err))
	}
	return next, nil
}

func scanChainCheck(s rowScanner) (ChainCheckRow, error) {
	var c ChainCheckRow
	err := s.Scan(&c.ChainID, &c.Run, orEmpty{&c.Step}, orZero[int]{&c.Visit}, orEmpty{&c.Command}, orZero[int]{&c.PID},
		orZero[int64]{&c.StartedAt}, orZero[int]{&c.Attempt}, orEmpty{&c.Result}, orZero[int]{&c.ExitCode},
		orZero[int64]{&c.DurationMS}, orEmpty{&c.Log}, orEmpty{&c.Note}, textTime{&c.CreatedAt})
	return c, err
}
