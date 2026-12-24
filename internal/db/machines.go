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

func (d *DB) KnownMachines() ([]KnownMachine, error) { return d.machinesWhere(`TRUE`) }

// MachinesCutOff returns the removed machines whose list is here beyond its end. No other machine
// gets that part, until this one takes the machine out as well.
func (d *DB) MachinesCutOff() ([]KnownMachine, error) {
	return d.machinesWhere(`EXISTS (SELECT 1 FROM list l JOIN entry e ON e.list = l.id WHERE l.machine = machine.id AND e.number > l.ends_at)`)
}

func (d *DB) machinesWhere(is string) ([]KnownMachine, error) {
	rows, err := d.sqlDB.QueryContext(context.Background(), knownMachine+` WHERE `+is+` ORDER BY name, id`)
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
// already is not said again, so it can run twice for one pairing. ErrInvalid refuses one that
// was removed, and an id or a key that is another machine's.
func (t *Tx) MachinePair(now time.Time, id, name, publicKey string) error {
	if id == "" || id == t.machine || name == "" || publicKey == "" {
		return fmt.Errorf("db: pair with machine %q: %w", id, ErrInvalid)
	}
	was, _, err := knownMachineOf(t.ctx, t.conn, id)
	if err != nil {
		return err
	}
	if err := t.MayKnow(id, publicKey); err != nil {
		return err
	}
	if _, err := t.exec(`INSERT INTO machine (id, name, public_key, first_seen) VALUES (?, ?, ?, ?)
		ON CONFLICT (id) DO UPDATE SET name = excluded.name, public_key = excluded.public_key, introduced_by = NULL`,
		id, name, publicKey, formatTime(now)); err != nil {
		return fmt.Errorf("db: pair with machine %s: %w", id, mapBusy(err))
	}
	return t.tellOfMachine(now, id, was, entry.Machine{Name: name, PublicKey: publicKey, State: entry.MachinePresent, Through: map[string]int64{}})
}

// MayKnow refuses a machine that is not to be taken in, with ErrInvalid: a machine has one id
// and one key for life, and one that was removed stays out under either.
func (t *Tx) MayKnow(id, publicKey string) error {
	was, _, err := knownMachineOf(t.ctx, t.conn, id)
	if err != nil {
		return err
	}
	what := "machine " + id
	switch {
	case was.Removed:
		return notStorable(what, errors.New("it was removed; it has to become a new machine, with `relevo machine renew` there"))
	case was.PublicKey != "" && was.PublicKey != publicKey:
		return notStorable(what, errors.New("it is known here by another key; it has to become a new machine, with `relevo machine renew` there"))
	}
	var other string
	if err := t.queryRow(`SELECT COALESCE(MAX(id), '') FROM machine WHERE public_key = ? AND id <> ?`, publicKey, id).Scan(&other); err != nil {
		return fmt.Errorf("db: %s: %w", what, mapBusy(err))
	}
	if other != "" {
		return notStorable(what, fmt.Errorf("its key is that of the machine %s; it has to become a new machine, with `relevo machine renew` there", other))
	}
	return nil
}

// MachineUnpair takes another machine out, and tells the others so with the last number
// held here of its list: what it wrote until then is kept, and nothing after it is
// taken. A machine that this list took out, and that is still out, is not told of again. Where
// another machine took it out at a lower number, the others get the rest from here after this.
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
	through := map[string]int64{}
	var list string
	var last int64
	err = t.queryRow(`SELECT l.id, (SELECT MAX(number) FROM entry WHERE list = l.id) FROM list l WHERE l.machine = ?`, id).Scan(&list, orZero[int64]{&last})
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("db: the list of machine %s: %w", id, mapBusy(err))
	}
	if err == nil {
		through[list] = last
	}
	if _, err := t.exec(`UPDATE machine SET removed_at = COALESCE(removed_at, ?) WHERE id = ?`, formatTime(now), id); err != nil {
		return fmt.Errorf("db: remove machine %s: %w", id, mapBusy(err))
	}
	if err := t.endList(id); err != nil {
		return err
	}
	return t.tellOfMachine(now, id, m, entry.Machine{Name: m.Name, PublicKey: m.PublicKey, State: entry.MachineRemoved, Through: through})
}

// tellOfMachine adds an entry about another machine, which was as given before, unless that
// changed nothing and the last entry this machine wrote about it says the same. Both have to
// hold: what another machine said since may have made it something else.
func (t *Tx) tellOfMachine(now time.Time, id string, was KnownMachine, v entry.Machine) error {
	if _, err := t.openList(now); errors.Is(err, ErrKeyLost) && v.State == entry.MachineRemoved {
		return t.endList(t.machine) // it is not trusted here any more, which nobody else can be told
	} else if err != nil {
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
