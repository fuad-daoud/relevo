package db

import (
	"context"
	"database/sql/driver"
	"errors"
	"strings"
)

// The SQLite primary result codes after which SQLite may have ended the open
// transaction by itself.
const (
	sqliteNoMem     = 7
	sqliteInterrupt = 9
	sqliteFull      = 13
)

// engineConnector opens every connection of a pool behind the two wrappers the
// engine needs: the one that repairs string arguments and the one that holds a
// transaction the engine ended.
type engineConnector struct{ driver.Connector }

func (c engineConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &guardConn{repairConn: repairConn{Conn: conn}}, nil
}

// guardConn keeps a transaction all or nothing when SQLite ends it by itself.
//
// On a full disk, an I/O error, no memory or an interrupt SQLite rolls the
// transaction back and the connection is in autocommit again, so a later
// statement of the same transaction would be saved alone, and the COMMIT after
// it would fail with no word of the cause. guardConn remembers the first such
// error and answers every statement up to the ROLLBACK with it, COMMIT
// included. It sits under database/sql because transactions reach the engine
// through several paths, and one that skipped a check would save half.
//
// database/sql uses one connection from one goroutine at a time, so the state
// needs no lock.
type guardConn struct {
	repairConn
	inTx  bool
	ended error
}

// txEdge is how a statement moves a connection in or out of a transaction.
type txEdge int

const (
	txNone txEdge = iota
	txBegin
	txCommit
	txRollback
)

func txEdgeOf(query string) txEdge {
	switch strings.ToUpper(firstKeyword(query)) {
	case "BEGIN":
		return txBegin
	case "COMMIT", "END":
		return txCommit
	case "ROLLBACK":
		return txRollback
	}
	return txNone
}

// note records err when it is the first one after which the open transaction may
// be gone.
func (c *guardConn) note(err error) {
	if c.inTx && c.ended == nil && mayEndTx(err) {
		c.ended = err
	}
}

// mayEndTx reports whether SQLite may have rolled the transaction back on err. A
// cancelled context is how the driver reports an interrupted statement.
func mayEndTx(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	code, ok := errCode(err)
	if !ok {
		return false
	}
	switch code & 0xff {
	case sqliteFull, sqliteIOErr, sqliteNoMem, sqliteInterrupt:
		return true
	}
	return false
}

// refusal is the error a statement gets instead of running, or nil. A ROLLBACK
// is never refused: it is what ends the state.
func (c *guardConn) refusal(edge txEdge) error {
	if edge == txRollback {
		return nil
	}
	return c.ended
}

// settle moves the connection's state after a statement ran. A ROLLBACK that
// fails because none is active leaves no transaction either.
func (c *guardConn) settle(edge txEdge, err error) {
	switch {
	case edge == txRollback, edge == txCommit && err == nil:
		c.inTx, c.ended = false, nil
	case edge == txBegin && err == nil:
		c.inTx, c.ended = true, nil
	default:
		c.note(err)
	}
}

func (c *guardConn) Prepare(query string) (driver.Stmt, error) {
	edge := txEdgeOf(query)
	if err := c.refusal(edge); err != nil {
		return nil, err
	}
	stmt, err := c.Conn.Prepare(query)
	if err != nil {
		c.note(err)
		return nil, err
	}
	return &guardStmt{Stmt: stmt, conn: c, edge: edge}, nil
}

// ResetSession and IsValid forward the driver's own answers, so an interrupted
// connection is dropped instead of going back to the pool.
func (c *guardConn) ResetSession(ctx context.Context) error {
	if r, ok := c.Conn.(driver.SessionResetter); ok {
		return r.ResetSession(ctx)
	}
	return nil
}

func (c *guardConn) IsValid() bool {
	v, ok := c.Conn.(driver.Validator)
	return !ok || v.IsValid()
}

// guardStmt runs one prepared statement under its connection's guard.
type guardStmt struct {
	driver.Stmt
	conn *guardConn
	edge txEdge
}

var (
	errNoExecContext  = errors.New("db: the driver's statement takes no context to exec")
	errNoQueryContext = errors.New("db: the driver's statement takes no context to query")
)

func (s *guardStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	if err := s.conn.refusal(s.edge); err != nil {
		return nil, err
	}
	run, ok := s.Stmt.(driver.StmtExecContext)
	if !ok {
		return nil, errNoExecContext
	}
	res, err := run.ExecContext(ctx, args)
	s.conn.settle(s.edge, err)
	return res, err
}

func (s *guardStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	if err := s.conn.refusal(s.edge); err != nil {
		return nil, err
	}
	run, ok := s.Stmt.(driver.StmtQueryContext)
	if !ok {
		return nil, errNoQueryContext
	}
	rows, err := run.QueryContext(ctx, args)
	s.conn.settle(s.edge, err)
	if err != nil {
		return nil, err
	}
	return &guardRows{Rows: rows, conn: s.conn}, nil
}

// guardRows watches a result as it is read: a statement can fail on any row.
type guardRows struct {
	driver.Rows
	conn *guardConn
}

func (r *guardRows) Next(dest []driver.Value) error {
	err := r.Rows.Next(dest)
	r.conn.note(err)
	return err
}

// Close notes its error too: a write that returns rows can fail while the rest
// of it is run to the end.
func (r *guardRows) Close() error {
	err := r.Rows.Close()
	r.conn.note(err)
	return err
}
