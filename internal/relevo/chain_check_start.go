package relevo

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/launch"
	"github.com/fuad-daoud/relevo/internal/spawn"
	"github.com/fuad-daoud/relevo/internal/store"
)

// startFailure is the error of a check or a cleanup that was refused a process, which its
// row has on record.
func startFailure(c db.ChainRow, what string, row db.ChainCheckRow) error {
	return fmt.Errorf("chain %s %s %d: %s", c.Name, what, row.Run, row.Note)
}

// chainCheckPut is a test seam: nil in production, where the row that fills a
// spawned run's PID is written through tx.ChainCheckPut. A test sets it to
// inject a row-write failure after the process exists, which is the window that
// must not leave an orphan behind.
var chainCheckPut func(tx *store.Tx, name string, row db.ChainCheckRow) error

func putChainCheck(tx *store.Tx, name string, row db.ChainCheckRow) error {
	if chainCheckPut != nil {
		return chainCheckPut(tx, name, row)
	}
	return tx.ChainCheckPut(name, row)
}

// chainStartCheck starts one chain check run in the chain's tree, scoped to
// the gate quota; the check's log streams to the round-file path the row
// records, sealed into a round_file row when the run ends.
//
// The tracking row is written first, as "starting", so a crash between spawn
// and PID fill leaves a settleable row, not an untracked process. A spawn
// that fails marks the row failed; a PID fill that fails kills the process.
func chainStartCheck(ctx context.Context, rt Runtime, tx *store.Tx, c db.ChainRow, step, command string) (int, error) {
	if rt.Runner == nil {
		return 0, errors.New("no runner")
	}
	run, visit, err := chainNextRun(tx, c.Name, step)
	if err != nil {
		return 0, err
	}
	member, round, err := chainCheckLogTarget(tx, c)
	if err != nil {
		return 0, err
	}
	if err := chainCheckEnsureSet(rt, tx, c); err != nil {
		return 0, err
	}
	spec := chainCheckSpec(rt, c, run, command, rt.Store.CheckLogPath(member, round, run))
	spec.CPUPin = chainCheckPin(tx, c)
	// Refused before the row is written, and returned typed: the chain halts
	// on the environment's reason instead of recording a red check.
	if err := preflightDisk(rt, spec.Dir); err != nil {
		return 0, err
	}
	row := db.ChainCheckRow{
		Run: run, Step: step, Visit: visit, Command: command,
		Result: chainCheckStarting, Log: spec.LogPath, CreatedAt: rt.Now().UTC(),
	}
	if err := tx.ChainCheckPut(c.Name, row); err != nil {
		return 0, err
	}
	spec.Tx, spec.Intent = tx, chainCheckIntent(c, row)
	got, rec, serr := startGateProc(ctx, rt, spec, 0)
	if serr != nil {
		// A frozen slice refused the spawn: the tracking row settles as
		// could-not-start, never red and never sealed, and the refusal
		// returns typed, so the flow halts on the environment wording. A start
		// that could not be recorded is no fault of the command either.
		row.Result = chainCheckCouldNotStart
		row.Note = serr.Error()
		if perr := tx.ChainCheckPut(c.Name, row); perr != nil {
			return 0, perr
		}
		return 0, serr
	}
	if rec != nil {
		row.Result = "error"
		row.Note = rec.Note
		if perr := tx.ChainCheckPut(c.Name, row); perr != nil {
			return 0, perr
		}
		return 0, startFailure(c, "check", row)
	}
	row = runningChainCheck(row, got)
	if err := putChainCheck(tx, c.Name, row); err != nil {
		// The row cannot name the process just started, so the chain would
		// never learn of it: kill it and report the write failure.
		h := spawn.ProcHandle{PID: got.PID, StartedAt: time.Unix(got.StartedAt, 0)}
		if kerr := rt.Runner.Kill(ctx, h, spec.LogPath); kerr != nil {
			slog.Warn("chain check: kill after a failed row write", "chain", c.Name, "run", run, "err", kerr)
			return 0, err
		}
		// What stays of the record is settled when the lock is taken next.
		_ = tx.ChainCheckForget(c, run)
		return 0, err
	}
	return run, nil
}

// chainCheckIntent is what a chain's check or cleanup saves once its process runs.
func chainCheckIntent(c db.ChainRow, row db.ChainCheckRow) func(store.GateRun) launch.Intent {
	return func(run store.GateRun) launch.Intent {
		check := runningChainCheck(row, run)
		check.ChainID = c.ID
		return launch.Intent{Part: store.PartCheck, Chain: c.Name, Check: &check}
	}
}

func runningChainCheck(row db.ChainCheckRow, run store.GateRun) db.ChainCheckRow {
	row.PID, row.StartedAt, row.Attempt, row.Result = run.PID, run.StartedAt, run.Attempt, ""
	return row
}

// chainStartOrAdoptCheck starts a check run unless one is alive: a resume
// re-entering a check step adopts the earlier run rather than starting a
// second one on the same tree.
func chainStartOrAdoptCheck(ctx context.Context, rt Runtime, tx *store.Tx, c db.ChainRow, step, command string) (int, error) {
	if run, err := chainCheckLiveRun(ctx, rt, tx, c); err != nil {
		return 0, err
	} else if run > 0 {
		return run, nil
	}
	return chainStartCheck(ctx, rt, tx, c, step, command)
}
