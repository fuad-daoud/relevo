package relevo

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/fuad-daoud/relevo/internal/housekeep"
	"github.com/fuad-daoud/relevo/internal/launch"
	"github.com/fuad-daoud/relevo/internal/spawn"
	"github.com/fuad-daoud/relevo/internal/store"
)

// gateNoTrailerNote is the record note of a run that died with no exit
// trailer: the process never reported, so nothing about its end is known.
const gateNoTrailerNote = "no exit trailer"

// storeRusageOf is the trailer's measurement as the store's own record: the
// pointers are shared, not copied, and nothing mutates them after the entry
// is queued. The round close and the gate advance both read through it, so
// the two records carry the same shape.
func storeRusageOf(r spawn.ProcRusage) *store.Rusage {
	return &store.Rusage{CPUMS: r.CPUMS, PeakMemBytes: r.PeakMemBytes,
		BaseBytes: r.BaseBytes, BurstBytes: r.BurstBytes, BurstSecs: r.BurstSecs,
		CPUSomeUsec: r.CPUSomeUsec, CPUFullUsec: r.CPUFullUsec,
		MemSomeUsec: r.MemSomeUsec, MemFullUsec: r.MemFullUsec,
		IOSomeUsec: r.IOSomeUsec, IOFullUsec: r.IOFullUsec,
		EvHigh: r.EvHigh, EvMax: r.EvMax, EvOOMKill: r.EvOOMKill}
}

// gateProcSpec is one process started through the gate runner's mechanics,
// freed of any binding: the tree it runs in, the shell command, the log it
// streams to, its scope unit and CPU pin, and the timeout that bounds it. A
// binding's round gate and a chain's check both start through this.
type gateProcSpec struct {
	Dir      string
	Command  string
	LogPath  string
	UnitName string
	CPUPin   string
	Timeout  time.Duration
	Env      []string

	// Tx is the state lock the caller holds, and Intent what it will save for a run
	// that is about to be started and has no process yet. Both go into the record of
	// the start, and without them there is no start.
	Tx     *store.Tx
	Intent func(run store.GateRun) launch.Intent
}

func (s gateProcSpec) intent(run store.GateRun) launch.Intent {
	if s.Intent == nil {
		return launch.Intent{}
	}
	return s.Intent(run)
}

// startGateProc starts spec's command and records the handle. A Start failure
// returns a non-nil record with Result "error" and a nil error, except for two
// that return a nil record and a typed error, as the command never ran and no
// record may blame it: a frozen slice's refusal is an *EnvironmentError, and a
// start that could not be recorded is a launch.ErrNotRecorded. Only chain
// checks read the first; the round gate converts it back below. attempt
// is stored on the run: 0 for a first run, 1 for the single re-run allowed
// after a daemon restart took the first one with it.
func startGateProc(ctx context.Context, rt Runtime, spec gateProcSpec, attempt int) (store.GateRun, *store.GateRecord, error) {
	// The check process is prepared through the same seam a round's start
	// uses.
	tmpDir, prepEnv, cleanupProc, err := prepareProc(ctx, rt, procRequest{
		kind: procKindCheck, key: spec.UnitName, tree: spec.Dir,
	})
	if err != nil {
		return store.GateRun{}, &store.GateRecord{Command: spec.Command, Result: "error", Note: err.Error(), LogPath: spec.LogPath}, nil
	}
	run := store.GateRun{Command: spec.Command, Attempt: attempt}
	h, err := launch.Starter{Runner: rt.Runner, Now: rt.Now, Tx: spec.Tx}.Start(ctx, spawn.ProcSpec{
		Dir:        spec.Dir,
		Argv:       []string{"sh", "-c", spec.Command + " 2>&1"},
		LogPath:    spec.LogPath,
		StreamPath: spec.LogPath,
		Env:        append(append([]string(nil), spec.Env...), prepEnv...),
		TmpDir:     tmpDir,
		Scope:      scopeFor(rt, store.Binding{}, scopeGate, spec.UnitName, spec.CPUPin),
	}, spec.intent(run))
	if err != nil {
		// Nothing started, so the directory the preparation made goes back:
		// no advance will ever run for a process that never existed.
		cleanupProc()
		if spawn.IsFrozenUnitError(err.Error()) {
			return store.GateRun{}, nil, &EnvironmentError{Reason: frozenCheckReason(rt)}
		}
		if errors.Is(err, launch.ErrNotRecorded) {
			// Nothing ran, so nothing is recorded against the command.
			return store.GateRun{}, nil, err
		}
		return store.GateRun{}, &store.GateRecord{Command: spec.Command, Result: "error", Note: err.Error(), LogPath: spec.LogPath}, nil
	}
	// The daemon has now seen this process alive: a later tick never judges it
	// lost to a restart.
	rt.Watched.Mark(h.PID, h.StartedAt.Unix())
	run.PID, run.StartedAt = h.PID, h.StartedAt.Unix()
	return run, nil, nil
}

// advanceGateProc advances spec's run one tick. next is non-nil only when the
// run must be replaced: the single re-run after a restart loss, carrying
// Attempt 1. Otherwise next is nil and done reports whether the run ended,
// with rec the record to attach. A run still in flight returns done == false
// and rec == nil, so the caller's handle stands.
func advanceGateProc(ctx context.Context, rt Runtime, run store.GateRun, spec gateProcSpec) (next *store.GateRun, done bool, rec *store.GateRecord, err error) {
	h := spawn.ProcHandle{PID: run.PID, StartedAt: time.Unix(run.StartedAt, 0)}
	alive, aerr := rt.Runner.Alive(ctx, h)
	if aerr != nil {
		// An OS hiccup is not evidence the process stopped: treat it as alive
		// this tick, the same rule the headless path applies.
		slog.Warn("gate liveness check failed; treating as alive", "pid", run.PID, "err", aerr)
		alive = true
	}
	if aerr == nil && alive {
		rt.Watched.Mark(run.PID, run.StartedAt)
	}
	elapsed := rt.Now().Sub(time.Unix(run.StartedAt, 0))

	if alive {
		if elapsed >= spec.Timeout {
			if kerr := rt.Runner.Kill(ctx, h, spec.LogPath); kerr != nil {
				slog.Warn("gate timeout kill failed", "pid", run.PID, "err", kerr)
			}
			// The timed-out run ends with this tick whether or not the kill
			// landed: nothing advances it again, so its temp dir goes now.
			removeCheckTmp(rt, spec.UnitName)
			rec = &store.GateRecord{Command: run.Command, Result: "timeout", DurationMS: elapsed.Milliseconds(), LogPath: spec.LogPath}
			housekeep.NameDiskFull(rec)
			return nil, true, rec, nil
		}
		return nil, false, nil, nil
	}

	code, ok := rt.Runner.ExitCode(ctx, h, spec.LogPath)
	rec = &store.GateRecord{Command: run.Command, LogPath: spec.LogPath, DurationMS: elapsed.Milliseconds()}
	// The rusage trailer rides the same stream as the exit trailer, whatever
	// the exit was: a present trailer joins the record, a missing one leaves
	// it nil. A timed-out run never reaches here.
	if r, rok := rt.Runner.Rusage(ctx, h, spec.LogPath); rok {
		rec.Rusage = storeRusageOf(r)
	}
	switch {
	case !ok:
		// A process this daemon never saw alive, whose recorded start predates
		// the daemon, was taken down by the daemon's own restart: run it once
		// more, as Attempt 1, instead of reporting the interruption as the
		// command's failure. Attempt 1 is the last one: a second loss reports
		// an error rather than starting a third run.
		if run.Attempt == 0 && lostToRestart(rt, run.PID, run.StartedAt) {
			nr, rrec, rerr := startGateProc(ctx, rt, spec, 1)
			if rrec != nil {
				return nil, true, rrec, rerr // the re-run could not start: report it
			}
			if rerr != nil {
				return nil, false, nil, rerr
			}
			return &nr, false, nil, rerr
		}
		rec.Result = "error"
		rec.Note = gateNoTrailerNote
	case code == 0:
		rec.Result = "pass"
		rec.ExitCode = 0
	default:
		rec.Result = "fail"
		rec.ExitCode = code
	}
	// Every path that reaches here ends the run -- pass, fail, or the error
	// of a process that left no trailer -- so the check's temp dir goes with
	// it. A re-run does not: it keeps the directory for the new process.
	housekeep.NameDiskFull(rec)
	removeCheckTmp(rt, spec.UnitName)
	return nil, true, rec, nil
}
