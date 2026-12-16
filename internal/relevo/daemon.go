package relevo

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"time"

	"github.com/fuad-daoud/relevo/internal/housekeep"
	"github.com/fuad-daoud/relevo/internal/store"
)

// minInterval keeps a misconfigured interval from spinning the tick.
const minInterval = 500 * time.Millisecond

// ErrReexec reports that Run stopped because a new relevo binary is ready and
// the caller should exec into it. It is not a failure: the process keeps its
// pid and its children through the exec.
var ErrReexec = errors.New("relevo daemon: re-exec onto a new binary")

// Daemon ticks on its interval and advances every binding. It is the only
// reason relevo needs a background process: the inbound leg happens after the
// mastermind's turn has ended, when no model is running to notice.
type Daemon struct {
	rt       Runtime
	interval time.Duration

	// refresh re-reads candidates.json and policy.json when they have
	// changed and returns the Runtime the tick should use. Nil means rt is
	// used as given.
	refresh func(Runtime) Runtime

	// upgrade, when set, runs after every completed tick and only while ctx
	// is live. True means a new binary passed its preflight, and Run returns
	// ErrReexec so the caller can exec into it. Nil means the daemon never
	// re-execs.
	upgrade func(ctx context.Context) bool

	// releaseRetryAt is when a release fetch that failed may be tried again.
	// The zero time means "no failure to back off from".
	releaseRetryAt time.Time

	// ingestSeen is the store revision each binding was last mirrored at, so a
	// tick whose data did not change costs one digest instead of a mirror run.
	// It is process state on purpose: a restart mirrors everything once, and a
	// change the daemon never saw cannot hide behind a revision it wrote.
	ingestSeen map[string]string

	// tickPassed is the revision each done binding's last full pass ran at, so
	// a done binding that moved nothing and owes nothing costs one read on
	// later ticks. It is process state on the same terms as ingestSeen: the
	// first tick after a start reconciles every binding in full.
	tickPassed map[string]string

	// backoff remembers servers whose prefetch failed, so a dead server costs
	// one bounded dial per backoff window instead of one per binding per tick.
	backoff remoteBackoff

	// tickGen is the tick's generation: incremented once per Tick and threaded
	// through the per-binding prefetches, so one slow tick counts one failure
	// per server no matter how many bindings share it.
	tickGen uint64

	// remoteNames is this tick's live remote bindings per server: the ring a
	// failing server's one dial rotates over.
	remoteNames map[string][]string

	// lastDial is the binding that dialled each server last. No binding dials
	// after a failure in the same tick, so while a server is failing it names
	// the dial that failed, and the next turn goes to the binding after it.
	lastDial map[string]string

	// archived is the archived mirror's progress: the first tick's pass is
	// full, and every later tick lists only records archived since the pass
	// before. It is daemon state on purpose: a restart heals through a full
	// pass, and a failed record is retried, never dropped, until one
	// succeeds. A served runtime has no mirror database, so serve's one-tick
	// daemons never use it.
	archived ArchiveCursor
	// archiveBackend is the archived mirror's collaborator. Nil means the
	// live store and database; tests set it to count or fail backend calls.
	archiveBackend archiveBackend

	// tmpSweptAt is when this daemon last ran the tmp sweep; the zero time
	// means never, so a daemon's first tick sweeps. It is daemon state rather
	// than package state because the sweep paces one root: one timer shared
	// between daemons would let a sweep of one root postpone another root's
	// first sweep.
	tmpSweptAt time.Time
}

// NewDaemon returns a Daemon ticking at interval, floored at minInterval.
func NewDaemon(rt Runtime, interval time.Duration) *Daemon {
	if interval < minInterval {
		interval = minInterval
	}
	return &Daemon{
		rt:         rt,
		interval:   interval,
		tickPassed: make(map[string]string),
	}
}

// WithRefresh installs a per-tick refresh on the daemon. nil means the Runtime
// given to NewDaemon is used as-is. Returns d for chaining.
func (d *Daemon) WithRefresh(f func(Runtime) Runtime) *Daemon {
	d.refresh = f
	return d
}

// WithUpgrade installs a post-tick hook that decides whether to re-exec onto a
// new binary. nil means no re-exec. Returns d for chaining.
func (d *Daemon) WithUpgrade(f func(ctx context.Context) bool) *Daemon {
	d.upgrade = f
	return d
}

// TmpSweptAt and SetTmpSweptAt carry the sweep's pace across Daemons: serve
// builds a fresh Daemon per owner on every tick, so it keeps each owner's last
// sweep itself and hands it back to the next tick's Daemon.
func (d *Daemon) TmpSweptAt() time.Time { return d.tmpSweptAt }

func (d *Daemon) SetTmpSweptAt(t time.Time) { d.tmpSweptAt = t }

// Run ticks until ctx is cancelled. A failing tick is logged and retried on
// the next interval rather than killing the daemon, because a transient
// failure must not drop every binding on the floor.
func (d *Daemon) Run(ctx context.Context) error {
	ticker := time.NewTicker(d.interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.Canceled) {
				return nil
			}
			return ctx.Err()
		case <-ticker.C:
			// The tick runs under WithoutCancel, so a cancel mid-tick lets
			// that tick finish rather than tearing a reconcile in half. Run
			// then returns nil: it never starts another tick after
			// cancellation, and never lets the upgrade hook re-exec from
			// under a shutting-down daemon.
			tctx := context.WithoutCancel(ctx)
			if err := d.Tick(tctx); err != nil {
				slog.Error("relevo tick failed", "err", err)
			}
			if ctx.Err() != nil {
				return nil
			}
			if d.upgrade != nil && d.upgrade(ctx) {
				return ErrReexec
			}
		}
	}
}

// Tick reconciles every binding.
func (d *Daemon) Tick(ctx context.Context) error {
	if d.refresh != nil {
		d.rt = d.refresh(d.rt)
	}

	bindings, err := d.rt.Store.List()
	if err != nil {
		return fmt.Errorf("list bindings: %w", err)
	}

	// The daemon prunes dead mastermind records itself, once an hour. It runs
	// before the no-bindings early return: a machine whose sessions have all
	// ended is exactly the one left carrying stale records.
	d.safely("mastermind prune", func() { d.pruneMasterMinds() })
	// The availability and latency histories age out by SQL rather than in
	// memory: a row is deleted only by age.
	d.safely("history prune", func() { d.pruneHistory() })
	// A reader round's scratch worktree is throwaway: leftovers from a crash go
	// away here, before the no-bindings early return, because a machine whose
	// readers are all gone is exactly the one left carrying them.
	d.safely("scratch sweep", func() { sweepReaderScratch(ctx, d.rt, bindings) })
	// The tmp root's own leftovers go on the same list and the same side of
	// the early return: a machine with no bindings left is exactly the one
	// still carrying yesterday's round and check temp directories, and serve
	// runs this Tick per owner, so every owner's root is swept by its own
	// daemon.
	d.safely("tmp sweep", func() {
		if d.rt.TmpRoot == "" {
			return
		}
		housekeep.SweepTick(ctx, HousekeepDeps(d.rt), bindings, &d.tmpSweptAt, d.rt.Now())
	})
	// Every archived record the mirror has not seen is ingested: the first
	// tick's pass is full, and every later tick costs only the records
	// archived since the pass before. The live ingest below never sees
	// archived records. It stays before the no-bindings early return, so a
	// machine with only archived records still mirrors.
	d.mirrorArchived(ctx)
	// A running chain whose members have left the binding list still has to be
	// swept: a member's record can be gone while the chain row says running,
	// and then there is no binding left to reconcile it on.
	d.safely("chain sweep", func() { tickChains(ctx, d.rt) })
	// A check a workflow chain started is advanced here, next to the sweep: its
	// end feeds check_closed through the same driver, under the same lock.
	d.safely("chain check sweep", func() { tickChainChecks(ctx, d.rt) })
	// A served binding's own check is advanced here, beside that sweep, because
	// a check is not a round: it runs when a client asks, and outlives the round
	// it was asked in, so it cannot wait on a round's completion marker.
	d.safely("served check sweep", func() { tickServedChecks(ctx, d.rt) })

	if len(bindings) == 0 {
		return nil
	}

	gen := d.nextGen(bindings)
	for _, b := range bindings {
		if err := d.tickOne(ctx, b, gen); err != nil {
			slog.Error("reconcile failed", "binding", b.Name, "err", err)
		}
	}
	d.pruneTickPassed(bindings)

	// The chain's staged rounds are shipped here, outside every lock, once per
	// tick and after the binding loop: a tick above may have staged the next
	// round for a remote member.
	d.safely("chain pending send", func() {
		if err := chainSendPending(ctx, d.rt); err != nil {
			slog.Warn("chain pending send failed", "err", err)
		}
	})

	// A server chain is moved by the pull, outside every lock: it collects
	// every mirror chain's missing rounds and queues each chain's end delivery.
	d.safely("chain pull", func() {
		if err := chainPullServers(ctx, d.rt); err != nil {
			slog.Warn("chain pull failed", "err", err)
		}
	})

	fresh, err := d.rt.Store.List()
	if err != nil {
		slog.Warn("list bindings for the ingest", "err", err)
		return nil
	}

	// Abandoned harness sessions are deleted here, before ingest: the delete
	// runs outside the state lock, so a harness that would resume the session
	// on its own is stopped with the tick's own liveness read already in hand.
	d.safely("reap sessions", func() { reapAll(ctx, d.rt, fresh) })

	// Local oom-queued rounds are re-admitted here, because nothing else
	// admits a local queue.
	d.safely("admit oom-queued", func() { housekeep.AdmitOOMQueued(ctx, HousekeepDeps(d.rt), fresh) })

	// Each of Tick's non-binding phases runs through safely, so a panic in
	// one cannot take the whole daemon down: the next tick tries again.
	d.safely("ingest", func() { d.ingestLiveBindings(ctx, fresh) })

	d.safely("refresh", func() { d.refreshRelease(ctx) })

	return nil
}

// tickOne is the per-binding body of Tick's whole-store pass: one critical
// section that reads the binding fresh under the lock, reconciles it, and
// writes it back. Reconcile and everything it calls take the *store.Tx rather
// than locking themselves, so a CLI command running concurrently cannot land a
// write between the read and the save.
func (d *Daemon) tickOne(ctx context.Context, b store.Binding, gen uint64) (err error) {
	name := b.Name
	// A panic anywhere under this binding is contained here, so Tick logs
	// "reconcile failed" and goes on to the next binding. WithLock releases
	// both of its locks through defers, so unwinding through it is safe.
	defer func() {
		if r := recover(); r != nil {
			slog.Error("reconcile panicked", "binding", name, "panic", r, "stack", string(debug.Stack()))
			err = fmt.Errorf("reconcile %s panicked: %v", name, r)
		}
	}()

	// The fetch runs unlocked, before the critical section: a slow or dead
	// server must not hold the state lock against every writer.
	pre := d.prefetchRemote(ctx, b, gen)
	defer pre.release()

	// A done binding whose digest has not moved since the pass that last
	// reconciled it, and that owes the full path nothing, costs this tick one
	// read: see doneTickSkip. prefetchRemote already refused a done binding,
	// so no remote fetch is pending to settle at this point.
	rev, skip := d.doneTickSkip(b)
	if skip {
		return nil
	}

	err = d.rt.Store.WithLock(func(tx *store.Tx) error {
		loaded, err := tx.Load(name)
		if errors.Is(err, store.ErrNotFound) {
			// A `relevo unbind` landed between the caller's binding list and
			// here. That is normal use, not a failure worth logging.
			return nil
		}
		if err != nil {
			return err
		}

		// A binding written by a newer relevo is left to that relevo: this
		// binary's Save would erase every field it does not know. Format 1
		// is stored as 0, so any loaded Format above BindingFormat is a
		// newer file.
		if loaded.Format > store.BindingFormat {
			warnOnce(name, "newer-format",
				fmt.Sprintf("binding %s is format %d; this relevo knows %d; leaving it to a newer relevo",
					name, loaded.Format, store.BindingFormat),
				"binding", name, "format", loaded.Format, "known", store.BindingFormat)
			return nil
		}

		// Before Reconcile, seal every closed round whose files nothing can
		// still read. Errors are logged per binding and never fail the tick.
		//
		// A binding written before the out/ layout has its runner-output files
		// moved into out/ first, so the seal and every read below see one home.
		if moved, merr := d.rt.Store.MigrateOutLayout(name); merr != nil {
			warnOnce(name, "out-migrate", "out layout migration failed", "binding", name, "err", merr)
		} else if moved > 0 {
			slog.Info("out layout: migrated runner files into out/", "binding", name, "files", moved)
		}
		sealRounds(d.rt.Store, tx, loaded, d.rt.Policy.ArtifactMaxBytes())

		fresh := backfillMasterMindID(d.rt, loaded)

		next, err := reconcileWith(ctx, d.rt, tx, fresh, pre)
		if err != nil {
			return err
		}
		// Compared against what was on disk, not against fresh: a back-fill
		// is itself a change worth saving.
		changed, err := tx.SaveWithOverlay(next)
		if err != nil {
			return err
		}
		if !changed {
			return nil
		}
		// Announced only once the write above committed. This is the single
		// commit point for the daemon path, so a save that failed or was
		// skipped announces nothing and the next tick that commits the same
		// transition announces it exactly once.
		emitCommitted(ctx, d.rt, loaded, next)
		return nil
	})
	if err != nil {
		return err
	}
	d.noteTickPassed(b.Name, rev)
	if pre != nil && pre.Settle != nil {
		return settleCatchUp(ctx, d.rt, pre.Settle, true)
	}
	return nil
}
