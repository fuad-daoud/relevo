package main

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"time"

	"github.com/fuad-daoud/relevo/internal/chain"
	"github.com/fuad-daoud/relevo/internal/store"
	relevosync "github.com/fuad-daoud/relevo/internal/sync"
	"github.com/fuad-daoud/relevo/internal/sync/verb"
)

// idlePoll is how often an idle daemon is sampled; a test shortens it.
var idlePoll = 30 * time.Second

// daemonIdleMessage is logged between the last sample and the exit it decides; a
// test stores work at that moment.
const daemonIdleMessage = "relevo daemon: idle, exiting"

// daemonActivity is one sample of what the daemon has to do, and whether the
// state root is still the one it locked.
type daemonActivity struct {
	// Running is a builder or a gate running here.
	Running bool
	Queued  bool
	// Open is a round or a chain in progress with no process here: one on a
	// server, or between two steps. Only the daemon moves it on, and a verb that
	// waits for it says nothing to the daemon.
	Open bool
	// Owed is a report that has not reached its MasterMind. Some sessions are
	// told by the daemon, when their turn ends.
	Owed bool
	// SyncOn keeps the daemon alive: a machine whose sync is on needs a process
	// to export and pull, and an idle exit would stop both until the next
	// command happened to start one.
	SyncOn bool
	// Joining is an enable's join running in this process. The mark goes on
	// only when the join ends, and a first join that uploads every large body
	// can outlast the idle period with no client connected.
	Joining  bool
	RootHeld bool
}

func (a daemonActivity) busy() bool {
	return a.Running || a.Queued || a.Open || a.Owed || a.SyncOn || a.Joining
}

// idleExit decides whether an idle daemon exits: the root is gone or
// displaced, or nothing is busy and the idle period elapsed. It is pure, so a
// table test pins every condition.
func idleExit(a daemonActivity, idleFor, after time.Duration) bool {
	if !a.RootHeld {
		return true
	}
	if a.busy() {
		return false
	}
	if after <= 0 {
		return false
	}
	return idleFor >= after
}

// daemonActivityNow samples the daemon's activity, stat'ing the root first: a
// missing root must exit at once, and so must a displaced lock -- touching a
// deleted root re-creates it with an empty database whose every read fails,
// and those failures would keep the daemon busy forever. An unreadable root must
// never read as idle, so a failed read counts as busy.
func daemonActivityNow(root string, lock *store.DaemonLock, st *store.Store) daemonActivity {
	var a daemonActivity
	if _, err := os.Stat(root); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return a
		}
		slog.Warn("relevo daemon: idle stat root", "root", root, "err", err)
		a.Running = true
		return a
	}
	if lock.Displaced() {
		slog.Warn("relevo daemon: state root re-created under the daemon", "root", root)
		return a
	}
	a.RootHeld = true

	if st != nil {
		bindings, err := st.List()
		if err != nil {
			slog.Warn("relevo daemon: idle read bindings", "err", err)
			a.Running = true
			return a
		}
		chains, err := st.Chains()
		if err != nil {
			slog.Warn("relevo daemon: idle read chains", "err", err)
			a.Running = true
			return a
		}
		for _, c := range chains {
			if chain.Status(c.Status) == chain.StatusRunning {
				a.Open = true
			}
		}
		for _, b := range bindings {
			a.addBinding(st, b, time.Now())
		}
		a.SyncOn = syncSampledOn(st)
	}
	return a
}

// owedFor is how long a report that did not reach its MasterMind keeps a daemon
// alive. A session that ended never takes it, and one that comes back later
// starts a daemon with its first verb.
const owedFor = 24 * time.Hour

// addBinding adds what one binding gives the daemon to do.
func (a *daemonActivity) addBinding(st *store.Store, b store.Binding, now time.Time) {
	if b.Builder.Headless() && b.Builder.PID != 0 || b.GateRun != nil {
		a.Running = true
	}
	if !b.QueuedAt.IsZero() || b.Builder.RemoteQueue != nil {
		a.Queued = true
	}
	if b.State == store.StateDone {
		return
	}
	entries, err := st.ReadLog(b.Name)
	if err != nil {
		slog.Warn("relevo daemon: idle read log", "binding", b.Name, "err", err)
		a.Running = true
		return
	}
	if b.State == store.StateActive && verb.RoundInFlight(b, entries) {
		a.Open = true
	}
	for _, e := range entries {
		if e.Direction == store.DirToMasterMind && !e.Confirmed && now.Sub(e.TS) < owedFor {
			a.Owed = true
		}
	}
}

// relieveIdleDaemon starts another daemon when work arrived while this one was
// leaving. A verb that stored it in that moment saw the lock still held and
// started none, so the daemon looks again after its lock is free.
func relieveIdleDaemon(root string) {
	if _, err := os.Stat(root); err != nil {
		return
	}
	st := store.New(root)
	defer func() { _ = st.Close() }()
	if a := daemonActivityNow(root, nil, st); !a.RootHeld || !a.busy() {
		return
	}
	if err := daemonStarter(root); err != nil {
		slog.Warn("relevo daemon: work arrived while leaving and no daemon could be started", "err", err)
	}
}

// syncSampledOn reads the machine-local enabled marker; a failed read counts
// as busy, so the daemon never exits on a sample it could not take.
func syncSampledOn(st *store.Store) bool {
	mdb, err := st.DBIfExists()
	if err != nil {
		slog.Warn("relevo daemon: idle open database", "err", err)
		return true
	}
	if mdb == nil {
		return false
	}
	local, err := relevosync.LocalHandle(mdb)
	if err != nil {
		return false
	}
	state, err := relevosync.ReadState(local)
	if err != nil {
		slog.Warn("relevo daemon: idle read sync marker", "err", err)
		return true
	}
	return state.Enabled
}

// watchDaemonIdle cancels the daemon's context once it has been idle for
// after: the first idle sample starts the clock and any busy sample resets
// it. A nil now is time.Now.
func watchDaemonIdle(ctx context.Context, cancel context.CancelFunc, after, poll time.Duration, now func() time.Time, sample func() daemonActivity) {
	if now == nil {
		now = time.Now
	}
	ticker := time.NewTicker(poll)
	defer ticker.Stop()

	var idleSince time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			a := sample()
			if a.RootHeld && a.busy() {
				idleSince = time.Time{}
				continue
			}
			if idleSince.IsZero() {
				idleSince = now()
			}
			if idleExit(a, now().Sub(idleSince), after) {
				slog.Info(daemonIdleMessage, "after", after)
				cancel()
				return
			}
		}
	}
}
