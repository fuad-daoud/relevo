package db

import (
	"maps"
	"path/filepath"
	"slices"
	"testing"

	"github.com/fuad-daoud/relevo/internal/entry"
)

// TestBindingsOfOtherMachinesAreListedApart lists the live ones of the others, and counts those
// that the list of their machine, once it is here, does not have.
func TestBindingsOfOtherMachinesAreListedApart(t *testing.T) {
	a, b := openTwoMachines(t, filepath.Join(t.TempDir(), "stores"))
	inTx(t, b, func(tx *Tx) error { return tx.InstallationTouch(b.Machine(), "laptop", repoSeenAt) })
	saveBinding(t, a, newTestBinding("own", repoSeenAt))
	gone, served := newTestBinding("gone", repoSeenAt), newTestBinding("served", repoSeenAt)
	gone.RemovedAt, served.Owner = &repoSeenAt, "abcdef0123456789"
	for _, v := range []Binding{newTestBinding("api", repoSeenAt), newTestBinding("web", repoSeenAt), gone, served} {
		saveBinding(t, b, v)
	}
	listed := func(want ...string) {
		t.Helper()
		if got, err := a.OtherMachinesBindings(); err != nil || !slices.Equal(bindingNames(got), want) {
			t.Errorf("OtherMachinesBindings = %v, %v, want %v", bindingNames(got), err, want)
		}
	}
	untold := func(want map[string]int) {
		t.Helper()
		if got, err := a.UntoldBindings(); err != nil || !maps.Equal(got, want) {
			t.Errorf("UntoldBindings = %v, %v, want %v", got, err, want)
		}
	}
	exec := func(stmt string, args ...any) {
		t.Helper()
		if _, err := a.sqlDB.Exec(stmt, args...); err != nil {
			t.Fatal(err)
		}
	}
	listed("api", "web")
	untold(map[string]int{})
	for _, id := range []string{"x", "y"} {
		exec(`INSERT INTO binding (id, machine, name, state, round, created_at, doc, updated_at) VALUES (?1, '01OLD', ?1, 'done', 1, '2026-12-01T08:00:00.000Z', '{}', '2026-12-01T08:00:00.000Z')`, id)
	}
	untold(map[string]int{})
	exec(`INSERT INTO list (id, machine, public_key) VALUES ('01LIST', '01OLD', 'k')`)
	untold(map[string]int{"01OLD": 2})
	exec(`INSERT INTO entry (list, number, at, kind, key, value, files, hash, signature, applied)
		VALUES ('01LIST', 1, '2026-12-01T08:00:00.000Z', ?, 'x', x'00', '[]', x'00', x'00', 1)`, string(entry.KindBinding))
	untold(map[string]int{"01OLD": 1})
	exec(`DELETE FROM entry WHERE list = '01LIST'`)
	listed("api", "web", "x", "y")
	exec(`UPDATE machine SET removed_at = '2026-12-01T08:00:00.000Z' WHERE id = ?`, b.Machine())
	listed("x", "y")

	exec(`ALTER TABLE binding RENAME TO broken`)
	if _, err := a.OtherMachinesBindings(); err == nil {
		t.Error("without a table the list says nothing")
	}
	if _, err := a.UntoldBindings(); err == nil {
		t.Error("without a table the count says nothing")
	}
	if _, err := a.UncollectedCopies(); err == nil {
		t.Error("without a table no round counts as collected")
	}
	exec(`ALTER TABLE broken RENAME TO binding`)
}
