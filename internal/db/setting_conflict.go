package db

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/fuad-daoud/relevo/internal/entry"
	"github.com/fuad-daoud/relevo/internal/hlc"
)

// Conflict is an edit of a setting that lost to one its author did not know of.
type Conflict struct {
	Key        string
	Kept, Lost entry.Edit
	// LostRev is the line of the history that has the value.
	LostRev int64
	At      time.Time
}

const conflictCols = `key, kept_stamp, kept_machine, lost_stamp, lost_machine, lost_rev, at`

// ConflictKnown reports whether an edit that lost is on record, seen or not.
func (t *Tx) ConflictKnown(key string, lost entry.Edit) (yes bool, err error) {
	if err := t.queryRow(`SELECT EXISTS (SELECT 1 FROM setting_conflict WHERE key = ? AND lost_stamp = ? AND lost_machine = ?)`,
		key, int64(lost.Stamp), lost.Machine).Scan(&yes); err != nil {
		return false, fmt.Errorf("db: conflicts of %s: %w", key, mapBusy(err))
	}
	return yes, nil
}

func (t *Tx) ConflictAdd(c Conflict) error {
	if _, err := t.exec(`INSERT INTO setting_conflict (`+conflictCols+`) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		c.Key, int64(c.Kept.Stamp), c.Kept.Machine, int64(c.Lost.Stamp), c.Lost.Machine, c.LostRev, formatTime(c.At)); err != nil {
		return fmt.Errorf("db: conflict of %s: %w", c.Key, mapBusy(err))
	}
	return nil
}

// Conflicts returns the conflicts that the owner has not seen yet, oldest first. A row that
// cannot be read takes nothing from the others: they are returned beside the error.
func (d *DB) Conflicts() (out []Conflict, err error) {
	rows, err := d.sqlDB.QueryContext(context.Background(), `SELECT `+conflictCols+` FROM setting_conflict
		WHERE seen_at IS NULL ORDER BY at, key, lost_stamp, lost_machine`)
	if err != nil {
		return nil, fmt.Errorf("db: conflicts: %w", mapBusy(err))
	}
	var broken error
	_, err = collectRows(rows, func(s rowScanner) (c Conflict, _ error) {
		var kept, lost int64
		if err := s.Scan(&c.Key, &kept, &c.Kept.Machine, &lost, &c.Lost.Machine, &c.LostRev, textTime{&c.At}); err != nil {
			broken = err
			return c, nil
		}
		c.Kept.Stamp, c.Lost.Stamp = hlc.Stamp(kept), hlc.Stamp(lost)
		out = append(out, c)
		return c, nil
	})
	if err = errors.Join(err, broken); err != nil {
		return out, fmt.Errorf("db: conflicts: %w", mapBusy(err))
	}
	return out, nil
}

// ConflictsSeen notes that the owner was shown these. One that came since stays.
func (d *DB) ConflictsSeen(shown []Conflict, at time.Time) error {
	return d.Tx(func(t *Tx) error {
		for _, c := range shown {
			if _, err := t.exec(`UPDATE setting_conflict SET seen_at = ? WHERE key = ? AND lost_stamp = ? AND lost_machine = ? AND seen_at IS NULL`,
				formatTime(at), c.Key, int64(c.Lost.Stamp), c.Lost.Machine); err != nil {
				return fmt.Errorf("db: conflict of %s: %w", c.Key, mapBusy(err))
			}
		}
		return nil
	})
}

// MachineNames returns the name of every machine that is known here, by its id.
func (d *DB) MachineNames() (map[string]string, error) {
	rows, err := d.sqlDB.QueryContext(context.Background(), `SELECT id, name FROM machine`)
	if err != nil {
		return nil, fmt.Errorf("db: machines: %w", mapBusy(err))
	}
	out := map[string]string{}
	if _, err := collectRows(rows, func(s rowScanner) (id string, err error) {
		var name string
		err = s.Scan(&id, &name)
		out[id] = name
		return id, err
	}); err != nil {
		return nil, fmt.Errorf("db: machines: %w", mapBusy(err))
	}
	return out, nil
}
