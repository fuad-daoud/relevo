package db

import (
	"context"
	"database/sql"
	"fmt"
)

// ReadTx is one snapshot of a file, for a reader that takes more than one row. It
// has no method that writes.
type ReadTx struct {
	conn *sql.Conn
	ctx  context.Context
}

// ReadTx runs fn over one snapshot. It never waits for a writer, so a verb that
// only reads answers while another process holds its turn to write. A handle
// opened on a schema newer than this binary is refused, as Tx refuses it.
func (d *DB) ReadTx(fn func(*ReadTx) error) error {
	if d.newer {
		return fmt.Errorf("db: read: schema version %d is newer than this relevo (knows %d): %w", d.have, d.know, ErrNewerSchema)
	}
	ctx := context.Background()
	conn, err := d.sqlDB.Conn(ctx)
	if err != nil {
		return fmt.Errorf("db: read: %w", err)
	}
	// Closing only gives the connection back to the pool.
	defer func() { _ = conn.Close() }()
	if _, err := conn.ExecContext(ctx, "BEGIN"); err != nil {
		return fmt.Errorf("db: read: begin: %w", mapBusy(err))
	}
	// Nothing was written, so the end of the snapshot has nothing to lose.
	defer func() { _ = rollback(ctx, conn) }()
	return fn(&ReadTx{conn: conn, ctx: ctx})
}

func (t *ReadTx) ConfigGet(name string) ([]byte, bool, error) {
	return configGet(t.ctx, t.conn, name)
}

func (t *ReadTx) ConfigLocalGet(key string) ([]byte, bool, error) {
	return configLocalGet(t.ctx, t.conn, key)
}

func (t *ReadTx) ConfigLocalKeys(prefix string) ([]string, error) {
	return configLocalKeys(t.ctx, t.conn, prefix)
}
