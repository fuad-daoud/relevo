package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// The secrets are in the private database. A *DB read of one goes there by
// itself; a transaction that touches one has to be one of Private.

// SecretGet returns name's value; ok is false when it is absent.
func (d *DB) SecretGet(name string) ([]byte, bool, error) {
	return secretGet(context.Background(), d.privateHalf().sqlDB, name)
}

func (t *Tx) SecretGet(name string) ([]byte, bool, error) {
	return secretGet(t.ctx, t.conn, name)
}

func secretGet(ctx context.Context, q queryer, name string) ([]byte, bool, error) {
	var value []byte
	err := q.QueryRowContext(ctx, `SELECT value FROM secret WHERE name = ?`, name).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("db: secret get %s: %w", name, mapBusy(err))
	}
	return value, true, nil
}

// SecretPut upserts name's value. It does not move ConfigVersion: that counter
// tracks the settings the daemon reloads, and a secret is read once at
// construction.
func (t *Tx) SecretPut(name string, value []byte, now time.Time) error {
	if _, err := t.exec(`INSERT OR REPLACE INTO secret (name, value, updated_at) VALUES (?, ?, ?)`,
		name, value, formatTime(now)); err != nil {
		return fmt.Errorf("db: secret put %s: %w", name, mapBusy(err))
	}
	return nil
}

func (t *Tx) SecretDelete(name string) error {
	if _, err := t.exec(`DELETE FROM secret WHERE name = ?`, name); err != nil {
		return fmt.Errorf("db: secret delete %s: %w", name, mapBusy(err))
	}
	return nil
}

func (d *DB) SecretNames() ([]string, error) {
	rows, err := d.privateHalf().sqlDB.QueryContext(context.Background(), `SELECT name FROM secret ORDER BY name`)
	if err != nil {
		return nil, fmt.Errorf("db: secret names: %w", mapBusy(err))
	}
	names, err := collectRows(rows, scanString)
	if err != nil {
		return nil, fmt.Errorf("db: secret names: %w", mapBusy(err))
	}
	return names, nil
}

// SecretStore adapts a *DB to the secret surface a caller with no transaction
// handle needs: a put or delete opens its own short transaction.
type SecretStore struct{ DB *DB }

func (s SecretStore) SecretGet(name string) ([]byte, bool, error) { return s.DB.SecretGet(name) }

func (s SecretStore) SecretPut(name string, value []byte, now time.Time) error {
	return s.DB.privateHalf().Tx(func(t *Tx) error { return t.SecretPut(name, value, now) })
}

func (s SecretStore) SecretDelete(name string) error {
	return s.DB.privateHalf().Tx(func(t *Tx) error { return t.SecretDelete(name) })
}

func (s SecretStore) SecretNames() ([]string, error) { return s.DB.SecretNames() }
