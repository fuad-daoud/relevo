package db

import (
	"errors"
	"fmt"
	"io/fs"
	"syscall"
)

var ErrOpen = errors.New("open failed")

var ErrBusy = errors.New("busy")

var ErrNotFound = errors.New("not found")

// ErrInvalid reports a value that failed validation; writers wrap it with the
// offending field or key name.
var ErrInvalid = errors.New("invalid")

// ErrNewerSchema reports a database whose schema is newer than this relevo's
// embedded migrations. Open leaves such a database untouched.
var ErrNewerSchema = errors.New("schema is newer than this relevo")

// ErrNotWritable reports a database this process may not write: a read-only
// file system, or a directory or file whose permissions refuse it, which is what
// a harness's sandbox looks like from inside. The caller can do nothing about it
// from where it runs.
var ErrNotWritable = errors.New("the database is not writable from here")

// sqliteReadOnly is the primary code of every refused write, the one for a
// directory that takes no new file among them. A file moved away from under an
// open handle reports it too, and that one is no permission.
const (
	sqliteReadOnly        = 8
	sqliteReadOnlyDBMoved = 1032
)

// NotWritable wraps a permission failure in ErrNotWritable and returns any other
// error as it came. A caller that prepares the directory before it opens the
// database maps its own failures through this, so a place that cannot be written
// is named the same whichever step finds out.
func NotWritable(err error) error {
	if err == nil || errors.Is(err, ErrNotWritable) || !refusedWrite(err) {
		return err
	}
	return fmt.Errorf("%w: %w", ErrNotWritable, err)
}

func refusedWrite(err error) bool {
	if errors.Is(err, fs.ErrPermission) || errors.Is(err, syscall.EROFS) {
		return true
	}
	code, ok := errCode(err)
	if !ok || code == sqliteReadOnlyDBMoved {
		return false
	}
	return code&0xff == sqliteReadOnly
}

// ErrContended reports that a bounded step could not get what it needed because
// the database was busy -- the write slot was held, or a connection the step was
// waiting on was not free -- and gave up at the end of its bound.
//
// It is a retryable refusal rather than a defect: what holds the step is another
// writer that ends on its own, so the answer is to run the command again. It
// names the file and the step in the message that wraps it, which is what a
// reader needs to tell this apart from a build that cannot do the job at all.
var ErrContended = errors.New("the database is busy; nothing was written, so retry")

// ErrPreflightRefused reports that an enable's preflight checks found a
// precondition this database does not meet. It is a refusal rather than a
// failure: nothing went wrong, the database is simply not ready to have its rows
// leave this machine, and every message the refusal carries names the fix.
//
// The sentinel is what lets a caller tell the two apart without reading prose. A
// refusal is answered by doing something -- running a named pass, re-running
// with a named flag -- while an internal failure is answered by reporting a
// defect, and pointing a refusal at a bug report sends the reader to neither.
var ErrPreflightRefused = errors.New("enable preflight refused")

// IsTransient reports whether err is a transient database failure that a caller
// may retry: SQLite busy (ErrBusy or code 5) or SQLite I/O error (code 10).
// Permanent failures (not found, constraint, schema mismatch, corrupt, misuse)
// and non-SQLite errors are not transient.
func IsTransient(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrNotFound) || errors.Is(err, ErrNewerSchema) {
		return false
	}
	if errors.Is(err, ErrBusy) {
		return true
	}
	if code, ok := errCode(err); ok {
		primary := code & 0xff
		return primary == sqliteBusy || primary == sqliteIOErr
	}
	return false
}
