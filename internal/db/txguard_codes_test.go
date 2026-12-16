package db

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"testing"
	"time"
)

func TestMayEndTx(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nothing", nil, false},
		{"no memory", codedError(7), true},
		{"interrupt", codedError(9), true},
		{"I/O error", codedError(10), true},
		{"I/O error on a read", codedError(10 | 1<<8), true},
		{"I/O error on an fsync", codedError(10 | 4<<8), true},
		{"no memory for an I/O", codedError(10 | 12<<8), true},
		{"full disk", codedError(13), true},
		{"wrapped", fmt.Errorf("write: %w", codedError(13)), true},
		{"cancelled", context.Canceled, true},
		{"past its deadline", context.DeadlineExceeded, true},
		{"busy", codedError(5), false},
		{"busy snapshot", codedError(5 | 2<<8), false},
		{"constraint", codedError(19), false},
		{"unique constraint", codedError(19 | 8<<8), false},
		{"end of the rows", io.EOF, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := mayEndTx(tc.err); got != tc.want {
				t.Errorf("mayEndTx(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

// failingDriver is a connection whose one query gives a row and then fails, in
// Next or in Close. ran lists the statements that reached it.
type failingDriver struct {
	nextErr, closeErr error
	ran               *[]string
}

func (c failingDriver) Connect(context.Context) (driver.Conn, error) { return c, nil }
func (c failingDriver) Driver() driver.Driver                        { return nil }
func (c failingDriver) Close() error                                 { return nil }
func (c failingDriver) Begin() (driver.Tx, error)                    { return nil, errors.ErrUnsupported }
func (c failingDriver) Prepare(query string) (driver.Stmt, error) {
	return failingStmt{c, query}, nil
}

type failingStmt struct {
	conn  failingDriver
	query string
}

func (s failingStmt) Close() error  { return nil }
func (s failingStmt) NumInput() int { return 0 }
func (s failingStmt) Exec([]driver.Value) (driver.Result, error) {
	return nil, errors.ErrUnsupported
}
func (s failingStmt) Query([]driver.Value) (driver.Rows, error) {
	return nil, errors.ErrUnsupported
}
func (s failingStmt) ExecContext(context.Context, []driver.NamedValue) (driver.Result, error) {
	*s.conn.ran = append(*s.conn.ran, s.query)
	return driver.ResultNoRows, nil
}
func (s failingStmt) QueryContext(context.Context, []driver.NamedValue) (driver.Rows, error) {
	*s.conn.ran = append(*s.conn.ran, s.query)
	return &failingRows{conn: s.conn}, nil
}

type failingRows struct {
	conn failingDriver
	read bool
}

func (r *failingRows) Columns() []string { return []string{"n"} }
func (r *failingRows) Close() error      { return r.conn.closeErr }
func (r *failingRows) Next(dest []driver.Value) error {
	if r.read {
		if r.conn.nextErr != nil {
			return r.conn.nextErr
		}
		return io.EOF
	}
	r.read = true
	dest[0] = int64(1)
	return nil
}

// TestARowThatFailsEndsTheTransaction pins the two places a statement can fail
// after it started: while a row is read, and while the rest is run to its end. The
// engine may have ended the transaction there as well, so nothing after it may run.
func TestARowThatFailsEndsTheTransaction(t *testing.T) {
	for _, tc := range []struct {
		name string
		conn failingDriver
	}{
		{"next", failingDriver{nextErr: codedError(sqliteIOErr)}},
		{"close", failingDriver{closeErr: codedError(sqliteIOErr)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var ran []string
			tc.conn.ran = &ran
			pool := sql.OpenDB(engineConnector{Connector: tc.conn})
			t.Cleanup(func() { _ = pool.Close() })
			conn, err := pool.Conn(t.Context())
			if err != nil {
				t.Fatalf("Conn: %v", err)
			}
			defer func() { _ = conn.Close() }()
			exec := func(stmt string) error {
				_, err := conn.ExecContext(t.Context(), stmt)
				return err
			}
			if err := exec("BEGIN IMMEDIATE"); err != nil {
				t.Fatalf("BEGIN: %v", err)
			}
			rows, err := conn.QueryContext(t.Context(), "INSERT RETURNING")
			if err != nil {
				t.Fatalf("query: %v", err)
			}
			// The reader drops the error, as a callback may.
			if !rows.Next() {
				t.Fatal("the query gave no row")
			}
			if tc.conn.nextErr != nil && rows.Next() {
				t.Fatal("the query gave a second row")
			}
			_ = rows.Close()

			for _, stmt := range []string{"INSERT", "COMMIT"} {
				if err := exec(stmt); !errors.Is(err, codedError(sqliteIOErr)) {
					t.Errorf("%s after the failed row = %v, want its error", stmt, err)
				}
			}
			if err := exec("ROLLBACK"); err != nil {
				t.Errorf("ROLLBACK = %v, want nil", err)
			}
			if err := exec("INSERT"); err != nil {
				t.Errorf("a statement after the rollback = %v, want nil", err)
			}
			if got, want := fmt.Sprint(ran), "[BEGIN IMMEDIATE INSERT RETURNING ROLLBACK INSERT]"; got != want {
				t.Errorf("the engine ran %s, want %s", got, want)
			}
		})
	}
}

// TestTheQueueAndTheBeginShareOneLimit pins that a write that waited for its turn
// asks SQLite only for what is left of its limit. The first BEGIN takes longer
// than that, so a second one is a write past its limit.
func TestTheQueueAndTheBeginShareOneLimit(t *testing.T) {
	const limit = 2 * time.Second
	path := filepath.Join(t.TempDir(), "stores")
	d := directOpen(t, path, Options{Busy: limit})
	begins := 0
	setBeginHook(t, func(context.Context, *sql.Conn) error {
		begins++
		time.Sleep(limit - limit/8)
		return errSimulatedBusy
	})
	release := holdTurn(t, SharedPath(path))
	time.AfterFunc(limit/4, release)
	if err := d.Tx(func(*Tx) error { return nil }); !errors.Is(err, ErrBusy) {
		t.Fatalf("Tx = %v, want ErrBusy", err)
	}
	if begins != 1 {
		t.Errorf("BEGIN was asked %d times, want once", begins)
	}
}
