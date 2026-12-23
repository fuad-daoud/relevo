package db

import (
	"context"
	"fmt"
)

// HandedOver returns the bindings of every client that were another one's first. Each is
// linked to itself.
func (d *DB) HandedOver() ([]Binding, error) {
	return d.listBindings("bindings handed over", machineScope+` AND owner <> '' AND link_id = id`, d.machine)
}

// BindingNames returns the name of every binding of owner, live or not.
func (d *DB) BindingNames(owner string) ([]string, error) {
	rows, err := d.sqlDB.QueryContext(context.Background(), `SELECT DISTINCT name FROM binding WHERE `+machineScope+` AND owner = ?`, d.machine, owner)
	if err != nil {
		return nil, fmt.Errorf("db: binding names: %w", mapBusy(err))
	}
	names, err := collectRows(rows, scanString)
	if err != nil {
		return nil, fmt.Errorf("db: binding names: %w", mapBusy(err))
	}
	return names, nil
}

// ServedHandOver gives a binding of from to another client, with its rounds: b is the row
// with its new owner, name, documents and link. It is refused while the binding is on the
// live list, as its directory and its runners are the old client's, and when nothing of it
// waits to be collected.
func (t *Tx) ServedHandOver(b Binding, from string) error {
	res, err := t.exec(`UPDATE binding SET owner = ?2, name = ?3, doc = ?4, local_doc = ?5, link_machine = ?6, link_id = ?7
		WHERE id = ?1 AND machine = ?8 AND owner = ?9 AND owner <> '' AND removed_at IS NOT NULL
			AND EXISTS (SELECT 1 FROM served_round WHERE binding_id = ?1 AND confirmed_at IS NULL)`,
		b.ID, b.Owner, b.Name, b.Doc, localDocOf(b), b.LinkMachine, b.LinkID, t.machine, from)
	if err != nil {
		return fmt.Errorf("db: hand over binding %s: %w", b.ID, mapBusy(err))
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return fmt.Errorf("db: hand over binding %s: it changed meanwhile, or is in use: %w", b.ID, ErrInvalid)
	}
	if _, err := t.exec(`UPDATE round SET owner = ?, binding_name = ? WHERE binding_id = ?`, b.Owner, b.Name, b.ID); err != nil {
		return fmt.Errorf("db: hand over the rounds of %s: %w", b.ID, mapBusy(err))
	}
	return nil
}
