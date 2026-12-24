package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/chain"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/db/dbtest"
	"github.com/fuad-daoud/relevo/internal/store"
)

func TestIdleExit(t *testing.T) {
	for _, c := range []struct {
		name    string
		a       daemonActivity
		idleFor time.Duration
		after   time.Duration
		want    bool
	}{
		{"open round", daemonActivity{Open: true, RootHeld: true}, time.Hour, time.Minute, false},
		{"report not delivered", daemonActivity{Owed: true, RootHeld: true}, time.Hour, time.Minute, false},
		{"running builder", daemonActivity{Running: true, RootHeld: true}, time.Hour, time.Minute, false},
		{"queued round", daemonActivity{Queued: true, RootHeld: true}, time.Hour, time.Minute, false},
		{"another machine", daemonActivity{Machines: true, RootHeld: true}, time.Hour, time.Minute, false},
		{"all idle under the period", daemonActivity{RootHeld: true}, 30 * time.Second, time.Minute, false},
		{"all idle past the period", daemonActivity{RootHeld: true}, 2 * time.Minute, time.Minute, true},
		{"root gone while busy", daemonActivity{Running: true, Queued: true}, 0, time.Minute, true},
		{"after zero never exits", daemonActivity{RootHeld: true}, time.Hour, 0, false},
		{"no activity past the period", daemonActivity{RootHeld: true}, time.Hour, time.Minute, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := idleExit(c.a, c.idleFor, c.after); got != c.want {
				t.Errorf("idleExit(%+v, %s, %s) = %v, want %v", c.a, c.idleFor, c.after, got, c.want)
			}
		})
	}
}

// TestDaemonActivityFromStore pins the sampler against a real store: a headless
// builder with a pid and a running gate count as work, a QueuedAt or a remote
// RemoteQueue counts as a queued round, and a root whose database will not open
// reports busy rather than idle.
func TestDaemonActivityFromStore(t *testing.T) {
	newStore := func(t *testing.T) (string, *store.Store) {
		t.Helper()
		root := t.TempDir()
		return root, store.New(root)
	}

	t.Run("headless builder with a pid", func(t *testing.T) {
		root, s := newStore(t)
		if err := s.Save(store.Binding{
			Name: "builder", CWD: filepath.Join(root, "w"), Round: 1, State: store.StateActive,
			Builder: store.Endpoint{Mode: store.ModeHeadless, PID: 4242},
		}); err != nil {
			t.Fatalf("Save: %v", err)
		}
		a := daemonActivityNow(root, nil, s)
		if !a.RootHeld || !a.Running || a.Queued {
			t.Errorf("activity = %+v, want running with the root present", a)
		}
	})

	t.Run("queued binding", func(t *testing.T) {
		root, s := newStore(t)
		if err := s.Save(store.Binding{
			Name: "queued", CWD: filepath.Join(root, "w"), Round: 1, State: store.StateActive,
			QueuedAt: time.Now(),
		}); err != nil {
			t.Fatalf("Save: %v", err)
		}
		a := daemonActivityNow(root, nil, s)
		if !a.Queued || a.Running {
			t.Errorf("activity = %+v, want queued and not running", a)
		}
	})

	t.Run("remote queued binding", func(t *testing.T) {
		root, s := newStore(t)
		if err := s.Save(store.Binding{
			Name: "remote", CWD: filepath.Join(root, "w"), Round: 1, State: store.StateActive,
			Builder: store.Endpoint{
				Mode:        store.ModeRemote,
				Server:      "relevo.example.test",
				RemoteQueue: &store.QueueFacts{Position: 1},
			},
		}); err != nil {
			t.Fatalf("Save: %v", err)
		}
		a := daemonActivityNow(root, nil, s)
		if !a.Queued || a.Running {
			t.Errorf("activity = %+v, want queued and not running", a)
		}
	})

	t.Run("running gate", func(t *testing.T) {
		root, s := newStore(t)
		if err := s.Save(store.Binding{
			Name: "gating", CWD: filepath.Join(root, "w"), Round: 1, State: store.StateActive,
			GateRun: &store.GateRun{PID: 7, Round: 1},
		}); err != nil {
			t.Fatalf("Save: %v", err)
		}
		a := daemonActivityNow(root, nil, s)
		if !a.Running || a.Queued {
			t.Errorf("activity = %+v, want running and not queued", a)
		}
	})

	// log gives the binding its current round's prompt and, when reported, the
	// report nobody has read.
	log := func(t *testing.T, s *store.Store, name string, reported bool, at time.Time) {
		t.Helper()
		entries := []store.LogEntry{{TS: at, Round: 1, Direction: store.DirToBuilder, Kind: store.KindPrompt, Confirmed: true}}
		if reported {
			entries = append(entries, store.LogEntry{TS: at, Round: 1, Direction: store.DirToMasterMind, Kind: store.KindReport})
		}
		for _, e := range entries {
			if err := s.AppendLog(name, e); err != nil {
				t.Fatalf("AppendLog: %v", err)
			}
		}
	}
	for _, tc := range []struct {
		name       string
		state      store.State
		reported   bool
		at         time.Time
		open, owed bool
	}{
		{"remote round in progress", store.StateActive, false, time.Now(), true, false},
		{"remote round waiting for a person", store.StateNeedsYou, false, time.Now(), false, false},
		{"report just queued", store.StateActive, true, time.Now(), false, true},
		{"report nobody took for days", store.StateActive, true, time.Now().Add(-2 * owedFor), false, false},
		{"finished binding", store.StateDone, false, time.Now(), false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, s := newStore(t)
			if err := s.Save(store.Binding{
				Name: "remote", CWD: filepath.Join(root, "w"), Round: 1, State: tc.state,
				Builder: store.Endpoint{Mode: store.ModeRemote, Server: "relevo.example.test"},
			}); err != nil {
				t.Fatalf("Save: %v", err)
			}
			log(t, s, "remote", tc.reported, tc.at)
			a := daemonActivityNow(root, nil, s)
			if a.Open != tc.open || a.Owed != tc.owed || a.Running || a.Queued {
				t.Errorf("activity = %+v, want open %v and owed %v", a, tc.open, tc.owed)
			}
		})
	}

	for status, open := range map[chain.Status]bool{chain.StatusRunning: true, chain.StatusDone: false} {
		t.Run("chain "+string(status), func(t *testing.T) {
			root, s := newStore(t)
			if err := s.WithLock(func(tx *store.Tx) error {
				return tx.ChainPut(db.ChainRow{ID: "ch_1", Name: "c", Status: string(status), Phase: "build", Step: "building", Plan: 1, Plans: 1})
			}); err != nil {
				t.Fatalf("ChainPut: %v", err)
			}
			if a := daemonActivityNow(root, nil, s); a.Open != open {
				t.Errorf("activity = %+v, want open %v", a, open)
			}
		})
	}

	t.Run("unreadable database", func(t *testing.T) {
		root := t.TempDir()
		// A directory where the database file belongs makes the store read
		// fail; the sampler must report busy rather than idle.
		if err := os.MkdirAll(db.SharedPath(db.StoresDir(root)), 0o755); err != nil {
			t.Fatalf("mkdir shared.db: %v", err)
		}
		a := daemonActivityNow(root, nil, store.New(root))
		if !a.RootHeld || !a.Running {
			t.Errorf("activity = %+v, want busy with the root present", a)
		}
	})

	t.Run("held lock", func(t *testing.T) {
		root, s := newStore(t)
		lock, err := s.AcquireDaemonLock()
		if err != nil {
			t.Fatalf("acquire: %v", err)
		}
		defer func() { _ = lock.Close() }()
		a := daemonActivityNow(root, lock, s)
		if !a.RootHeld {
			t.Errorf("activity = %+v, want the root held", a)
		}
	})

	t.Run("root re-created under the daemon", func(t *testing.T) {
		root, s := newStore(t)
		lock, err := s.AcquireDaemonLock()
		if err != nil {
			t.Fatalf("acquire: %v", err)
		}
		defer func() { _ = lock.Close() }()
		if err := os.RemoveAll(root); err != nil {
			t.Fatalf("remove root: %v", err)
		}
		// An empty database is what a re-created root holds: every read of it
		// fails, which alone would read as busy.
		if err := os.MkdirAll(db.StoresDir(root), 0o700); err != nil {
			t.Fatalf("re-create root: %v", err)
		}
		if err := os.WriteFile(db.SharedPath(db.StoresDir(root)), nil, 0o600); err != nil {
			t.Fatalf("write empty database: %v", err)
		}
		a := daemonActivityNow(root, lock, store.New(root))
		if a.RootHeld {
			t.Errorf("activity = %+v, want the root reported no longer held", a)
		}
		if !idleExit(a, 0, time.Minute) {
			t.Error("a daemon whose root was re-created under it would not exit")
		}
	})

	t.Run("missing root", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "gone")
		a := daemonActivityNow(root, nil, store.New(root))
		if a.RootHeld {
			t.Errorf("activity = %+v, want the root reported gone", a)
		}
	})
}

// TestWatchDaemonIdleCancelsWhenIdlePastThePeriod pins the watcher's exit: an
// injected clock advances a second per read, so the second idle sample passes
// the period and the watcher cancels the context and returns.
func TestWatchDaemonIdleCancelsWhenIdlePastThePeriod(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var samples int32
	sample := func() daemonActivity {
		atomic.AddInt32(&samples, 1)
		return daemonActivity{RootHeld: true}
	}
	var clock int64
	now := func() time.Time {
		return time.Unix(0, atomic.AddInt64(&clock, int64(time.Second)))
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		watchDaemonIdle(ctx, cancel, 2*time.Second, time.Millisecond, now, sample)
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("watcher did not exit while idle past the period")
	}
	if ctx.Err() == nil {
		t.Fatal("watcher returned without cancelling the context")
	}
	if got := atomic.LoadInt32(&samples); got < 2 {
		t.Errorf("watcher sampled %d times, want at least 2", got)
	}
}

// TestWatchDaemonIdleStaysWhileBusyAndReturnsOnCancel pins the other half: a
// busy sample never cancels, and a cancelled context ends the watcher. The
// scripted sample blocks between ticks, so the assertions are race-free.
func TestWatchDaemonIdleStaysWhileBusyAndReturnsOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	calls := make(chan struct{}, 64)
	sample := func() daemonActivity {
		calls <- struct{}{}
		return daemonActivity{RootHeld: true, Running: true}
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		watchDaemonIdle(ctx, cancel, time.Millisecond, time.Millisecond, time.Now, sample)
	}()

	for i := 0; i < 3; i++ {
		select {
		case <-calls:
		case <-time.After(5 * time.Second):
			t.Fatal("watcher stopped sampling while busy")
		}
	}
	if ctx.Err() != nil {
		t.Fatal("watcher cancelled while a builder was running")
	}

	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("watcher did not return after cancel")
	}
}

// TestIdleDaemonExitsWithNoConnections runs the real sampler over a real store
// with nothing to do: no client holds the daemon up, and it leaves once the idle
// period is over.
func TestIdleDaemonExitsWithNoConnections(t *testing.T) {
	root := t.TempDir()
	st := store.New(root)
	if _, err := st.DB(); err != nil {
		t.Fatalf("store db: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	var left atomic.Bool
	watchDaemonIdle(ctx, func() { left.Store(true) }, 20*time.Millisecond, time.Millisecond, time.Now,
		func() daemonActivity { return daemonActivityNow(root, nil, st) })
	if !left.Load() {
		t.Fatal("a daemon with nothing to do did not leave")
	}
}

// TestALeavingDaemonHandsOverWorkThatJustArrived covers the moment between the
// last sample and the free lock: a verb that stored work then saw a daemon and
// started none.
func TestALeavingDaemonHandsOverWorkThatJustArrived(t *testing.T) {
	starts := countStarts(t)
	root := t.TempDir()
	st := store.New(root)
	if _, err := st.DB(); err != nil {
		t.Fatalf("store db: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	relieveIdleDaemon(root)
	if got := starts(); len(got) != 0 {
		t.Fatalf("started %v with nothing to do", got)
	}
	if err := st.Save(store.Binding{
		Name: "late", CWD: filepath.Join(root, "w"), Round: 1, State: store.StateActive, QueuedAt: time.Now(),
	}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	relieveIdleDaemon(root)
	if got := starts(); len(got) != 1 || got[0] != root {
		t.Errorf("starts = %v, want one for %s", got, root)
	}

	daemonStarter = func(string) error { return errors.New("no room for a daemon") }
	relieveIdleDaemon(root) // the next verb starts one, so this only warns

	gone := filepath.Join(t.TempDir(), "gone")
	relieveIdleDaemon(gone)
	if _, err := os.Stat(gone); !os.IsNotExist(err) {
		t.Errorf("a removed state root came back: %v", err)
	}
	if got := starts(); len(got) != 1 {
		t.Errorf("starts = %v, want none for a removed root", got)
	}
}

// TestAnUnreadableSampleIsBusy pins that a daemon that cannot tell what it has
// to do stays.
func TestAnUnreadableSampleIsBusy(t *testing.T) {
	for table, column := range map[string]string{"chain": "status", "event": "direction"} {
		t.Run(table, func(t *testing.T) {
			root := t.TempDir()
			st := store.New(root)
			t.Cleanup(func() { _ = st.Close() })
			if err := st.Save(store.Binding{Name: "b", CWD: filepath.Join(root, "w"), Round: 1, State: store.StateActive}); err != nil {
				t.Fatalf("Save: %v", err)
			}
			if a := daemonActivityNow(root, nil, st); a.busy() {
				t.Fatalf("activity before = %+v, want idle", a)
			}
			if _, err := dbtest.RawOpen(t, db.SharedPath(db.StoresDir(root))).Exec("ALTER TABLE " + table + " RENAME COLUMN " + column + " TO gone"); err != nil {
				t.Fatalf("rename a column of %s: %v", table, err)
			}
			if a := daemonActivityNow(root, nil, st); !a.Running {
				t.Errorf("activity = %+v, want a failed read to count as busy", a)
			}
		})
	}
}
