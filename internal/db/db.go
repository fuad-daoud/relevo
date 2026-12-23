package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/fuad-daoud/relevo/internal/entry"
)

func formatTime(t time.Time) string { return entry.FormatTime(t) }

func parseTime(s string) (time.Time, error) {
	return entry.ParseTime(s)
}

// busyTimeoutMS is the busy_timeout pragma every connection opens with, in
// milliseconds; a var so a test can shrink it.
var busyTimeoutMS = 5000

// beginRetryFor bounds how long Tx keeps retrying a busy BEGIN IMMEDIATE.
var beginRetryFor = 30 * time.Second

// DB is a connection to one of relevo's two databases; construct one with Open,
// which returns the shared one holding the private one.
//
// A method answers from the file its table is in: the kv rows, the secrets, the
// session answers and the latency samples are in the private one, and everything
// else is in the shared one. A transaction is of one file, so a write to the
// private one starts at Private.
type DB struct {
	sqlDB *sql.DB

	// beginRetry bounds how long Tx waits for its turn and then retries a busy
	// BEGIN IMMEDIATE.
	beginRetry time.Duration

	// machine is the installation id this handle scopes its records to. Empty
	// means the id is unknown -- tests, and the peek runtime -- and every scoped
	// query then matches only rows that name no machine.
	machine string

	// path is the file this handle opened, empty once it is closed.
	path string
	// tracked is the name this handle is counted under, taken at open: the file
	// may be gone by Close, and a symlink in its path can then not be resolved.
	tracked string
	// lockPath is the file this handle's writes queue on; empty on a handle that
	// never writes the file itself.
	lockPath string

	// liveBinding is the statement of LiveBinding.
	liveBinding keptStmt

	// private is the private database beside a shared one, and nil on the private
	// one itself.
	private *DB
	// sharedOnly is a handle that SharedOnly made.
	sharedOnly bool
	// signer signs the entries this handle adds to the machine's list. It is nil on a
	// handle that adds none.
	signer *signer
	// closed is Options.Closed until it ran.
	closed func()
	// added is rung after every commit through this handle that added an entry.
	added *bell
}

// Private is the private database beside this one, and the handle itself when it
// is the private one already.
func (d *DB) Private() *DB {
	if d.private != nil || d.sharedOnly {
		return d.private
	}
	return d
}

// Machine is the installation id this handle scopes its own writes to, or ""
// when it is unknown, where scoped reads match only rows that name none. A
// reader that tells this machine's rows from another's asks here, so the one
// place that knows stays the only place with the answer.
func (d *DB) Machine() string { return d.machine }

// Dir is the stores folder this handle is open on, so a caller that needs it
// does not rebuild a path that could disagree with it.
func (d *DB) Dir() string {
	if d.path == "" {
		return ""
	}
	return filepath.Dir(d.path)
}

// closeObserver sees every handle on the shared database that is about to be closed.
var closeObserver func(*DB)

// SetCloseObserver installs fn to see each handle on the shared database before it is closed. It is for a test
// binary that checks what its tests wrote, and must be set before the tests run.
func SetCloseObserver(fn func(*DB)) { closeObserver = fn }

// Close closes the handle's pools. SQLite folds the
// write-ahead log into the file when the last connection on it closes; asking
// for that here would wait out every reader another process has. A second Close
// is a no-op.
func (d *DB) Close() error {
	if d.sharedOnly {
		return nil
	}
	if closeObserver != nil && d.private != nil && d.path != "" {
		closeObserver(d)
	}
	var privateErr error
	if d.private != nil {
		privateErr = d.private.Close()
	}
	d.path = ""
	closeErr := d.sqlDB.Close()
	if d.tracked != "" {
		untrackHandle(d.tracked)
		d.tracked = ""
	}
	if d.closed != nil {
		d.closed()
		d.closed = nil
	}
	if closeErr != nil {
		closeErr = fmt.Errorf("db: close: %w", closeErr)
	}
	return errors.Join(closeErr, privateErr)
}

// errCode returns the sqlite result code an error carries, which the driver
// reports in its extended form: a caller after the primary one masks the low
// byte.
func errCode(err error) (code int, ok bool) {
	var c interface{ Code() int }
	if !errors.As(err, &c) {
		return 0, false
	}
	return c.Code(), true
}

// mapBusy turns a driver's SQLITE_BUSY into ErrBusy, and marks a refused write
// as ErrNotWritable. It matches any error carrying the code.
func mapBusy(err error) error {
	if err == nil {
		return nil
	}
	if code, ok := errCode(err); ok && code&0xff == sqliteBusy {
		return ErrBusy
	}
	if strings.Contains(err.Error(), "database is locked") {
		return ErrBusy
	}
	return NotWritable(err)
}

// queryer is the slice of *sql.DB and *sql.Conn that readers need, so one
// query function backs both *DB and *Tx reads.
type queryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}
