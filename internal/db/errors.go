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

// ErrNewerFormat reports a database a newer relevo made or changed. It is left
// untouched, so an older relevo cannot downgrade it.
var ErrNewerFormat = errors.New("the database is from a newer relevo; upgrade this one")

// ErrConvertFirst reports a state root that holds the database of an older
// relevo and no stores yet. Starting empty beside it would look like every
// binding and setting is gone.
var ErrConvertFirst = errors.New("this data is from an older relevo and must be converted first")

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

// IsTransient reports whether err is a transient database failure that a caller
// may retry: SQLite busy (ErrBusy or code 5) or SQLite I/O error (code 10).
// Permanent failures (not found, constraint, schema mismatch, corrupt, misuse)
// and non-SQLite errors are not transient.
func IsTransient(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrNotFound) || errors.Is(err, ErrNewerFormat) {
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
