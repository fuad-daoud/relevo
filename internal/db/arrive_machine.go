package db

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/fuad-daoud/relevo/internal/entry"
)

func (t *Tx) Machine(id string) (KnownMachine, bool, error) { return knownMachineOf(t.ctx, t.conn, id) }

// MachineRemoval reports whether any machine took this one out, which is for good, and the last
// number that is still taken of its list. Its own word is left aside. Two machines may have
// taken it out at different numbers, and then the higher one holds on all of them, in whatever
// order those came.
func (t *Tx) MachineRemoval(id string) (removed bool, through map[string]int64, err error) {
	said, err := t.EntriesOf(entry.KindMachine, id)
	if err != nil {
		return false, nil, err
	}
	through = map[string]int64{}
	for _, e := range said {
		var v entry.Machine
		if e.Machine == id || json.Unmarshal(e.Value, &v) != nil || v.State != entry.MachineRemoved {
			continue
		}
		removed = true
		for list, number := range v.Through {
			through[list] = max(through[list], number)
		}
	}
	return removed, through, nil
}

// MachineArrive makes a machine what an entry that is stored already says of it: its name when
// it speaks of itself, or that a machine took another one in or out. from is the machine whose
// list the entry is in, and key the one that signs that list.
//
// Nobody can give a known machine another key, itself included: whoever passes its entries on
// could then write in its name.
func (t *Tx) MachineArrive(from, key string, e entry.Entry, v entry.Machine) error {
	what := "machine " + e.Key
	if e.Key == from {
		if v.PublicKey != key || v.Name == "" {
			return notStorable(what, errors.New("it does not have the key of its list, or no name"))
		}
		return t.arriveRow(what, arriveStmt{`INSERT INTO machine (id, name, public_key, first_seen) VALUES (?, ?, ?, ?)
			ON CONFLICT (id) DO UPDATE SET name = excluded.name`, []any{e.Key, v.Name, key, entry.FormatTime(e.At)}})
	}
	removed, through, err := t.MachineRemoval(e.Key)
	if err != nil {
		return err
	}
	if removed {
		return t.machineOut(what, from, e, v, through)
	}
	if v.State != entry.MachinePresent || v.PublicKey == "" {
		return notStorable(what, fmt.Errorf("it is %q and has the key %q", v.State, v.PublicKey))
	}
	if err := t.MayKnow(e.Key, v.PublicKey); err != nil {
		return err
	}
	return t.arriveRow(what,
		// The name is the machine's own to give, and this one only stands in for it.
		arriveStmt{`INSERT INTO machine (id, name, public_key, first_seen, introduced_by) VALUES (?, ?, ?, ?, ?)
			ON CONFLICT (id) DO UPDATE SET public_key = excluded.public_key,
				introduced_by = COALESCE(introduced_by, excluded.introduced_by),
				name = CASE WHEN name = id THEN excluded.name ELSE name END`,
			[]any{e.Key, v.Name, v.PublicKey, entry.FormatTime(e.At), from}})
}

func (t *Tx) machineOut(what, from string, e entry.Entry, v entry.Machine, through map[string]int64) error {
	stmts := []arriveStmt{{`INSERT INTO machine (id, name, public_key, first_seen, introduced_by, removed_at) VALUES (?1, ?2, ?3, ?4, ?5, ?4)
		ON CONFLICT (id) DO UPDATE SET removed_at = COALESCE(removed_at, excluded.removed_at)`,
		[]any{e.Key, v.Name, v.PublicKey, entry.FormatTime(e.At), from}}}
	if e.Key != t.machine {
		stmts = append(stmts, arriveStmt{`UPDATE list SET ends_at = 0 WHERE machine = ?`, []any{e.Key}})
		for list, number := range through {
			stmts = append(stmts, arriveStmt{`UPDATE list SET ends_at = ? WHERE id = ? AND machine = ?`, []any{number, list, e.Key}})
		}
	}
	return t.arriveRow(what, stmts...)
}
