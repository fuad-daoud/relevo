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

// Step is called at each point of a write where a process that dies leaves something else
// behind. A test replaces it to die there.
var Step = func(string) {}

// Tx is a locked view of the database inside one BEGIN IMMEDIATE transaction;
// the *DB forms wrap one Tx each.
type Tx struct {
	conn *sql.Conn
	ctx  context.Context
	// machine is the opening DB's installation id; a Tx always scopes and
	// stamps like the handle it came from.
	machine string
	signer  *signer
	// news is what the transaction has to tell the other machines, nil when its handle
	// has no list, and own that list once something was added.
	news *news
	own  *ownList
	// added is whether an entry was added to some list.
	added bool
}

// Tx runs fn inside one BEGIN IMMEDIATE transaction on this handle's file:
// commit on a nil return, rollback otherwise. A busy BEGIN IMMEDIATE is retried
// until the DB's retry window has elapsed since the first attempt; COMMIT is not
// retried.
//
// A file whose format is newer than this binary is never written. A binary that
// was replaced keeps running, and its successor may have moved the format on
// since the open; inside the transaction nobody can any more.
//
// What fn did to the rows every machine may have goes into this machine's list of
// changes, in the same transaction.
func (d *DB) Tx(fn func(*Tx) error) error {
	return d.tx(context.Background(), fn)
}

func (d *DB) tx(ctx context.Context, fn func(*Tx) error) error {
	added := false
	err := d.locked(ctx, func(ctx context.Context, conn *sql.Conn) error {
		have, err := formatOf(ctx, conn)
		if err != nil {
			return fmt.Errorf("db: tx: format: %w", err)
		}
		if err := d.checkFormat(have); err != nil {
			return err
		}
		t := &Tx{conn: conn, ctx: ctx, machine: d.machine, signer: d.signer}
		if d.signer != nil {
			t.news = &news{}
		}
		if err := fn(t); err != nil {
			return err
		}
		err = t.tell(time.Now())
		added = t.added
		return err
	})
	if err == nil && added {
		d.added.ring()
	}
	return err
}

// Try runs a part of the transaction and undoes what it wrote when it fails. The rest goes
// on either way. A failure to undo it is one of the whole transaction.
func (t *Tx) Try(part func() error) error {
	if _, err := t.exec("SAVEPOINT part"); err != nil {
		return fmt.Errorf("db: tx part: %w", mapBusy(err))
	}
	failed := part()
	if failed != nil {
		t.own = nil // it can be at an entry that is undone
		if _, err := t.exec("ROLLBACK TO part"); err != nil {
			// Only the text of the first failure: what could not be undone must not pass for it.
			return fmt.Errorf("db: tx part: undo after %s: %w", failed.Error(), mapBusy(err))
		}
	}
	if _, err := t.exec("RELEASE part"); err != nil {
		return fmt.Errorf("db: tx part: %w", mapBusy(err))
	}
	return failed
}

// locked runs fn on one connection inside a write transaction.
func (d *DB) locked(ctx context.Context, fn func(context.Context, *sql.Conn) error) (err error) {
	// A write borrows a pooled connection and gives it back, like a read. There
	// is no dedicated write path: BEGIN IMMEDIATE is what orders the writers.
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
	Step("begun")
	err = finishTx(ctx, conn, fn(ctx, conn))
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

	Step("commit")
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		// A refused COMMIT can leave the transaction open, and a connection that
		// went back to the pool inside one would fail every later BEGIN.
		return fmt.Errorf("db: tx commit: %w", errors.Join(mapBusy(err), rollback(ctx, conn)))
	}
	Step("committed")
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
	Step("write")
	return t.conn.ExecContext(t.ctx, query, args...)
}

func (t *Tx) queryRow(query string, args ...any) *sql.Row {
	return t.conn.QueryRowContext(t.ctx, query, args...)
}
