package relevo

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/mastermind"
	"github.com/fuad-daoud/relevo/internal/remote"
	"github.com/fuad-daoud/relevo/internal/remote/client"
	"github.com/fuad-daoud/relevo/internal/store"
)

// TestAnIdleTickWritesNothing covers a machine whose bindings have nothing to
// do: the daemon ticks all day, and a row each tick writes costs the disk for
// nothing. The first ticks may record what they see first, so the test warms up
// before it counts.
func TestAnIdleTickWritesNothing(t *testing.T) {
	t.Parallel()

	w := newIdleWorld(t)
	for _, name := range []string{"done", "resting", "archived", "given"} {
		w.seedLocal(t, name)
	}
	w.tick(t)
	w.tick(t)
	w.tick(t)
	w.writes.reset(t)
	for i := 0; i < 20; i++ {
		w.tick(t)
	}
	if rows := w.writes.rows(t); len(rows) != 0 {
		t.Errorf("20 idle ticks changed %d rows, want 0: %v", len(rows), rows)
	}
}

func TestAnIdleRemoteBindingWritesNothing(t *testing.T) {
	t.Parallel()

	t.Run("volatile clocks", func(t *testing.T) {
		w := newIdleWorld(t)
		var polls int
		w.fr.beforeCall = func(string) {
			polls++
			at := baseTime.Add(time.Duration(polls) * time.Second)
			w.fr.getBindingResp.RoundStartedAt = at
			w.fr.getBindingResp.StalledSince = at
		}
		w.tick(t)
		w.tick(t)
		w.writes.reset(t)
		for i := 0; i < 20; i++ {
			w.tick(t)
		}
		if rows := w.writes.rows(t); len(rows) != 0 {
			t.Errorf("20 idle ticks against moving clocks changed %d rows, want 0: %v",
				len(rows), rows)
		}
	})

	// A lone blip on the link is noise, not an outage: the binding keeps its
	// status and writes nothing. Consecutive failures confirm the outage and
	// flip every served binding at once, and the flip is what is written rather
	// than the noise around it.
	t.Run("flaky link", func(t *testing.T) {
		w := newIdleWorld(t)
		w.d.backoff.now = func() time.Time { return w.now }
		w.tick(t)
		w.tick(t)
		w.writes.reset(t)
		// One failed read, then the server answers again: still idle,
		// unstamped, nothing written.
		blips := 0
		w.fr.beforeCall = func(call string) {
			if blips > 0 && strings.HasPrefix(call, "GetBinding:") {
				blips--
				w.fr.getBindingErr = client.ErrUnreachable
			} else {
				w.fr.getBindingErr = nil
			}
		}
		blips = 1
		w.tick(t)
		got, err := w.d.rt.Store.Load("api")
		if err != nil {
			t.Fatalf("load after one blip: %v", err)
		}
		if got.Builder.RemoteStatus != string(remote.RoundIdle) || !got.RemoteUnreachableSince.IsZero() {
			t.Fatalf("status %q since %v after one blip, want idle and no outage",
				got.Builder.RemoteStatus, got.RemoteUnreachableSince)
		}
		if rows := w.writes.rows(t); len(rows) != 0 {
			t.Errorf("one blip changed %d rows, want 0: %v", len(rows), rows)
		}

		// Consecutive refused failures spanning one prefetch bound confirm
		// the outage: the binding flips and stamps the episode start.
		w.fr.beforeCall = nil
		w.fr.getBindingErr = client.ErrUnreachable
		w.now = w.now.Add(4 * time.Second)
		w.tick(t)
		w.tick(t)
		got, err = w.d.rt.Store.Load("api")
		if err != nil {
			t.Fatalf("load during the outage: %v", err)
		}
		if got.Builder.RemoteStatus != "unreachable" || got.RemoteUnreachableSince.IsZero() {
			t.Fatalf("status %q since %v during the outage, want it read back here",
				got.Builder.RemoteStatus, got.RemoteUnreachableSince)
		}

		// The server answers again: idle, no stamp, and the idle ticks after
		// that write nothing more.
		w.fr.getBindingErr = nil
		w.now = w.now.Add(2 * serverBackoff)
		w.tick(t)
		got, err = w.d.rt.Store.Load("api")
		if err != nil {
			t.Fatalf("load after the outage: %v", err)
		}
		if got.Builder.RemoteStatus != string(remote.RoundIdle) || !got.RemoteUnreachableSince.IsZero() {
			t.Fatalf("status %q since %v after the outage, want idle and no outage",
				got.Builder.RemoteStatus, got.RemoteUnreachableSince)
		}
		w.writes.reset(t)
		for i := 0; i < 5; i++ {
			w.tick(t)
		}
		if rows := w.writes.rows(t); len(rows) != 0 {
			t.Errorf("5 idle ticks changed %d rows, want 0: %v", len(rows), rows)
		}
	})
}

// idleWorld is a machine with two remote bindings whose server has no round
// running, and a count of every row any file of its database changes.
type idleWorld struct {
	mdb    *db.DB
	writes *writeCounter
	fr     *fakeRemote
	now    time.Time
	d      *Daemon
}

func newIdleWorld(t *testing.T) *idleWorld {
	t.Helper()
	rt := newRuntime(t)
	st := rt.Store
	mdb, err := st.DB()
	if err != nil {
		t.Fatalf("store db: %v", err)
	}
	first := remoteBinding("zen")
	second := remoteBinding("zen")
	second.Name = "web"
	for _, b := range []store.Binding{first, second} {
		if err := st.Save(b); err != nil {
			t.Fatalf("save binding: %v", err)
		}
	}
	w := &idleWorld{now: baseTime, mdb: mdb}
	w.fr = &fakeRemote{getBindingResp: remote.BindingView{
		State: string(store.StateActive), Round: 1, RoundState: remote.RoundIdle,
	}}
	// Every handle is the machine's own file, so no write goes past the counter.
	rt.DB, rt.History, rt.Gates, rt.Remote = mdb, mdb, mdb.LocalOrSelf(), w.fr
	minds := &mastermind.DBRegistry{KV: db.TxKV{DB: mdb.LocalOrSelf()}, Now: func() time.Time { return w.now }}
	if _, err := minds.Create(mastermind.Record{ID: testMasterMindID, Name: testMasterMindName, HarnessKind: "claude", SessionID: "sess", CWD: "/repo"}); err != nil {
		t.Fatalf("create the mastermind: %v", err)
	}
	rt.MasterMinds = minds
	rt.Now = func() time.Time { return w.now }
	w.d = NewDaemon(rt, time.Second)
	w.writes = newWriteCounter(t, st.DBPath())
	return w
}

// seedLocal adds one local binding with a closed, delivered round, in the state
// its name says.
func (w *idleWorld) seedLocal(t *testing.T, name string) {
	t.Helper()
	st := w.d.rt.Store
	b := store.Binding{
		Name: name, CWD: t.TempDir(), Round: 1, State: store.StateActive,
		MasterMind: store.Endpoint{Kind: "claude", SessionID: "sess"},
		Builder:    store.Endpoint{Kind: "agy", Mode: store.ModeHeadless},
	}
	if name == "done" {
		b.State = store.StateDone
	}
	if err := st.Save(b); err != nil {
		t.Fatalf("save %s: %v", name, err)
	}
	for _, e := range []store.LogEntry{
		{Round: 1, TS: baseTime, Direction: store.DirToBuilder, Kind: store.KindPrompt, Confirmed: true},
		{Round: 1, TS: baseTime, Direction: store.DirToMasterMind, Kind: store.KindReport, Confirmed: true},
	} {
		if err := st.AppendLog(name, e); err != nil {
			t.Fatalf("log of %s: %v", name, err)
		}
	}
	switch name {
	case "archived":
		if _, err := st.Archive(name); err != nil {
			t.Fatalf("archive %s: %v", name, err)
		}
	case "given":
		giveAway(t, w.mdb, name, db.LeftHandover)
	}
}

func (w *idleWorld) tick(t *testing.T) {
	t.Helper()
	if err := w.d.Tick(context.Background()); err != nil {
		t.Fatalf("Tick: %v", err)
	}
	w.now = w.now.Add(time.Second)
}

// writeCounter records every row changed in every table of both files of one
// database, through triggers, so it sees each connection's writes and a row
// rewritten with the values it already had.
type writeCounter struct{ files []*sql.DB }

func newWriteCounter(t *testing.T, path string) *writeCounter {
	t.Helper()
	c := &writeCounter{}
	for _, file := range []string{path, db.SplitPath(path)} {
		raw, err := db.OpenRaw(file)
		if err != nil {
			t.Fatalf("db.OpenRaw(%s): %v", file, err)
		}
		t.Cleanup(func() { _ = raw.Close() })
		tables := queryStrings(t, raw, `SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%'`)
		if len(tables) == 0 {
			t.Fatalf("%s has no table to watch", file)
		}
		stmts := []string{`CREATE TABLE test_change (change TEXT NOT NULL)`}
		for _, table := range tables {
			for _, op := range []string{"INSERT", "UPDATE", "DELETE"} {
				stmts = append(stmts, fmt.Sprintf(
					`CREATE TRIGGER test_change_%[1]s_%[2]s AFTER %[2]s ON "%[1]s" BEGIN INSERT INTO test_change VALUES ('%[2]s %[1]s'); END`,
					table, op))
			}
		}
		for _, stmt := range stmts {
			if _, err := raw.Exec(stmt); err != nil {
				t.Fatalf("%s: %v", stmt, err)
			}
		}
		c.files = append(c.files, raw)
	}
	return c
}

// reset forgets what was recorded, and fails when nothing was: the warm-up and
// the seeding write, so an empty record there is a counter that sees nothing.
func (c *writeCounter) reset(t *testing.T) {
	t.Helper()
	if len(c.rows(t)) == 0 {
		t.Fatal("the counter saw no write before the idle ticks")
	}
	for _, raw := range c.files {
		if _, err := raw.Exec(`DELETE FROM test_change`); err != nil {
			t.Fatalf("reset the write counter: %v", err)
		}
	}
}

func (c *writeCounter) rows(t *testing.T) []string {
	t.Helper()
	var out []string
	for _, raw := range c.files {
		out = append(out, queryStrings(t, raw, `SELECT change FROM test_change ORDER BY rowid`)...)
	}
	return out
}

func queryStrings(t *testing.T, raw *sql.DB, query string) []string {
	t.Helper()
	rows, err := raw.Query(query)
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			t.Fatalf("%s: scan: %v", query, err)
		}
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return out
}
