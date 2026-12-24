package machinesync

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/fuad-daoud/relevo/internal/convert"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/installation"
)

// renewed makes the machine on data a new one, as `relevo machine renew` does, and returns it.
func (m *machine) renewed() (is *machine, folder string) {
	m.t.Helper()
	root := filepath.Join(m.t.TempDir(), "relevo")
	m.close()
	m.must(os.CopyFS(db.StoresDir(root), os.DirFS(m.dir)))
	identity, err := json.Marshal(installation.Installation{ID: m.id(), Label: m.name})
	m.must(err)
	m.must(os.WriteFile(filepath.Join(root, installation.FileName), identity, 0o600))
	done, err := convert.Renew(context.Background(), convert.Options{Root: root},
		convert.Renewal{Ready: func(context.Context) error { return nil }})
	m.must(err)
	if done.OldID != m.id() || done.Name != m.name {
		m.t.Fatalf("renewed %+v, want what was %s", done, m.id())
	}
	// The fixture makes the id of a machine from its name.
	name, ok := strings.CutPrefix(done.ID, "01")
	if !ok {
		m.t.Fatalf("the new id is %s", done.ID)
	}
	is = machineAt(m.t, name, db.StoresDir(root))
	is.now, is.labels = m.now, m.labels
	return is, done.Folder
}

// TestAnOldCopyBecomesANewMachineAndHasEverything restores a machine from a backup, which its
// peer refuses. As a new one it gets everything the peer has, what the old one did after the
// backup too. What nobody else had is in the folder that was set aside.
func TestAnOldCopyBecomesANewMachineAndHasEverything(t *testing.T) {
	t.Parallel()
	original, zen := newPair(t)
	original.works("before", 2)
	zen.works("there", 1)
	exchange(original, zen)
	data := original.copyOf()
	original.works("after", 2)
	exchange(original, zen)
	data.works("alone", 1)
	refusesToMeet(data, zen)

	laptop, folder := data.renewed()
	if laptop.own().PublicKey == original.own().PublicKey {
		t.Fatal("the new machine has the old key")
	}
	zen.removes(original.id())
	pair(laptop, zen)
	exchange(laptop, zen)
	laptop.works("again", 1)
	exchange(laptop, zen)
	equal(laptop, zen)
	if laptop.oldCopy() || zen.oldCopy() {
		t.Error("one of them is an old copy")
	}
	bindings := func(d *db.DB) (out []string) {
		if err := d.QueryReadOnly(context.Background(), `SELECT name FROM binding ORDER BY name`, func(_ []string, v []any) error {
			name, _ := v[0].(string)
			out = append(out, name)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return out
	}
	if got, want := bindings(laptop.db), []string{"after0", "after1", "again0", "before0", "before1", "there0"}; !slices.Equal(got, want) {
		t.Errorf("the new machine has %v, want %v", got, want)
	}
	aside, err := db.Open(folder, db.Options{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = aside.Close() }() // it was only read
	if got := bindings(aside); !slices.Contains(got, "alone0") {
		t.Errorf("set aside are %v, without what only the old copy had", got)
	}
}

// TestAMachineWithoutItsKeyBecomesANewOne is one whose key is gone, and one that was removed:
// neither can come back, and each does as another machine.
func TestAMachineWithoutItsKeyBecomesANewOne(t *testing.T) {
	t.Parallel()
	for name, spoil := range map[string]func(laptop, zen *machine){
		"key gone": func(laptop, _ *machine) {
			laptop.must(db.SecretStore{DB: laptop.db}.SecretDelete(db.ClientKey))
			laptop.close()
			laptop.open()
			if lost, err := laptop.db.KeyLost(); err != nil || !lost {
				laptop.t.Fatalf("KeyLost = %v, %v", lost, err)
			}
		},
		"removed": func(laptop, zen *machine) { zen.removes(laptop.id()) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			laptop, zen := newPair(t)
			laptop.works("a", 1)
			exchange(laptop, zen)
			key := laptop.own().PublicKey
			spoil(laptop, zen)
			is, _ := laptop.renewed()
			zen.removes(laptop.id())
			pair(is, zen)
			exchange(is, zen)
			equal(is, zen)
			err := zen.db.Tx(func(tx *db.Tx) error { return tx.MayKnow(laptop.id(), key) })
			if !errors.Is(err, db.ErrInvalid) {
				t.Errorf("the old machine is taken again: %v", err)
			}
		})
	}
}
