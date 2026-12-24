// Package storetest builds stores whose database closes when the test ends. A
// store opens its database on the first write and keeps it for the store's
// life, so a test that drops its store without Close holds the engine's page
// cache and file handles until the test binary exits.
package storetest

import (
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/db/dbtest"
	"github.com/fuad-daoud/relevo/internal/store"
)

// New returns a store over a fresh temp directory, closed by t's cleanup.
func New(t testing.TB) *store.Store {
	t.Helper()
	return At(t, t.TempDir())
}

// At returns a store over root, closed by t's cleanup. The close is
// registered after any cleanup t already holds, so it runs before them --
// before t.TempDir removes the directory it was called for.
func At(t testing.TB, root string) *store.Store {
	t.Helper()
	st := store.New(root)
	t.Cleanup(func() { _ = st.Close() })
	return st
}

// GiveAway makes a binding of s another machine's, with no more than this machine would
// hold of one that came from there, and returns its id. label names the machine in the
// list of them; with none it is known by its id alone.
func GiveAway(t testing.TB, s *store.Store, name, machine, label string) string {
	t.Helper()
	d, err := s.DB()
	if err != nil {
		t.Fatalf("give %s away: %v", name, err)
	}
	row, ok, err := d.LiveBinding(s.Owner(), name)
	if err != nil || !ok {
		t.Fatalf("give %s away: found %v, %v", name, ok, err)
	}
	if label != "" {
		if err := d.Tx(func(tx *db.Tx) error { return tx.InstallationTouch(machine, label, time.Now()) }); err != nil {
			t.Fatalf("name the machine %s: %v", label, err)
		}
	}
	raw := dbtest.RawOpen(t, db.SharedPath(d.Dir()))
	for _, stmt := range []string{
		`UPDATE binding SET machine = ?, cwd = '', local_doc = '{}' WHERE id = ?`,
		`UPDATE round SET machine = ? WHERE binding_id = ?`,
	} {
		if _, err := raw.Exec(stmt, machine, row.ID); err != nil {
			t.Fatalf("give %s away: %v", name, err)
		}
	}
	if _, err := raw.Exec(`UPDATE event SET path = NULL, confirmed = 0, delivered_at = NULL, route = NULL, admitted_at = NULL WHERE binding_id = ?`, row.ID); err != nil {
		t.Fatalf("give %s away: %v", name, err)
	}
	if err := d.LiveDelete(row.ID); err != nil {
		t.Fatalf("give %s away: %v", name, err)
	}
	return row.ID
}

// PutDoc saves doc as owner's live binding name, as it stands: a shape that no save of
// this relevo writes.
func PutDoc(t testing.TB, d *db.DB, owner, name, doc string) {
	t.Helper()
	row, ok, err := d.LiveBinding(owner, name)
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	if !ok {
		row = db.Binding{ID: db.NewID(), Owner: owner, Name: name, State: "active", Round: 1, CreatedAt: time.Now()}
	}
	row.Doc, row.LocalDoc = doc, "{}"
	if err := d.Tx(func(tx *db.Tx) error { return tx.BindingSave(db.BindingWrite{Binding: row}) }); err != nil {
		t.Fatalf("save %s: %v", name, err)
	}
}

// Archived returns the names of the bindings s archived, the first one first.
func Archived(t testing.TB, s *store.Store) []string {
	t.Helper()
	d, err := s.DB()
	if err != nil {
		t.Fatalf("archived bindings: %v", err)
	}
	rows, err := dbtest.RawOpen(t, db.SharedPath(d.Dir())).Query(
		`SELECT name FROM binding WHERE owner = ? AND removed_at IS NOT NULL AND json_extract(doc, '$.archived') ORDER BY removed_at, name`, s.Owner())
	if err != nil {
		t.Fatalf("archived bindings: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("archived bindings: %v", err)
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("archived bindings: %v", err)
	}
	return names
}
