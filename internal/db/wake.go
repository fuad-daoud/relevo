package db

import (
	"context"
	"database/sql"
	"fmt"
	"sync"
)

// bell tells everybody who waits in this process of a commit that added an entry to some list.
// One handle and those SharedOnly makes of it share it.
type bell struct {
	mu   sync.Mutex
	next chan struct{}
}

func (b *bell) wait() <-chan struct{} {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.next == nil {
		b.next = make(chan struct{})
	}
	return b.next
}

// ring does nothing on a handle that has no bell: it is not one of Open.
func (b *bell) ring() {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.next != nil {
		close(b.next)
		b.next = nil
	}
}

// EntryAdded returns a channel that is closed at the next commit through this handle that adds an
// entry to a list. A commit of another process, or of another handle, is only seen by Commits.
func (d *DB) EntryAdded() <-chan struct{} { return d.added.wait() }

// Commits watches one database for the commits of every other connection, whichever process has
// it. It keeps a connection of its own, as SQLite counts them for each.
type Commits struct {
	conn *sql.Conn
	last int64
}

func (d *DB) Commits(ctx context.Context) (*Commits, error) {
	conn, err := d.sqlDB.Conn(ctx)
	if err != nil {
		return nil, fmt.Errorf("db: watch for commits: %w", mapBusy(err))
	}
	c := &Commits{conn: conn}
	if _, err := c.Any(ctx); err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

// Any reports whether something was committed since the last call. It reads one number of the
// shared memory and no page of the file.
func (c *Commits) Any(ctx context.Context) (bool, error) {
	before := c.last
	if err := c.conn.QueryRowContext(ctx, `PRAGMA data_version`).Scan(&c.last); err != nil {
		return false, fmt.Errorf("db: watch for commits: %w", mapBusy(err))
	}
	return c.last != before, nil
}

func (c *Commits) Close() { _ = c.conn.Close() } // it goes back to the pool
