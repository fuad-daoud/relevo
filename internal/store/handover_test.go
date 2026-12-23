package store

import (
	"errors"
	"slices"
	"testing"

	"github.com/fuad-daoud/relevo/internal/db"
)

func TestFreeNameIsAValidNameThatNobodyHas(t *testing.T) {
	long := "a-name-that-is-as-long-as-it-may"
	taken := map[string]bool{"api": true, "web": true, "web-laptop": true, "web-laptop-2": true, "b": true, long: true}
	for _, c := range []struct{ name, label, want string }{
		{"free", "laptop", "free"},
		{"api", "laptop", "api-laptop"},
		{"web", "laptop", "web-laptop-3"},
		{"api", "Fuad's laptop, ü", "api-fuad-s-laptop---"},
		{"b", "a label that is far too long for a name", "b-a-label-that-is-"},
		{long, "laptop", "a-name-that-is-as-long-as-laptop"},
	} {
		got := freeName(c.name, c.label, taken)
		if got != c.want || taken[got] || ValidName(got) != nil {
			t.Errorf("freeName(%q, %q) = %q (%v), want %q", c.name, c.label, got, ValidName(got), c.want)
		}
	}
}

// TestHandOverIsAllOrNothing has a binding that cannot be read beside one that can, and
// then one that came back to the live list: neither is given away. A third one has the name
// of the first, and no two get the same name, by which their new client could show only one.
func TestHandOverIsAllOrNothing(t *testing.T) {
	s, b, id := servedWebshop(t)
	handOver := func() (moved []ArchivedBinding, err error) {
		err = s.WithLock(func(tx *Tx) error {
			moved, err = tx.HandOver("c2", "laptop")
			return err
		})
		return moved, err
	}
	if moved, err := handOver(); !errors.Is(err, db.ErrInvalid) || moved != nil {
		t.Errorf("a live binding: %+v, %v, want ErrInvalid", moved, err)
	}
	if _, err := s.Archive("webshop"); err != nil {
		t.Fatal(err)
	}
	other := b
	other.Name, other.RecordID = "later", ""
	save(t, s, other)
	later := bindingRow(t, s, "later")
	if _, err := s.Archive("later"); err != nil {
		t.Fatal(err)
	}
	other.Name = b.Name
	save(t, s, other)
	if _, err := s.Archive(b.Name); err != nil {
		t.Fatal(err)
	}
	put := func(doc string) {
		t.Helper()
		row := later
		row.Doc = doc
		if err := testDB(t, s).Tx(func(tx *db.Tx) error { return tx.BindingSave(db.BindingWrite{Binding: row}) }); err != nil {
			t.Fatal(err)
		}
	}
	put("{")
	if moved, err := handOver(); err == nil || moved != nil {
		t.Errorf("one that cannot be read: %+v, %v, want an error", moved, err)
	}
	if held, err := s.Copy(id); err != nil || held.Binding.Owner != "c1" {
		t.Errorf("the other one is %s's, %v, want it still c1's", held.Binding.Owner, err)
	}
	put(later.Doc)
	moved, err := handOver()
	if err != nil {
		t.Fatal(err)
	}
	s.owner = "c2"
	var names []string
	for _, m := range moved {
		names = append(names, m.Binding.Name)
		if r, err := settledRound(s, m.RecordID, 1); err != nil || len(r.Files) == 0 && m.RecordID == id || m.Binding.Link.ID != m.RecordID {
			t.Errorf("round 1 of %s for its new client = %+v, %v", m.Binding.Name, r, err)
		}
	}
	if want := []string{"webshop", "later", "webshop-laptop"}; !slices.Equal(names, want) {
		t.Errorf("HandOver names them %v, want %v", names, want)
	}
}

// TestABindingMadeToCollectGetsAFreeName has a live and a removed binding of its name: the
// first would hide it from whoever asks by that name, and it would hide the second.
func TestABindingMadeToCollectGetsAFreeName(t *testing.T) {
	s := newStore(t)
	for _, name := range []string{"gone", "live"} {
		save(t, s, newBinding(name, t.TempDir()))
	}
	if _, err := s.Archive("gone"); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"free": "free", "gone": "gone-zen", "live": "live-zen"} {
		id := "01" + name
		if err := s.WithLock(func(tx *Tx) error {
			return tx.SaveRemoved(Binding{RecordID: id, Name: name, CWD: t.TempDir(), State: StateDone, Round: 1}, "zen")
		}); err != nil {
			t.Fatal(err)
		}
		if held, ok, err := s.Removed(want); err != nil || !ok || held.RecordID != id || held.Binding.Name != want {
			t.Errorf("under %q is %+v, %v, %v, want %s", want, held, ok, err, id)
		}
	}
}
