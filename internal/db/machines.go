package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/fuad-daoud/relevo/internal/entry"
)

// KnownMachine is one machine of the owner as it is known here, this one among them.
type KnownMachine struct {
	ID   string
	Name string
	// PublicKey is empty for one that is known from the rows it wrote only.
	PublicKey string
	// Removed is whether some machine took it out.
	Removed bool
}

const knownMachine = `SELECT id, name, public_key, removed_at IS NOT NULL FROM machine`

func scanKnownMachine(s rowScanner) (m KnownMachine, err error) {
	err = s.Scan(&m.ID, &m.Name, &m.PublicKey, &m.Removed)
	return m, err
}

func (d *DB) KnownMachines() ([]KnownMachine, error) {
	rows, err := d.sqlDB.QueryContext(context.Background(), knownMachine+` ORDER BY name, id`)
	if err != nil {
		return nil, fmt.Errorf("db: machines: %w", mapBusy(err))
	}
	out, err := collectRows(rows, scanKnownMachine)
	if err != nil {
		return nil, fmt.Errorf("db: machines: %w", mapBusy(err))
	}
	return out, nil
}

// KnownMachine returns one machine, ok false when it is not known.
func (d *DB) KnownMachine(id string) (m KnownMachine, ok bool, err error) {
	return knownMachineOf(context.Background(), d.sqlDB, id)
}

func knownMachineOf(ctx context.Context, q queryer, id string) (KnownMachine, bool, error) {
	m, err := scanKnownMachine(q.QueryRowContext(ctx, knownMachine+` WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return KnownMachine{}, false, nil
	}
	if err != nil {
		return KnownMachine{}, false, fmt.Errorf("db: machine %s: %w", id, mapBusy(err))
	}
	return m, true, nil
}

// MachinePair makes another machine one this one trusts, and tells the others. What is so
// already is not said again, so it can run twice for one pairing.
func (t *Tx) MachinePair(now time.Time, id, name, publicKey string) error {
	if id == "" || id == t.machine || name == "" || publicKey == "" {
		return fmt.Errorf("db: pair with machine %q: %w", id, ErrInvalid)
	}
	was, _, err := knownMachineOf(t.ctx, t.conn, id)
	if err != nil {
		return err
	}
	if _, err := t.exec(`INSERT INTO machine (id, name, public_key, first_seen) VALUES (?, ?, ?, ?)
		ON CONFLICT (id) DO UPDATE SET name = excluded.name, public_key = excluded.public_key, introduced_by = NULL, removed_at = NULL`,
		id, name, publicKey, formatTime(now)); err != nil {
		return fmt.Errorf("db: pair with machine %s: %w", id, mapBusy(err))
	}
	// One that comes back goes on with its lists, whose end was its removal.
	if _, err := t.exec(`UPDATE list SET ends_at = NULL WHERE machine = ?`, id); err != nil {
		return fmt.Errorf("db: go on with the lists of machine %s: %w", id, mapBusy(err))
	}
	return t.tellOfMachine(now, id, was, entry.Machine{Name: name, PublicKey: publicKey, State: entry.MachinePresent, Through: map[string]int64{}})
}

// MachineUnpair takes another machine out, and tells the others so with the last number
// held here of each of its lists: what it wrote until then is kept, and nothing after it is
// taken. A machine that this list took out, and that is still out, is not told of again.
func (t *Tx) MachineUnpair(now time.Time, id string) error {
	m, ok, err := knownMachineOf(t.ctx, t.conn, id)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("db: machine %s: %w", id, ErrNotFound)
	}
	if id == t.machine {
		return fmt.Errorf("db: machine %s is this one: %w", id, ErrInvalid)
	}
	rows, err := t.conn.QueryContext(t.ctx, `SELECT l.id, (SELECT MAX(number) FROM entry WHERE list = l.id)
		FROM list l WHERE l.machine = ?`, id)
	if err != nil {
		return fmt.Errorf("db: lists of machine %s: %w", id, mapBusy(err))
	}
	through := map[string]int64{}
	if _, err := collectRows(rows, func(s rowScanner) (list string, err error) {
		var last int64
		err = s.Scan(&list, orZero[int64]{&last})
		through[list] = last
		return list, err
	}); err != nil {
		return fmt.Errorf("db: lists of machine %s: %w", id, mapBusy(err))
	}
	if _, err := t.exec(`UPDATE machine SET removed_at = COALESCE(removed_at, ?) WHERE id = ?`, formatTime(now), id); err != nil {
		return fmt.Errorf("db: remove machine %s: %w", id, mapBusy(err))
	}
	// A list that ended before keeps that end: another machine may have more of it than this one.
	if _, err := t.exec(`UPDATE list SET ends_at = (SELECT COALESCE(MAX(e.number), 0) FROM entry e WHERE e.list = list.id)
		WHERE machine = ? AND ends_at IS NULL`, id); err != nil {
		return fmt.Errorf("db: end the lists of machine %s: %w", id, mapBusy(err))
	}
	return t.tellOfMachine(now, id, m, entry.Machine{Name: m.Name, PublicKey: m.PublicKey, State: entry.MachineRemoved, Through: through})
}

// tellOfMachine adds an entry about another machine, which was as given before, unless that
// changed nothing and the last entry this machine wrote about it says the same. Both have to
// hold: what another machine said since may have made it something else.
func (t *Tx) tellOfMachine(now time.Time, id string, was KnownMachine, v entry.Machine) error {
	if _, err := t.openList(now); err != nil {
		return err
	}
	last, ok, err := t.lastOfMachine(id)
	if err != nil {
		return err
	}
	stays := was.Removed == (v.State == entry.MachineRemoved) && was.PublicKey == v.PublicKey && was.Name == v.Name
	// One that is still out stays so at the first number that was said, whatever arrived of it
	// since, its name included.
	if ok && stays && last.State == v.State && last.PublicKey == v.PublicKey && (last.Name == v.Name || v.State == entry.MachineRemoved) {
		return nil
	}
	_, err = t.appendEntry(now, entry.KindMachine, id, v, nil)
	return err
}

// lastOfMachine is the last thing this machine's list says of a machine.
func (t *Tx) lastOfMachine(id string) (v entry.Machine, ok bool, err error) {
	var packed []byte
	err = t.queryRow(`SELECT value FROM entry WHERE kind = ? AND key = ? AND list = ? ORDER BY number DESC LIMIT 1`,
		string(entry.KindMachine), id, t.own.id).Scan(&packed)
	if errors.Is(err, sql.ErrNoRows) {
		return v, false, nil
	}
	if err != nil {
		return v, false, fmt.Errorf("db: entries of machine %s: %w", id, mapBusy(err))
	}
	raw, err := unpacker().DecodeAll(packed, nil)
	if err == nil {
		err = json.Unmarshal(raw, &v)
	}
	if err != nil {
		return v, false, fmt.Errorf("db: entries of machine %s: %w", id, err)
	}
	return v, true, nil
}
