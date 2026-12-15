//go:build unix

package db

import (
	"context"
	"database/sql/driver"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/db/wire/client"
)

// TestCancelledExecIsNotRetried pins that a call cancelled on the wire reports
// the caller's own context error, never driver.ErrBadConn: database/sql retries
// a pool call that saw ErrBadConn, and an INSERT that already ran would then be
// applied twice. A dedicated connection is used so the driver's own error
// reaches the test instead of being folded into that retry.
func TestCancelledExecIsNotRetried(t *testing.T) {
	path := filepath.Join(t.TempDir(), "relevo.db")
	d, err := OpenWith(path, Options{BusyTimeout: 2 * time.Minute})
	if err != nil {
		t.Fatalf("OpenWith: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	execOn(t, d, `CREATE TABLE t (n INTEGER)`)

	// Hold the write lock on a dedicated conn so the owner's INSERT blocks
	// in the engine for as long as the test wants.
	holder, err := d.sqlDB.Conn(context.Background())
	if err != nil {
		t.Fatalf("holder Conn: %v", err)
	}
	defer func() { _ = holder.Close() }()
	if _, err := holder.ExecContext(context.Background(), "BEGIN IMMEDIATE"); err != nil {
		t.Fatalf("holder BEGIN IMMEDIATE: %v", err)
	}

	sock := startOwner(t, d)
	d2 := dialDB(t, sock)
	baseline := ownerConns(t, sock)

	conn, err := d2.sqlDB.Conn(context.Background())
	if err != nil {
		t.Fatalf("Conn: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())

	execErr := make(chan error, 1)
	go func() {
		_, err := conn.ExecContext(ctx, `INSERT INTO t (n) VALUES (1)`)
		execErr <- err
	}()

	// Wait until the owner has pinned a connection for the request.
	pollUntil(t, func() bool {
		return d.sqlDB.Stats().InUse > 1
	}, "the owner never pinned a connection for the insert")

	cancel()

	err = <-execErr
	if err == nil {
		t.Fatal("the cancelled insert returned success")
	}
	if errors.Is(err, driver.ErrBadConn) {
		t.Errorf("cancelled insert error %v matches driver.ErrBadConn, so the statement would be retried", err)
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled insert error = %v, want context.Canceled", err)
	}

	// Release the write lock and close the dedicated conn.
	_, _ = holder.ExecContext(context.Background(), "ROLLBACK")
	_ = holder.Close()

	// Dropping the connection lets the owner finish and discard it, so the row
	// count below sees the statement's final effect.
	if err := conn.Close(); err != nil {
		t.Fatalf("conn close: %v", err)
	}
	waitOwnerConns(t, sock, baseline)

	var n int
	if err := d.sqlDB.QueryRow(`SELECT COUNT(*) FROM t`).Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	if n > 1 {
		t.Errorf("the cancelled insert left %d rows, want at most 1", n)
	}
}

// TestCancelInterruptsARunningStatement pins that a cancel stops the statement in
// the engine rather than only releasing the caller: the caller gets its context
// error at once, the handle serves the next query, and the owner's connection
// count falls back to what it was instead of holding a slot for the statement's
// length.
func TestCancelInterruptsARunningStatement(t *testing.T) {
	if os.Getenv("RELEVO_DBTEST_OWNER") != "" {
		t.Skip("owner mode dials the handle, which changes the live-connection count")
	}
	d := openTestDB(t)
	sock := startOwner(t, d)
	d2 := dialDB(t, sock)
	baseline := ownerConns(t, sock)

	const heavy = `WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x + 1 FROM c WHERE x < 200000000) SELECT count(*) FROM c`
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := d2.sqlDB.ExecContext(ctx, heavy)
		done <- err
	}()

	time.Sleep(150 * time.Millisecond)
	cancel()

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("err = %v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("the cancelled statement did not return to the client within 1 s")
	}

	var one int
	if err := d2.sqlDB.QueryRow(`SELECT 1`).Scan(&one); err != nil {
		t.Fatalf("query after cancel: %v", err)
	}
	if err := d2.Close(); err != nil {
		t.Fatalf("close dialled handle: %v", err)
	}
	waitOwnerConns(t, sock, baseline)
}

// TestCancelReturnsFromAStreamingQuery pins the row-streaming half of the cancel
// contract: once batches are flowing, a cancelled caller must still return within
// the grace. The query's first two rows are cheap and each is large enough to
// fill a batch, so the first batch arrives at once; every later row runs a
// correlated count that takes seconds. The reader is therefore waiting on the
// owner for the second batch when the context ends. Without the bounded await on
// a batch read it would block until the owner replied.
func TestCancelReturnsFromAStreamingQuery(t *testing.T) {
	if os.Getenv("RELEVO_DBTEST_OWNER") != "" {
		// The switch already dials every handle, and this test serves its own
		// direct handle; serving a dialled one is not the shape under test.
		t.Skip("owner mode dials the handle this test serves")
	}
	d := openTestDB(t)
	sock := startOwner(t, d)
	d2 := dialDB(t, sock)

	const heavy = `SELECT randomblob(1200000) FROM (SELECT 1 AS n UNION ALL SELECT 2)
UNION ALL
SELECT randomblob(1200000 + (SELECT count(*) FROM (WITH RECURSIVE d(y) AS (SELECT n UNION ALL SELECT y + 1 FROM d WHERE y < n + 2000000) SELECT y FROM d)))
FROM (SELECT 1 AS n UNION ALL SELECT 2)`
	ctx, cancel := context.WithCancel(context.Background())
	rows, err := d2.sqlDB.QueryContext(ctx, heavy)
	if err != nil {
		cancel()
		t.Fatalf("query: %v", err)
	}
	if !rows.Next() {
		cancel()
		t.Fatalf("first row: %v", rows.Err())
	}

	done := make(chan error, 1)
	go func() {
		for rows.Next() {
		}
		done <- rows.Err()
	}()
	time.Sleep(150 * time.Millisecond)
	cancel()

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("streaming cancel error = %v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("the cancelled stream did not return to the client within 1 s")
	}

	// The abandoned session is discarded, and the handle still serves.
	var one int
	if err := d2.sqlDB.QueryRow(`SELECT 1`).Scan(&one); err != nil {
		t.Fatalf("query after streaming cancel: %v", err)
	}
	if one != 1 {
		t.Errorf("query after streaming cancel = %d, want 1", one)
	}
}

// ownerConns reads the owner's live-connection count through a throwaway
// handshake. The count includes the probe itself, so two samples compare only
// when taken the same way.
func ownerConns(t *testing.T, sock string) int {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	info, err := client.Info(ctx, sock)
	if err != nil {
		t.Fatalf("client.Info: %v", err)
	}
	return info.Conns
}

// ownerConnsWait bounds waitOwnerConns: a discard finishes within the owner's
// own two-second cleanup timeouts, so a count still wrong after this is a
// failure to report, not a reason to poll until the binary's deadline.
const ownerConnsWait = 30 * time.Second

// waitOwnerConns blocks until the owner's live count falls back to want, so a
// caller can observe that a finished statement's connection was discarded.
func waitOwnerConns(t *testing.T, sock string, want int) {
	t.Helper()
	deadline := time.Now().Add(ownerConnsWait)
	for {
		n := ownerConns(t, sock)
		if n == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("owner live connections = %d after %s, want them back to %d", n, ownerConnsWait, want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
