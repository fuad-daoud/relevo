package db

import (
	"context"
	"database/sql"
	"sync"
)

// keptStmt is one query that a handle parses once for each connection and not at every
// call. Closing the pool closes it too, with the connections it was parsed on.
type keptStmt struct {
	mu   sync.Mutex
	stmt *sql.Stmt
}

// on returns the statement, parsed at the first call. A failure is not kept, so a busy
// database costs the next call nothing.
func (k *keptStmt) on(ctx context.Context, pool *sql.DB, query string) (*sql.Stmt, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.stmt != nil {
		return k.stmt, nil
	}
	stmt, err := pool.PrepareContext(ctx, query)
	if err != nil {
		return nil, err
	}
	k.stmt = stmt
	return stmt, nil
}
