package machinesync

import (
	"errors"
	"os"
	"slices"
	"testing"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/db/dbtest"
)

// breaks takes something of a machine's stores away, and returns what brings it back.
func (m *machine) breaks(what string) (mend func()) {
	m.t.Helper()
	if what == "files" {
		dir := db.FilesDir(m.dir)
		m.must(os.Rename(dir, dir+".away"))
		m.must(os.WriteFile(dir, nil, 0o600))
		return func() {
			m.t.Helper()
			m.must(errors.Join(os.Remove(dir), os.Rename(dir+".away", dir)))
		}
	}
	path := db.SharedPath(m.dir)
	if slices.Contains([]string{"peer", "kv"}, what) {
		path = db.PrivatePath(m.dir)
	}
	raw := dbtest.RawOpen(m.t, path)
	rename := func(from, to string) {
		m.t.Helper()
		// Without it the rename would change what other tables refer to.
		for _, stmt := range []string{`PRAGMA legacy_alter_table = ON`, `ALTER TABLE ` + from + ` RENAME TO ` + to} {
			_, err := raw.Exec(stmt)
			m.must(err)
		}
	}
	rename(what, what+"_away")
	return func() { m.t.Helper(); rename(what+"_away", what) }
}

// TestAStoreThatFailsAtAnyRequestLosesNothing takes a part of the stores of either machine away at
// each request of an exchange in turn, as a full or failing disk does. The exchange may end with an
// error, and once the part is back the next one goes on to the end.
func TestAStoreThatFailsAtAnyRequestLosesNothing(t *testing.T) {
	t.Parallel()
	for _, what := range []string{"entry", "list", "machine", "peer", "kv", "files"} {
		for side, name := range []string{"the one that connects", "the other one"} {
			t.Run(what+" of "+name, func(t *testing.T) {
				t.Parallel()
				failed := 0
				for n, reached := 0, true; reached; n++ {
					laptop, zen := newMachine(t, "laptop"), newMachine(t, "zen")
					laptop.joins(zen)
					laptop.work()
					c, _ := connects(laptop, zen)
					c.mustOnce(t)
					files := laptop.saved()
					for i, m := range []*machine{laptop, zen} {
						m.damage(files[i], false)
						m.must(Want(m, files[i]))
						m.work("more")
					}
					c, w := connects(laptop, zen)
					mend := func() {}
					reached = false
					w.before = func(at int, _ string) bool {
						if at == n {
							reached, mend = true, []*machine{laptop, zen}[side].breaks(what)
						}
						return false
					}
					if err := c.once(t.Context()); err != nil {
						failed++
					}
					mend()
					c, _ = connects(laptop, zen)
					c.mustOnce(t)
					c.mustOnce(t)
					equal(laptop, zen)
					for _, m := range []*machine{laptop, zen} {
						if m.oldCopy() || len(m.wanted()) > 0 {
							t.Fatalf("at request %d: %s is an old copy %t and still wants %v", n, m.name, m.oldCopy(), m.wanted())
						}
					}
					if n > 60 {
						t.Fatal("the exchange never ends")
					}
				}
				if failed == 0 {
					t.Errorf("no exchange failed without %s", what)
				}
			})
		}
	}
}
