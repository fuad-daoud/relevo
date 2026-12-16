package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// MetaGet returns the store_meta value of key. The table is in the shared
// database only, so a transaction on the private one fails here: a fact kept
// beside the rows it describes cannot change apart from them.
func (t *Tx) MetaGet(key string) (string, bool, error) { return metaGet(t.ctx, t.conn, key) }

func (d *DB) MetaGet(key string) (string, bool, error) {
	return metaGet(context.Background(), d.sqlDB, key)
}

func metaGet(ctx context.Context, q queryer, key string) (value string, ok bool, err error) {
	err = q.QueryRowContext(ctx, `SELECT value FROM store_meta WHERE key = ?`, key).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("db: store meta %s: %w", key, mapBusy(err))
	}
	return value, true, nil
}

func (t *Tx) MetaPut(key, value string) error {
	if _, err := t.exec(`INSERT OR REPLACE INTO store_meta (key, value) VALUES (?, ?)`, key, value); err != nil {
		return fmt.Errorf("db: store meta put %s: %w", key, mapBusy(err))
	}
	return nil
}

func (t *Tx) metaDelete(key string) error {
	if _, err := t.exec(`DELETE FROM store_meta WHERE key = ?`, key); err != nil {
		return fmt.Errorf("db: store meta delete %s: %w", key, mapBusy(err))
	}
	return nil
}
