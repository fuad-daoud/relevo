package store

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/fuad-daoud/relevo/internal/db"
)

// HandedOver returns the bindings of every client that were another one's first.
func (s *Store) HandedOver() ([]ArchivedBinding, error) {
	return s.archivedRows((*db.DB).HandedOver)
}

// SaveRemoved stores a new binding of this machine that was never on its live list. A name
// leads to the live binding, or else to the one removed last, so when this machine has used
// b's name already, it gets label behind it.
func (t *Tx) SaveRemoved(b Binding, label string) error {
	d, err := t.s.dbForWrite()
	if err != nil {
		return err
	}
	if cur, held, err := d.BindingByID(b.RecordID); err != nil {
		return err
	} else if held {
		if cur.Machine != d.Machine() || cur.Owner != b.Owner || cur.RemovedAt == nil {
			return fmt.Errorf("binding %s is here already and is not this machine's to make", b.RecordID)
		}
		return nil // another collector made it a moment ago
	}
	taken, err := takenNames(d, b.Owner)
	if err != nil {
		return err
	}
	b.Archived, b.Name = true, freeName(b.Name, label, taken)
	if b, err = t.s.stamped(b, nil); err != nil {
		return err
	}
	row, err := t.s.rowOf(b.RecordID, b, 0)
	if err != nil {
		return err
	}
	row.RemovedAt = &b.UpdatedAt
	return d.Tx((&bindingSave{s: t.s, id: b.RecordID, b: b, row: &row}).commit)
}

// Clones returns the working copies on this machine whose repositories it has history of.
func (s *Store) Clones() ([]string, error) {
	d, err := s.dbForRead()
	if err != nil || d == nil {
		return nil, err
	}
	dirs, err := d.CommonDirs()
	if err != nil {
		return nil, err
	}
	var out []string
	for _, dir := range dirs {
		// A bare repository may be one this machine's own server keeps, and deletes.
		if filepath.Base(dir) == ".git" {
			out = append(out, filepath.Dir(dir))
		}
	}
	return out, nil
}

// HandOver gives another client of this server every binding of this store's client with
// a round that nobody has confirmed, all of them or none. They have to be off the live
// list. One whose name the other client has used, or gets with another of them, has label,
// the old client's, put behind it.
//
// The new owner's machine has no binding that asked for them, so each is linked to
// itself: under its own id it becomes that machine's.
func (t *Tx) HandOver(to, label string) ([]ArchivedBinding, error) {
	d, err := t.s.dbForWrite()
	if err != nil {
		return nil, err
	}
	waiting, err := d.WaitingRounds(t.s.owner)
	if err != nil {
		return nil, err
	}
	open := make(map[string]bool, len(waiting))
	for _, w := range waiting {
		open[w.BindingID] = true
	}
	rows, err := d.RemovedServed(t.s.owner)
	if err != nil {
		return nil, err
	}
	rows = slices.DeleteFunc(rows, func(row db.Binding) bool { return !open[row.ID] })
	if len(rows) != len(open) {
		return nil, fmt.Errorf("hand over the rounds nobody has: one is of a binding on the live list: %w", db.ErrInvalid)
	}
	taken, err := takenNames(d, to)
	if err != nil {
		return nil, err
	}
	var moved []ArchivedBinding
	err = d.Tx(func(tx *db.Tx) error {
		for _, row := range rows {
			name := freeName(row.Name, label, taken)
			taken[name] = true
			next, err := handedOver(row, to, name)
			if err != nil {
				return err
			}
			if err := tx.ServedHandOver(next, t.s.owner); err != nil {
				return err
			}
			held, err := archivedOf(next)
			if err != nil {
				return err
			}
			moved = append(moved, held)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("hand over the rounds nobody has: %w", err)
	}
	return moved, nil
}

func handedOver(row db.Binding, to, name string) (db.Binding, error) {
	st, err := decodeRow(row)
	if err != nil {
		return db.Binding{}, err
	}
	b := st.b
	b.Owner, b.Name, b.Link = to, name, &RemoteLink{ID: row.ID}
	doc, local, err := splitWith(b, st.version)
	if err != nil {
		return db.Binding{}, err
	}
	row.Owner, row.Name, row.LinkMachine, row.LinkID = to, name, "", row.ID
	row.Doc, row.LocalDoc = string(doc), string(local)
	return row, nil
}

func takenNames(d *db.DB, owner string) (map[string]bool, error) {
	names, err := d.BindingNames(owner)
	if err != nil {
		return nil, err
	}
	taken := make(map[string]bool, len(names))
	for _, name := range names {
		taken[name] = true
	}
	return taken, nil
}

// freeName is name, or when that is taken name with label behind it, cut to what a name
// may be.
func freeName(name, label string, taken map[string]bool) string {
	label = plainLabel(label)
	label = "-" + label[:min(len(label), MaxAgentNameLen/2)]
	next, suffix := name, label
	for n := 2; taken[next]; n++ {
		next = name[:min(len(name), MaxAgentNameLen-len(suffix))] + suffix
		suffix = fmt.Sprintf("%s-%d", label, n)
	}
	return next
}

// plainLabel is label in the letters that the name of a binding or of a file may have.
func plainLabel(label string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_' {
			return r
		}
		return '-'
	}, strings.ToLower(label))
}
