package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// RefuseToWaitAtBegin makes every BEGIN IMMEDIATE of this process ask for the
// write lock once instead of waiting for it, and returns the first one that found
// it taken. A child process runs under it to see whether the write queue left
// SQLite anything to wait for.
func RefuseToWaitAtBegin() (firstBusy func() error) {
	var first error
	beginHook = func(ctx context.Context, conn *sql.Conn) error {
		if _, err := conn.ExecContext(ctx, "PRAGMA busy_timeout = 0"); err != nil {
			return err
		}
		_, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE")
		if first == nil && errors.Is(mapBusy(err), ErrBusy) {
			first = err
		}
		if _, perr := conn.ExecContext(ctx, fmt.Sprintf("PRAGMA busy_timeout = %d", busyTimeoutMS)); err == nil {
			err = perr
		}
		return err
	}
	return func() error { return first }
}

// CanSign reports whether the handle holds this machine's key.
func (d *DB) CanSign() bool { return d.signer != nil }
