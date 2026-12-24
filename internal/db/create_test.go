package db

import (
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// emptyFile is a handle on a database file that has no schema yet.
func emptyFile(t *testing.T) *DB {
	t.Helper()
	path := filepath.Join(t.TempDir(), "empty.db")
	if err := ensurePrivateFile(path); err != nil {
		t.Fatalf("ensurePrivateFile: %v", err)
	}
	raw, err := OpenRaw(path)
	if err != nil {
		t.Fatalf("OpenRaw: %v", err)
	}
	d := &DB{sqlDB: raw, path: path, lockPath: writeLockPath(path), beginRetry: time.Second}
	t.Cleanup(func() { _ = d.Close() })
	if err := d.firstPing(); err != nil {
		t.Fatalf("firstPing: %v", err)
	}
	return d
}

// requireNothingMade fails when d's file has a table or a format.
func requireNothingMade(t *testing.T, d *DB) {
	t.Helper()
	if tables := queryStrings(t, d, `SELECT name FROM sqlite_master`); len(tables) != 0 {
		t.Errorf("the file holds %v, want nothing", tables)
	}
	if have, err := formatOf(t.Context(), d.sqlDB); err != nil || have != 0 {
		t.Errorf("format = %d, %v, want none", have, err)
	}
}

// TestCreateIsWholeOrNothing pins that a schema that fails part way leaves the
// file as it was: the next open then makes it, instead of meeting half of it.
func TestCreateIsWholeOrNothing(t *testing.T) {
	d := emptyFile(t)
	err := d.create(`CREATE TABLE probe (body BLOB);
		PRAGMA max_page_count = 1; INSERT INTO probe (body) VALUES (zeroblob(1000000));`, Options{})
	requireFullAlone(t, err)
	if !strings.Contains(err.Error(), "schema") {
		t.Errorf("error = %v, want it to name the schema", err)
	}
	requireNothingMade(t, d)
	requirePooledConnBegins(t, d)
	requireTurnFree(t, d.path)
}

func TestCreateOnABusyFileLeavesTheConnectionUsable(t *testing.T) {
	d := emptyFile(t)
	d.beginRetry = 100 * time.Millisecond
	setBeginHook(t, busyInsideATransaction)
	if err := d.create(`CREATE TABLE probe (body BLOB)`, Options{}); err == nil {
		t.Fatal("create = nil, though no BEGIN succeeded")
	}
	setBeginHook(t, nil)
	requireNothingMade(t, d)
	requirePooledConnBegins(t, d)
}

// TestWhoeverCreatesSecondWritesNothing lines several handles up on one file
// that each already saw empty, which is where two first opens meet. The schema
// has no IF NOT EXISTS, so a second run of it would be an error.
func TestWhoeverCreatesSecondWritesNothing(t *testing.T) {
	first := emptyFile(t)
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			if err := first.create(`CREATE TABLE probe (body BLOB); INSERT INTO probe VALUES ('once')`, Options{}); err != nil {
				t.Errorf("create: %v", err)
			}
		})
	}
	wg.Wait()
	if rows := queryStrings(t, first, `SELECT body FROM probe`); len(rows) != 1 {
		t.Errorf("the schema ran %d times, want once", len(rows))
	}
}

// TestCreateRefusesAFormatItDoesNotKnow pins the second look create takes: a
// newer relevo can have made the file while this process waited for its turn.
func TestCreateRefusesAFormatItDoesNotKnow(t *testing.T) {
	d := emptyFile(t)
	setFormat(t, d.path, Format+1)
	if err := d.create(sharedSchema, Options{}); err == nil || !strings.Contains(err.Error(), "format") {
		t.Errorf("create on a newer file = %v, want it refused", err)
	}
	if tables := queryStrings(t, d, `SELECT name FROM sqlite_master`); len(tables) != 0 {
		t.Errorf("the newer file was given %v", tables)
	}
}
