//go:build unix

package owner

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/fuad-daoud/relevo/internal/db/wire"
	"github.com/fuad-daoud/relevo/internal/db/wire/client"
)

// poisonedPool is a pool whose every statement fails with the engine's short WAL
// read, the way a pool does after the log under it was truncated.
type poisonedPool struct{}

func (p poisonedPool) Connect(context.Context) (driver.Conn, error) { return p, nil }
func (p poisonedPool) Driver() driver.Driver                        { return nil }
func (p poisonedPool) Prepare(string) (driver.Stmt, error)          { return nil, errPoisoned }
func (p poisonedPool) Begin() (driver.Tx, error)                    { return nil, errPoisoned }
func (p poisonedPool) Close() error                                 { return nil }

var errPoisoned = errors.New("I/O error: short read on WAL frame at offset 32: expected 4096 bytes, got 0")

// TestShortReadWALFiresTheHealHookOnce pins the owner's half of the WAL heal:
// a pool poisoned by a WAL reset under it fails every statement with a short
// read, the client still gets that error, and the hook fires exactly once no
// matter how many statements fail. A plain failure never fires it: only the
// poison asks for a re-exec.
func TestShortReadWALFiresTheHealHookOnce(t *testing.T) {
	victim := sql.OpenDB(poisonedPool{})
	defer func() { _ = victim.Close() }()

	var fired atomic.Int64
	l, sock := shortListener(t)
	srv := New(victim, 3, 9, "01ORIGIN", nil)
	srv.OnShortReadWAL = func() { fired.Add(1) }
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { _ = srv.Close() })

	cli, err := sql.Open(client.DriverName, sock)
	if err != nil {
		t.Fatalf("client open: %v", err)
	}
	defer func() { _ = cli.Close() }()
	cli.SetMaxOpenConns(1)

	query := func() error {
		var n int
		return cli.QueryRow(`SELECT count(*) FROM t`).Scan(&n)
	}
	// The server answers before it fires the hook, so the client reading the
	// error says nothing yet about the hook: the first fire is waited for.
	if err := query(); !wire.IsShortReadWAL(err) {
		t.Fatalf("first query err = %v, want the short WAL read", err)
	}
	for deadline := time.Now().Add(readAllowance); fired.Load() == 0 && time.Now().Before(deadline); {
		time.Sleep(5 * time.Millisecond)
	}
	if got := fired.Load(); got != 1 {
		t.Fatalf("hook fired %d times after one failing statement, want 1", got)
	}
	if err := query(); !wire.IsShortReadWAL(err) {
		t.Fatalf("second query err = %v, want the short WAL read", err)
	}
	// A connection runs one request at a time and the next waits for the last
	// to return, so a third statement answering means the second's hook call,
	// if any, is over.
	if err := query(); !wire.IsShortReadWAL(err) {
		t.Fatalf("third query err = %v, want the short WAL read", err)
	}
	if got := fired.Load(); got != 1 {
		t.Fatalf("hook fired %d times after three failing statements, want 1", got)
	}
}

// TestPlainFailureNeverFiresTheHealHook pins the classifier: a statement that
// fails for any other reason leaves the hook alone, so only a poisoned pool
// asks for a re-exec. It fails if sendError fires the hook without checking
// the error.
func TestPlainFailureNeverFiresTheHealHook(t *testing.T) {
	path := filepath.Join(t.TempDir(), "o.db")
	healthy, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = healthy.Close() }()
	if _, err := healthy.Exec(`CREATE TABLE t (n INTEGER)`); err != nil {
		t.Fatalf("create: %v", err)
	}

	var fired atomic.Int64
	l, sock := shortListener(t)
	srv := New(healthy, 3, 9, "01ORIGIN", nil)
	srv.OnShortReadWAL = func() { fired.Add(1) }
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { _ = srv.Close() })

	cli, err := sql.Open(client.DriverName, sock)
	if err != nil {
		t.Fatalf("client open: %v", err)
	}
	defer func() { _ = cli.Close() }()

	var n int
	plainErr := cli.QueryRow(`SELECT n FROM missing`).Scan(&n)
	if plainErr == nil {
		t.Fatalf("plain failing query err = nil, want the missing-table error")
	}
	if wire.IsShortReadWAL(plainErr) {
		t.Fatalf("plain failing query err = %v, want an error that is not a short read", plainErr)
	}
	if got := fired.Load(); got != 0 {
		t.Fatalf("hook fired %d times after a plain failure, want 0", got)
	}
}
