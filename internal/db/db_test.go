package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestOpenCreatesAndMigrates(t *testing.T) {
	path := filepath.Join(t.TempDir(), "relevo.db")

	d, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })

	v, err := d.Version()
	if err != nil {
		t.Fatalf("Version: %v", err)
	}
	if want := embeddedVersion(t); v != want {
		t.Errorf("Version() = %d, want %d", v, want)
	}

	var mode string
	if err := d.sqlDB.QueryRow(`PRAGMA journal_mode`).Scan(&mode); err != nil {
		t.Fatalf("PRAGMA journal_mode: %v", err)
	}
	if mode != "wal" {
		t.Errorf("journal_mode = %q, want %q", mode, "wal")
	}
}

func TestOpenIsIdempotent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "relevo.db")

	d1, err := Open(path)
	if err != nil {
		t.Fatalf("Open (1st): %v", err)
	}
	_ = d1.Close()

	d2, err := Open(path)
	if err != nil {
		t.Fatalf("Open (2nd): %v", err)
	}
	t.Cleanup(func() { _ = d2.Close() })

	v, err := d2.Version()
	if err != nil {
		t.Fatalf("Version: %v", err)
	}
	if want := embeddedVersion(t); v != want {
		t.Errorf("Version() = %d, want %d", v, want)
	}

	var count int
	if err := d2.sqlDB.QueryRow(`SELECT COUNT(*) FROM schema_version`).Scan(&count); err != nil {
		t.Fatalf("count schema_version: %v", err)
	}
	if want := embeddedVersion(t); count != want {
		t.Errorf("schema_version has %d rows, want %d", count, want)
	}
}

// TestOpenCurrentSchemaWhileAnotherProcessWrites pins that Open on a database
// whose schema is already current takes no write lock: it must return
// quickly even while another connection holds BEGIN IMMEDIATE.
func TestOpenCurrentSchemaWhileAnotherProcessWrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "relevo.db")

	d, err := Open(path)
	if err != nil {
		t.Fatalf("Open (1st): %v", err)
	}
	_ = d.Close()

	oldTimeout := busyTimeoutMS
	busyTimeoutMS = 200
	t.Cleanup(func() { busyTimeoutMS = oldTimeout })

	writer, err := OpenRaw(path)
	if err != nil {
		t.Fatalf("OpenRaw writer: %v", err)
	}
	t.Cleanup(func() { _ = writer.Close() })

	ctx := context.Background()
	conn, err := writer.Conn(ctx)
	if err != nil {
		t.Fatalf("writer.Conn: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		t.Fatalf("BEGIN IMMEDIATE: %v", err)
	}
	t.Cleanup(func() { _, _ = conn.ExecContext(ctx, "ROLLBACK") })

	d2, err := Open(path)
	if err != nil {
		t.Fatalf("Open (2nd) while another connection holds the write lock: %v", err)
	}
	defer func() { _ = d2.Close() }()
	if d2.Newer() {
		t.Error("Newer() = true, want false")
	}
}

// TestOpenLeavesANewerSchemaAlone pins that a newer schema is not migrated.
func TestOpenLeavesANewerSchemaAlone(t *testing.T) {
	path := filepath.Join(t.TempDir(), "relevo.db")
	before := seedNewerSchema(t, path)

	d, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })

	if !d.Newer() {
		t.Fatal("Newer() = false, want true for a schema above this relevo's migrations")
	}
	have, know := d.SchemaVersions()
	if want := embeddedVersion(t); have != 99 || know != want {
		t.Errorf("SchemaVersions() = (%d, %d), want (99, %d)", have, know, want)
	}

	var after int
	if err := d.sqlDB.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table'`).Scan(&after); err != nil {
		t.Fatalf("count tables: %v", err)
	}
	if after != before {
		t.Errorf("table count = %d, want %d: a newer schema must not be migrated", after, before)
	}
}

func TestCheckMigrateRefusesANewerSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "relevo.db")
	seedNewerSchema(t, path)

	d, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })

	if err := d.CheckMigrate(); err == nil {
		t.Fatal("CheckMigrate() = nil, want an error on a newer schema")
	} else if !errors.Is(err, ErrNewerSchema) {
		t.Errorf("CheckMigrate() error = %v, want errors.Is(..., ErrNewerSchema)", err)
	}

	fresh, err := Open(filepath.Join(t.TempDir(), "fresh.db"))
	if err != nil {
		t.Fatalf("Open fresh: %v", err)
	}
	t.Cleanup(func() { _ = fresh.Close() })
	if err := fresh.CheckMigrate(); err != nil {
		t.Errorf("CheckMigrate() on a fresh schema = %v, want nil", err)
	}
}

// TestConcurrentOpenAppliesEachMigrationOnce pins the migration guard: the
// in-transaction re-check is what makes one row per migration hold.
func TestConcurrentOpenAppliesEachMigrationOnce(t *testing.T) {
	// A file seeded from the template arrives migrated, so the guard this pins
	// would never run: every Open here migrates for real.
	swapFreshTemplate(t, "")
	for i := 0; i < 20; i++ {
		path := filepath.Join(t.TempDir(), "relevo.db")

		var wg sync.WaitGroup
		errs := make([]error, 2)
		for j := range errs {
			wg.Add(1)
			go func(j int) {
				defer wg.Done()
				d, err := Open(path)
				if err != nil {
					errs[j] = err
					return
				}
				_ = d.Close()
			}(j)
		}
		wg.Wait()

		for j, err := range errs {
			if err != nil {
				t.Fatalf("iteration %d: Open %d: %v", i, j, err)
			}
		}

		sqlDB, err := OpenRaw(path)
		if err != nil {
			t.Fatalf("iteration %d: OpenRaw: %v", i, err)
		}
		rows, err := sqlDB.Query(`SELECT version FROM schema_version`)
		if err != nil {
			_ = sqlDB.Close()
			t.Fatalf("iteration %d: query schema_version: %v", i, err)
		}
		versions := map[int]int{}
		for rows.Next() {
			var v int
			if err := rows.Scan(&v); err != nil {
				_ = rows.Close()
				_ = sqlDB.Close()
				t.Fatalf("iteration %d: scan version: %v", i, err)
			}
			versions[v]++
		}
		_ = rows.Close()
		_ = sqlDB.Close()

		if want := embeddedVersion(t); len(versions) != want {
			t.Fatalf("iteration %d: schema_version rows = %v, want one row per migration (%d)", i, versions, want)
		}
		for v := 1; v <= embeddedVersion(t); v++ {
			if versions[v] != 1 {
				t.Fatalf("iteration %d: version %d appears %d times, want exactly one", i, v, versions[v])
			}
		}
	}
}

// TestHandlesOnOneFreshPathWriteTogether opens a fresh path twice in one
// process, as two stores of one root do, and writes through both at once. Neither open may fail while the other creates the
// file, and every row of both must be there afterwards.
func TestHandlesOnOneFreshPathWriteTogether(t *testing.T) {
	sem := make(chan struct{}, 4)
	for i := 0; i < 30; i++ {
		i := i
		t.Run(fmt.Sprintf("iter-%d", i), func(t *testing.T) {
			t.Parallel()
			sem <- struct{}{}
			defer func() { <-sem }()

			handles := openFreshPair(t, filepath.Join(t.TempDir(), "relevo.db"))
			if _, err := handles[0].sqlDB.Exec(`CREATE TABLE pair_probe (n INTEGER)`); err != nil {
				t.Fatalf("iteration %d: create pair_probe: %v", i, err)
			}
			writeThroughBoth(t, i, handles)
			assertProbeIntact(t, i, handles[0])
			for _, d := range handles {
				if err := d.Close(); err != nil {
					t.Fatalf("iteration %d: close: %v", i, err)
				}
			}
		})
	}
}

// pairProbePerHandle is the rows each concurrent writer inserts, so
// pairProbeRows is what both together must leave behind.
const (
	pairProbePerHandle = 25
	pairProbeRows      = 2 * pairProbePerHandle
)

// openFreshPair opens path twice at once, from a start gate so both enter Open
// together.
func openFreshPair(t *testing.T, path string) []*DB {
	t.Helper()
	handles := make([]*DB, 2)
	errs := make([]error, 2)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for j := range handles {
		wg.Add(1)
		go func(j int) {
			defer wg.Done()
			<-start
			d, err := Open(path)
			if err != nil {
				errs[j] = err
				return
			}
			handles[j] = d
		}(j)
	}
	close(start)
	wg.Wait()
	for j, err := range errs {
		if err != nil {
			t.Fatalf("direct open %d: %v", j, err)
		}
	}
	return handles
}

// writeThroughBoth writes pairProbePerHandle rows through each handle at once,
// so the two pools contend on the one engine database.
func writeThroughBoth(t *testing.T, iteration int, handles []*DB) {
	t.Helper()
	var writers sync.WaitGroup
	for j, d := range handles {
		writers.Add(1)
		go func(j int, d *DB) {
			defer writers.Done()
			for n := 0; n < pairProbePerHandle; n++ {
				err := d.Tx(func(tx *Tx) error {
					_, err := tx.exec(`INSERT INTO pair_probe (n) VALUES (?)`, j*pairProbePerHandle+n)
					return err
				})
				if err != nil {
					t.Errorf("iteration %d: insert through handle %d: %v", iteration, j, err)
					return
				}
			}
		}(j, d)
	}
	writers.Wait()
}

// assertProbeIntact pins the post-condition: every row is present and the file
// passes integrity_check.
func assertProbeIntact(t *testing.T, iteration int, d *DB) {
	t.Helper()
	var rows int
	if err := d.sqlDB.QueryRow(`SELECT COUNT(*) FROM pair_probe`).Scan(&rows); err != nil {
		t.Fatalf("iteration %d: count rows: %v", iteration, err)
	}
	if rows != pairProbeRows {
		t.Errorf("iteration %d: pair_probe has %d rows, want %d", iteration, rows, pairProbeRows)
	}
	var integrity string
	if err := d.sqlDB.QueryRow(`PRAGMA integrity_check`).Scan(&integrity); err != nil {
		t.Fatalf("iteration %d: integrity_check: %v", iteration, err)
	}
	if integrity != "ok" {
		t.Errorf("iteration %d: integrity_check = %q, want ok", iteration, integrity)
	}
}

// TestTxRefusesANewerSchema pins that a newer schema is not written by a Tx.
func TestTxRefusesANewerSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "relevo.db")
	seedNewerSchema(t, path)

	d, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })

	err = d.Tx(func(tx *Tx) error { return nil })
	if !errors.Is(err, ErrNewerSchema) {
		t.Fatalf("Tx on a newer schema = %v, want errors.Is(..., ErrNewerSchema)", err)
	}
}

// TestTxRefusesASchemaThatMovedOn pins the same for a file another process
// migrated after this handle opened it: each process opens the files itself, so a
// verb of a newer relevo does that under a daemon that still runs the old one.
func TestTxRefusesASchemaThatMovedOn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "relevo.db")
	d := directOpen(t, path, Options{})
	if err := d.KVPut("before", []byte(`1`)); err != nil {
		t.Fatalf("KVPut: %v", err)
	}
	raw, err := OpenRaw(path)
	if err != nil {
		t.Fatalf("OpenRaw: %v", err)
	}
	t.Cleanup(func() { _ = raw.Close() })
	if _, err := raw.Exec(`INSERT INTO schema_version (version, applied_at) VALUES (9999, '')`); err != nil {
		t.Fatalf("migrate as a newer relevo: %v", err)
	}

	ran := false
	err = d.Tx(func(tx *Tx) error {
		ran = true
		return tx.KVPut("after", []byte(`1`))
	})
	if !errors.Is(err, ErrNewerSchema) || !strings.Contains(err.Error(), "9999") {
		t.Errorf("Tx after the file moved on = %v, want ErrNewerSchema naming version 9999", err)
	}
	if ran {
		t.Error("fn ran on a schema this binary does not know")
	}
	if _, ok, err := d.KVGet("after"); err != nil || ok {
		t.Errorf("the refused write reads back %v, %v, want it absent", ok, err)
	}
	if _, ok, err := d.KVGet("before"); err != nil || !ok {
		t.Errorf("a read after the file moved on = %v, %v, want it answered", ok, err)
	}
	requirePooledConnBegins(t, d)
	requireTurnFree(t, path)
}

// TestTxReportsASchemaItCannotRead pins that a version that cannot be read is not
// taken for one this binary knows.
func TestTxReportsASchemaItCannotRead(t *testing.T) {
	d := directOpenTestDB(t)
	if _, err := d.sqlDB.Exec(`DROP TABLE schema_version`); err != nil {
		t.Fatalf("drop schema_version: %v", err)
	}
	if err := d.KVPut("k", []byte(`1`)); err == nil || !strings.Contains(err.Error(), "schema version") {
		t.Errorf("write with no schema version = %v, want it refused", err)
	}
	requirePooledConnBegins(t, d)
}

func TestTxRollsBackOnError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "relevo.db")

	d, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })

	origin := "https://example.test/repo.git"
	wantErr := errFake

	err = d.Tx(func(tx *Tx) error {
		if _, err := tx.UpsertRepo(Repo{OriginURL: &origin}); err != nil {
			t.Fatalf("UpsertRepo inside Tx: %v", err)
		}
		return wantErr
	})
	if !errors.Is(err, wantErr) {
		t.Fatalf("Tx returned %v, want %v", err, wantErr)
	}

	var count int
	if err := d.sqlDB.QueryRow(`SELECT COUNT(*) FROM repo`).Scan(&count); err != nil {
		t.Fatalf("count repo: %v", err)
	}
	if count != 0 {
		t.Errorf("repo has %d rows after rollback, want 0", count)
	}
}

// holdWriteSlot opens a transaction on path the way a program that does not
// queue would, the sqlite3 shell for one. release ends it.
func holdWriteSlot(t *testing.T, path string) (release func()) {
	t.Helper()
	raw, err := OpenRaw(path)
	if err != nil {
		t.Fatalf("OpenRaw: %v", err)
	}
	t.Cleanup(func() { _ = raw.Close() })
	conn, err := raw.Conn(context.Background())
	if err != nil {
		t.Fatalf("Conn: %v", err)
	}
	if err := realBegin(context.Background(), conn); err != nil {
		t.Fatalf("BEGIN IMMEDIATE: %v", err)
	}
	var once sync.Once
	release = func() {
		once.Do(func() {
			if err := rollback(context.Background(), conn); err != nil {
				t.Errorf("end the held transaction: %v", err)
			}
			_ = conn.Close()
		})
	}
	t.Cleanup(release)
	return release
}

// TestTxRetriesABusyBegin pins that a busy BEGIN IMMEDIATE is retried, and fn
// still runs exactly once.
func TestTxRetriesABusyBegin(t *testing.T) {
	oldTimeout, oldRetry := busyTimeoutMS, beginRetryFor
	busyTimeoutMS, beginRetryFor = 20, 3*time.Second
	t.Cleanup(func() { busyTimeoutMS, beginRetryFor = oldTimeout, oldRetry })

	path := filepath.Join(t.TempDir(), "relevo.db")
	d, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })

	// The slot is held until the first BEGIN has been seen to fail busy.
	release := holdWriteSlot(t, path)
	var busyOnce sync.Once
	sawBusy := false
	setBeginHook(t, func(ctx context.Context, conn *sql.Conn) error {
		err := realBegin(ctx, conn)
		if err != nil {
			busyOnce.Do(func() { sawBusy = true; release() })
		}
		return err
	})

	runs := 0
	err = d.Tx(func(*Tx) error {
		runs++
		return nil
	})
	if err != nil {
		t.Fatalf("Tx = %v, want nil (it must retry past the held slot)", err)
	}
	if !sawBusy {
		t.Error("no BEGIN failed busy, so nothing was retried")
	}
	if runs != 1 {
		t.Errorf("fn ran %d times, want exactly 1", runs)
	}
}

// TestTxGivesUpOnABusyBeginAfterTheDeadline pins the beginRetryFor bound.
func TestTxGivesUpOnABusyBeginAfterTheDeadline(t *testing.T) {
	oldTimeout, oldRetry := busyTimeoutMS, beginRetryFor
	busyTimeoutMS, beginRetryFor = 20, 200*time.Millisecond
	t.Cleanup(func() { busyTimeoutMS, beginRetryFor = oldTimeout, oldRetry })

	path := filepath.Join(t.TempDir(), "relevo.db")
	d, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	holdWriteSlot(t, path)

	ran := false
	err = d.Tx(func(*Tx) error {
		ran = true
		return nil
	})
	if !errors.Is(err, ErrBusy) {
		t.Fatalf("Tx = %v, want errors.Is(..., ErrBusy)", err)
	}
	if !strings.Contains(err.Error(), "db: tx begin") {
		t.Errorf("Tx error = %q, want it to contain %q", err, "db: tx begin")
	}
	if ran {
		t.Error("fn ran, but its BEGIN never succeeded")
	}
}

// TestOpenWithShortBusyFailsFast pins that OpenWith's BeginRetry bounds a busy
// Tx, so a caller that must fail fast does not wait out the default window.
func TestOpenWithShortBusyFailsFast(t *testing.T) {
	restore := beginRetryFor
	beginRetryFor = 60 * time.Second
	t.Cleanup(func() { beginRetryFor = restore })

	path := filepath.Join(t.TempDir(), "relevo.db")
	d, err := OpenWith(path, Options{BusyTimeout: 20 * time.Millisecond, BeginRetry: time.Millisecond})
	if err != nil {
		t.Fatalf("OpenWith: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })

	holding := make(chan struct{})
	release := make(chan struct{})
	holderDone := make(chan error, 1)
	go func() {
		holderDone <- d.Tx(func(tx *Tx) error {
			close(holding)
			<-release
			return nil
		})
	}()
	<-holding

	start := time.Now()
	err = d.Tx(func(tx *Tx) error { return nil })
	elapsed := time.Since(start)
	if !errors.Is(err, ErrBusy) {
		t.Fatalf("second Tx = %v, want errors.Is(..., ErrBusy)", err)
	}
	if elapsed >= 30*time.Second {
		t.Errorf("second Tx took %s, want under 30s: BeginRetry must bound the wait", elapsed)
	}

	close(release)
	if cerr := <-holderDone; cerr != nil {
		t.Fatalf("first Tx: %v", cerr)
	}
}

// recordCreateMode replaces the createFile seam with one that records the mode
// the file is created with, before the post-hoc chmod can mask it. The returned
// func reports the last recorded mode. The test that calls it must not call
// t.Parallel, or a sibling could create a file through the same seam.
func recordCreateMode(t *testing.T) func() os.FileMode {
	t.Helper()
	orig := createFile
	var mode os.FileMode
	createFile = func(path string) error {
		if err := orig(path); err != nil {
			return err
		}
		info, err := os.Stat(path)
		if err != nil {
			return err
		}
		mode = info.Mode().Perm()
		return nil
	}
	t.Cleanup(func() { createFile = orig })
	return func() os.FileMode { return mode }
}

// TestOpenCreatesPrivateFiles pins the creation window: the database is created
// owner-only before sqlite sees it, so it and the -wal and -shm siblings sqlite
// derives from its mode are never world-readable, even for the instant before
// the post-hoc chmod. The creation mode is read through the seam because that
// chmod runs immediately after.
func TestOpenCreatesPrivateFiles(t *testing.T) {
	// A seeded file arrives by copy, so the creation this pins would not run.
	swapFreshTemplate(t, "")
	path := filepath.Join(t.TempDir(), "relevo.db")
	recorded := recordCreateMode(t)

	d, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })

	if got := recorded(); got != 0o600 {
		t.Errorf("database created with mode %o, want 600", got)
	}
	for _, p := range []string{path, path + "-wal", path + "-shm"} {
		info, err := os.Stat(p)
		if errors.Is(err, os.ErrNotExist) {
			// A file that is not there has no mode.
			continue
		}
		if err != nil {
			t.Fatalf("stat %s: %v", filepath.Base(p), err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Errorf("%s mode = %o, want 600", filepath.Base(p), perm)
		}
	}
	if _, err := os.Stat(path + "-wal"); err != nil {
		t.Errorf("the -wal sibling is absent: %v", err)
	}
}

// TestOpenPathWithHashOrQuestionUsesThatFile pins that a path containing a `#`
// or a `?` is escaped inside the `file:` DSN, so Open and OpenReadOnly touch that
// exact file and never the truncated prefix a bare path would resolve to.
func TestOpenPathWithHashOrQuestionUsesThatFile(t *testing.T) {
	cases := []struct{ name, rel string }{
		{"hash", "a#b/relevo.db"},
		{"question", "a?b/relevo.db"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, filepath.FromSlash(tc.rel))
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatalf("mkdir parent: %v", err)
			}
			truncated := filepath.Join(dir, "a")

			d, err := Open(path)
			if err != nil {
				t.Fatalf("Open(%s): %v", path, err)
			}
			t.Cleanup(func() { _ = d.Close() })

			if _, err := os.Stat(truncated); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("truncated prefix %s exists after Open, want absent (stat err = %v)", truncated, err)
			}

			ro, err := OpenReadOnly(path)
			if err != nil {
				t.Fatalf("OpenReadOnly(%s): %v", path, err)
			}
			t.Cleanup(func() { _ = ro.Close() })

			have, know := ro.SchemaVersions()
			if have != know || have <= 0 {
				t.Errorf("OpenReadOnly SchemaVersions() = (%d, %d), want have == know > 0", have, know)
			}
			if _, err := os.Stat(truncated); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("truncated prefix %s exists after OpenReadOnly, want absent (stat err = %v)", truncated, err)
			}
		})
	}
}

// TestRoundAccountRoundTrips pins schema v17: the login a round drew from
// survives the write and read, and a round recorded with no account reads nil.
func TestRoundAccountRoundTrips(t *testing.T) {
	d := openTestDB(t)
	now := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	bindingID, err := d.UpsertBinding(newTestBinding("webshop", now))
	if err != nil {
		t.Fatalf("UpsertBinding: %v", err)
	}
	acct := "cp2"
	if _, err := d.UpsertRound(Round{BindingID: bindingID, Number: 1, StartedAt: now, Outcome: OutcomeOpen, Account: &acct}); err != nil {
		t.Fatalf("UpsertRound: %v", err)
	}
	if _, err := d.UpsertRound(Round{BindingID: bindingID, Number: 2, StartedAt: now, Outcome: OutcomeOpen}); err != nil {
		t.Fatalf("UpsertRound 2: %v", err)
	}

	rounds, err := d.Rounds(bindingID)
	if err != nil {
		t.Fatalf("Rounds: %v", err)
	}
	if len(rounds) != 2 {
		t.Fatalf("rounds = %d, want 2", len(rounds))
	}
	if rounds[0].Account == nil || *rounds[0].Account != "cp2" {
		t.Fatalf("round 1 account = %v, want cp2", rounds[0].Account)
	}
	if rounds[1].Account != nil {
		t.Errorf("round 2 account = %q, want nil", *rounds[1].Account)
	}

	// The history read path carries the same fact: Query selects round.account
	// and a round with none leaves its RoundRow field nil.
	rows, err := d.Query(Filter{})
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	for _, r := range rows {
		switch r.Number {
		case 1:
			if r.Account == nil || *r.Account != "cp2" {
				t.Errorf("RoundRow 1 account = %v, want cp2", r.Account)
			}
		case 2:
			if r.Account != nil {
				t.Errorf("RoundRow 2 account = %q, want nil", *r.Account)
			}
		}
	}
}

// The shape of the shared-read precondition: how many readers share one *DB,
// how many reads each runs, and how much of one record's log is on the path.
const (
	concurrentReaders    = 8
	concurrentReadIters  = 200
	concurrentReadEvents = 3
)

// concurrentRead is the single-threaded truth every concurrent reader must keep
// returning: the seeded record, its whole log, and the seeded kv document.
type concurrentRead struct {
	owner, name, key string
	recordID         string
	recordJSON       string
	kv               string
	events           int
}

// TestConcurrentReadsShareOneDB pins the precondition that lets a report build
// its rows concurrently: reads on one *DB are safe. The read path goes straight
// to the pool with no *Tx and no dedicated *sql.Conn, so eight goroutines reading
// the same record, log and kv row never contend for the write lock.
//
// The short begin window below is the pin, not a speed-up. A read path that
// reached BEGIN IMMEDIATE would serialise eight readers on the write lock and
// fail the test rather than quietly waiting out the contention it created.
func TestConcurrentReadsShareOneDB(t *testing.T) {
	path := filepath.Join(t.TempDir(), "relevo.db")
	d, err := OpenWith(path, Options{BusyTimeout: 100 * time.Millisecond, BeginRetry: time.Millisecond})
	if err != nil {
		t.Fatalf("OpenWith: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })

	want := seedConcurrentRead(t, d)

	var wg sync.WaitGroup
	errs := make([]error, concurrentReaders)
	for j := range errs {
		wg.Add(1)
		go func(j int) {
			defer wg.Done()
			errs[j] = readRepeatedly(d, want)
		}(j)
	}
	wg.Wait()

	for j, err := range errs {
		if err != nil {
			t.Fatalf("reader %d: %v", j, err)
		}
	}
	// A read path that handed out a Tx or held a dedicated connection would
	// leave one checked out once every reader is done.
	if inUse := d.sqlDB.Stats().InUse; inUse != 0 {
		t.Errorf("connections in use after %d readers finished = %d, want 0", concurrentReaders, inUse)
	}
}

// seedConcurrentRead writes the one record, log and kv document every reader
// re-reads, then pins the single-threaded truth it will be checked against.
func seedConcurrentRead(t *testing.T, d *DB) concurrentRead {
	t.Helper()
	want := concurrentRead{
		owner: "owner", name: "reader", key: "read.probe",
		recordJSON: `{"name":"reader"}`, kv: `{"n":7}`,
		events: concurrentReadEvents,
	}
	id, err := d.RecordPut(Record{
		Owner: want.owner, Name: want.name, State: "ACTIVE", Round: 1, JSON: want.recordJSON,
	})
	if err != nil {
		t.Fatalf("RecordPut: %v", err)
	}
	want.recordID = id
	for seq := 1; seq <= concurrentReadEvents; seq++ {
		e := RecordEvent{
			Seq: seq, TS: time.Now(), Round: 1,
			Direction: "to_mastermind", Kind: "report",
			JSON: fmt.Sprintf(`{"seq":%d}`, seq),
		}
		if err := d.EventAppend(id, e); err != nil {
			t.Fatalf("EventAppend #%d: %v", seq, err)
		}
	}
	if err := d.KVPut(want.key, []byte(want.kv)); err != nil {
		t.Fatalf("KVPut: %v", err)
	}
	if err := checkConcurrentRead(d, want); err != nil {
		t.Fatalf("single-threaded baseline: %v", err)
	}
	return want
}

// readRepeatedly runs one reader's whole share of the reads.
func readRepeatedly(d *DB, want concurrentRead) error {
	for i := range concurrentReadIters {
		if err := checkConcurrentRead(d, want); err != nil {
			return fmt.Errorf("iteration %d: %w", i, err)
		}
	}
	return nil
}

// checkConcurrentRead is one reader's single pass: RecordGet, EventsOf and
// KVGet, each held to exactly what the setup wrote. It is the same check the
// single-threaded baseline runs, so a value that drifts fails either way.
func checkConcurrentRead(d *DB, want concurrentRead) error {
	r, ok, err := d.RecordGet(want.owner, want.name)
	if err != nil {
		return fmt.Errorf("RecordGet: %w", err)
	}
	if !ok || r.ID != want.recordID || r.JSON != want.recordJSON {
		return fmt.Errorf("RecordGet = (id %q, found %v, json %q), want the seeded row", r.ID, ok, r.JSON)
	}
	events, err := d.EventsOf(want.recordID, 0)
	if err != nil {
		return fmt.Errorf("EventsOf: %w", err)
	}
	if len(events) != want.events {
		return fmt.Errorf("EventsOf returned %d events, want %d", len(events), want.events)
	}
	value, ok, err := d.KVGet(want.key)
	if err != nil {
		return fmt.Errorf("KVGet: %w", err)
	}
	if !ok || string(value) != want.kv {
		return fmt.Errorf("KVGet = (%q, found %v), want the seeded document", value, ok)
	}
	return nil
}
