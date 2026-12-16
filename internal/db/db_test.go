package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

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

			handles := openFreshPair(t, filepath.Join(t.TempDir(), "stores"))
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
			d, err := Open(path, Options{})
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

func TestTxRollsBackOnError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stores")

	d, err := Open(path, Options{})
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

	path := filepath.Join(t.TempDir(), "stores")
	d, err := Open(path, Options{})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })

	// The slot is held until the first BEGIN has been seen to fail busy.
	release := holdWriteSlot(t, SharedPath(path))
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

	path := filepath.Join(t.TempDir(), "stores")
	d, err := Open(path, Options{})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	holdWriteSlot(t, SharedPath(path))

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

// TestOpenWithShortBusyFailsFast pins that Options.Busy bounds a busy Tx, so a caller that must fail fast does not wait out the default window.
func TestOpenWithShortBusyFailsFast(t *testing.T) {
	restore := beginRetryFor
	beginRetryFor = 60 * time.Second
	t.Cleanup(func() { beginRetryFor = restore })

	path := filepath.Join(t.TempDir(), "stores")
	d, err := Open(path, Options{Busy: 20 * time.Millisecond})
	if err != nil {
		t.Fatalf("Open: %v", err)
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
		t.Errorf("second Tx took %s, want under 30s: Busy must bound the wait", elapsed)
	}

	close(release)
	if cerr := <-holderDone; cerr != nil {
		t.Fatalf("first Tx: %v", cerr)
	}
}

// TestRoundAccountRoundTrips pins the login a round drew from: it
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
	path := filepath.Join(t.TempDir(), "stores")
	d, err := Open(path, Options{Busy: 100 * time.Millisecond})
	if err != nil {
		t.Fatalf("Open: %v", err)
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
