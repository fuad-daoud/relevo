package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math/rand"
	"strings"
	"time"
)

// Tx is a locked view of the database inside one BEGIN IMMEDIATE transaction;
// the *DB forms wrap one Tx each.
type Tx struct {
	conn *sql.Conn
	ctx  context.Context
	// origin is the opening DB's installation id; a Tx always scopes and
	// stamps like the handle it came from.
	origin string
	// have is the schema version the opening handle saw, so a transaction
	// writes only the columns a database at that version carries.
	have int
}

// Tx runs fn inside one BEGIN IMMEDIATE transaction: commit on a nil return,
// rollback otherwise. A busy BEGIN IMMEDIATE is retried until the DB's retry
// window has elapsed since the first attempt; COMMIT is not retried. A
// database whose schema is newer than this binary is never written, also when
// another process migrated it while this one had it open.
func (d *DB) Tx(fn func(*Tx) error) error {
	if d.newer {
		return newerSchemaError(d.have, d.know)
	}
	return d.tx(context.Background(), fn)
}

func newerSchemaError(have, know int) error {
	return fmt.Errorf("db: tx: schema version %d is newer than this relevo (knows %d); refusing to write: %w", have, know, ErrNewerSchema)
}

// checkSchema refuses the open transaction when the schema is past what this
// binary knows. A binary that was replaced keeps running, and its successor may
// have migrated the file since it was opened; inside the transaction nobody can
// migrate it any more.
func (d *DB) checkSchema(ctx context.Context, conn *sql.Conn) error {
	var have sql.Null[int]
	if err := conn.QueryRowContext(ctx, `SELECT MAX(version) FROM schema_version`).Scan(&have); err != nil {
		return fmt.Errorf("db: tx: schema version: %w", mapBusy(err))
	}
	if have.V > d.know {
		return newerSchemaError(have.V, d.know)
	}
	return nil
}

func (d *DB) tx(ctx context.Context, fn func(*Tx) error) (err error) {
	// A write borrows a pooled connection and gives it back, like a read. There
	// is no dedicated write path: change tracking is SQL triggers into the local
	// outbox, so they fire for every connection the pool hands out and every
	// writer, migrations included.
	conn, err := d.sqlDB.Conn(ctx)
	if err != nil {
		return fmt.Errorf("db: tx: %w", err)
	}
	defer func() {
		if cerr := conn.Close(); cerr != nil && err == nil {
			err = fmt.Errorf("db: tx close: %w", cerr)
		}
	}()

	// One limit covers the turn and the BEGIN after it.
	retryFor := d.beginRetry
	if retryFor <= 0 {
		retryFor = beginRetryFor
	}
	start := time.Now()
	release, err := d.writeTurn(ctx, retryFor)
	if err != nil {
		return fmt.Errorf("db: tx: %w", err)
	}
	defer release()

	// BEGIN IMMEDIATE takes the write lock at once, so a writer that did not
	// queue fails busy instead of blocking. fn never runs until BEGIN succeeds,
	// so it runs at most once.
	if err := beginWithRetry(ctx, conn, retryFor-time.Since(start)); err != nil {
		return err
	}
	// The daemon recovers a panicking callback and lives on. Left open, the
	// transaction would keep every other process from writing.
	finished := false
	defer func() {
		if !finished {
			_ = rollback(ctx, conn) // the panic is the error to report
		}
	}()
	err = d.checkSchema(ctx, conn)
	if err == nil {
		err = fn(&Tx{conn: conn, ctx: ctx, origin: d.origin, have: d.have})
	}
	err = finishTx(ctx, conn, err)
	finished = true
	return err
}

// finishTx commits, or rolls back when txErr says the work failed.
func finishTx(ctx context.Context, conn *sql.Conn, txErr error) error {
	if txErr != nil {
		if rerr := rollback(ctx, conn); rerr != nil {
			return fmt.Errorf("db: tx: rollback failed: %w", errors.Join(txErr, rerr))
		}
		return txErr
	}

	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		// A refused COMMIT can leave the transaction open, and a connection that
		// went back to the pool inside one would fail every later BEGIN.
		return fmt.Errorf("db: tx commit: %w", errors.Join(mapBusy(err), rollback(ctx, conn)))
	}
	return nil
}

// beginHook replaces the BEGIN IMMEDIATE statement in a test, so a test can
// make a busy BEGIN deterministic; nil in production.
var beginHook func(ctx context.Context, conn *sql.Conn) error

// beginCleanupError is a failed ROLLBACK after a busy BEGIN: the connection's
// state is unknown, so the caller must not retry on it.
type beginCleanupError struct{ err error }

func (e *beginCleanupError) Error() string { return "rollback after busy begin: " + e.err.Error() }
func (e *beginCleanupError) Unwrap() error { return e.err }

// rollback ends conn's transaction. SQLite can end one by itself when a
// statement in it finds the disk full, cannot read or write, or is interrupted,
// so the reply that none is active means the work is undone, not a failure.
func rollback(ctx context.Context, conn *sql.Conn) error {
	_, err := conn.ExecContext(ctx, "ROLLBACK")
	if err != nil && strings.Contains(err.Error(), "no transaction is active") {
		return nil
	}
	return err
}

// beginImmediate runs BEGIN IMMEDIATE on conn. A connection that went back to
// the pool inside a transaction would fail every later BEGIN, and a busy error
// does not say which state it left, so every busy failure is followed by a
// rollback, which normally finds no transaction open. It returns the BEGIN
// error unmapped.
func beginImmediate(ctx context.Context, conn *sql.Conn) error {
	var err error
	if beginHook != nil {
		err = beginHook(ctx, conn)
	} else {
		_, err = conn.ExecContext(ctx, "BEGIN IMMEDIATE")
	}
	if err == nil || !errors.Is(mapBusy(err), ErrBusy) {
		return err
	}
	if rerr := rollback(ctx, conn); rerr != nil {
		return &beginCleanupError{err: errors.Join(err, rerr)}
	}
	return err
}

// beginWithRetry takes the write lock, retrying a busy BEGIN IMMEDIATE until
// retryFor has elapsed since the first attempt.
func beginWithRetry(ctx context.Context, conn *sql.Conn, retryFor time.Duration) error {
	start := time.Now()
	for {
		beginErr := beginImmediate(ctx, conn)
		if beginErr == nil {
			return nil
		}
		var cleanup *beginCleanupError
		mapped := mapBusy(beginErr)
		if errors.As(beginErr, &cleanup) || !errors.Is(mapped, ErrBusy) || time.Since(start) >= retryFor {
			return fmt.Errorf("db: tx begin: %w", mapped)
		}
		time.Sleep(time.Duration(25+rand.Intn(76)) * time.Millisecond)
	}
}

func (t *Tx) exec(query string, args ...any) (sql.Result, error) {
	return t.conn.ExecContext(t.ctx, query, args...)
}

func (t *Tx) queryRow(query string, args ...any) *sql.Row {
	return t.conn.QueryRowContext(t.ctx, query, args...)
}
