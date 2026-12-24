package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// LiveGet returns the fast-moving document of one binding, empty when it has none. It
// is in the private file.
func (d *DB) LiveGet(bindingID string) (string, error) {
	var doc string
	err := d.privateHalf().sqlDB.QueryRowContext(context.Background(),
		`SELECT doc FROM live WHERE binding_id = ?`, bindingID).Scan(&doc)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("db: live document of %s: %w", bindingID, mapBusy(err))
	}
	return doc, nil
}

// LiveList returns the fast-moving documents of every binding, by binding id.
func (d *DB) LiveList() (map[string]string, error) {
	rows, err := d.privateHalf().sqlDB.QueryContext(context.Background(), `SELECT binding_id, doc FROM live`)
	if err != nil {
		return nil, fmt.Errorf("db: live documents: %w", mapBusy(err))
	}
	out := map[string]string{}
	_, err = collectRows(rows, func(s rowScanner) (struct{}, error) {
		var id, doc string
		err := s.Scan(&id, &doc)
		out[id] = doc
		return struct{}{}, err
	})
	if err != nil {
		return nil, fmt.Errorf("db: live documents: %w", mapBusy(err))
	}
	return out, nil
}

// LiveUpdate replaces one binding's fast-moving document by what next makes of it,
// in one transaction. next gets the stored one, empty when there is none.
func (d *DB) LiveUpdate(bindingID string, next func(old string) (string, error)) error {
	return d.privateHalf().Tx(func(t *Tx) error {
		var old string
		err := t.queryRow(`SELECT doc FROM live WHERE binding_id = ?`, bindingID).Scan(&old)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("db: live document of %s: %w", bindingID, mapBusy(err))
		}
		doc, err := next(old)
		if err != nil {
			return err
		}
		if _, err := t.exec(`INSERT INTO live (binding_id, doc) VALUES (?, ?)
			ON CONFLICT (binding_id) DO UPDATE SET doc = excluded.doc`, bindingID, doc); err != nil {
			return fmt.Errorf("db: live document of %s: %w", bindingID, mapBusy(err))
		}
		return nil
	})
}

// LiveDelete forgets a binding's fast-moving document.
func (d *DB) LiveDelete(bindingID string) error {
	return d.privateHalf().Tx(func(t *Tx) error {
		if _, err := t.exec(`DELETE FROM live WHERE binding_id = ?`, bindingID); err != nil {
			return fmt.Errorf("db: live document of %s: %w", bindingID, mapBusy(err))
		}
		return nil
	})
}
