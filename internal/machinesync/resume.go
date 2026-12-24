package machinesync

import (
	"errors"
	"fmt"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/entry"
)

// Resume applies the entries that were stored and could not be applied then, list by list in
// order: those of a kind that only this version knows, a value whose time has come, and what
// was said of a binding in one list before another one told that it is there. What still
// cannot be applied waits on. It is for a start, and Settle does it after every exchange.
//
// What the same list said later of the same thing, and is done by now, holds against one that waited.
func Resume(d Deps) error {
	waiting, err := d.DB.EntriesUnapplied()
	if err != nil {
		return err
	}
	for _, m := range waiting {
		r := receiver{Deps: d, e: m.Entry, machine: m.Machine}
		if err := r.again(); err != nil {
			return fmt.Errorf("entry %s/%d: %w", m.List, m.Number, err)
		}
	}
	return nil
}

// again tries the effect of an entry that waits.
func (r *receiver) again() error {
	err := r.DB.Tx(r.tryAgain)
	if errors.Is(err, errUndone) || errors.Is(err, db.ErrInvalid) {
		return nil
	}
	return err
}

func (r *receiver) tryAgain(t *db.Tx) error {
	t.Arriving()
	l, _, err := t.ListOf(r.e.List)
	if err != nil {
		return err
	}
	r.key = l.PublicKey
	if r.later, err = t.EntriesSince(r.e); err != nil {
		return err
	}
	if len(r.later) > 0 && r.e.Kind != entry.KindRound {
		return t.EntryApplied(r.e.List, r.e.Number, true)
	}
	out, err := r.effect(t)
	if err != nil {
		return err
	}
	if out.State != Applied {
		// The history has the line of it from the first time.
		return errUndone
	}
	return t.EntryApplied(r.e.List, r.e.Number, true)
}
