package db

import (
	"context"
	"fmt"
	"time"
)

// Installation is a machine whose rows this database may hold, and the name its owner
// gave it.
type Installation struct {
	ID        string
	Label     string
	FirstSeen time.Time
}

// InstallationList returns every machine known here by name and then id, the other ones
// too: naming those is what the table is for.
func (d *DB) InstallationList() ([]Installation, error) {
	rows, err := d.sqlDB.QueryContext(context.Background(),
		`SELECT id, name, first_seen FROM machine ORDER BY name ASC, id ASC`)
	if err != nil {
		return nil, fmt.Errorf("db: installation list: %w", mapBusy(err))
	}
	out, err := collectRows(rows, func(s rowScanner) (in Installation, err error) {
		// A time that does not parse is an error and not a zero one, or a damaged row would
		// show a machine first seen at the epoch.
		err = s.Scan(&in.ID, &in.Label, textTime{&in.FirstSeen})
		return in, err
	})
	if err != nil {
		return nil, fmt.Errorf("db: installation list: %w", err)
	}
	return out, nil
}

// InstallationTouch records a machine under its name and when it was first seen. The name
// of this one is read from the installation file, which stays authoritative, on every
// start of the daemon, so a name it has already writes nothing.
func (t *Tx) InstallationTouch(id, label string, now time.Time) error {
	if id == "" {
		return fmt.Errorf("db: installation touch: id is empty: %w", ErrInvalid)
	}
	res, err := t.exec(`INSERT INTO machine (id, name, first_seen) VALUES (?, ?, ?)
		ON CONFLICT (id) DO UPDATE SET name = excluded.name WHERE name <> excluded.name`, id, label, formatTime(now))
	if err != nil {
		return fmt.Errorf("db: installation touch %s: %w", id, mapBusy(err))
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("db: installation touch %s: %w", id, err)
	}
	if n > 0 && id == t.machine && t.news != nil {
		t.news.renamed = true
	}
	return nil
}
