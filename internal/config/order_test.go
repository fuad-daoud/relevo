package config

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"testing"

	"github.com/fuad-daoud/relevo/internal/db"
)

func TestArranged(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ order, names, want []string }{
		{nil, []string{"b", "a"}, []string{"a", "b"}},
		{[]string{"m", "a"}, []string{"a", "m"}, []string{"m", "a"}},
		{[]string{"m", "gone", "a", "m"}, []string{"z", "a", "c", "m"}, []string{"m", "a", "c", "z"}},
		{[]string{"m"}, nil, []string{}},
	} {
		if got := arranged(c.order, c.names); !slices.Equal(got, c.want) {
			t.Errorf("arranged(%v, %v) = %v, want %v", c.order, c.names, got, c.want)
		}
	}
}

// requireOrderRow checks the stored order of candidates, and returns its row.
func requireOrderRow(t *testing.T, s *Store, want string) db.Setting {
	t.Helper()
	row := settingRows(t, s)["order/candidates"]
	if string(row.Value) != want {
		t.Fatalf("the order = %s, want %s", row.Value, want)
	}
	return row
}

// TestTheOrderOfAListIsAnItemOfItsOwn pins when the order is written: when the list stands
// in another one than every machine would put it in by itself, and then alone. A pure move
// is an edit with its own stamp and changes no candidate's.
func TestTheOrderOfAListIsAnItemOfItsOwn(t *testing.T) {
	t.Parallel()
	s := openStore(t).As("cli", "edit")
	a, b, c, d := candidateNamed("a", "one"), candidateNamed("b", "one"), candidateNamed("c", "one"), candidateNamed("d", "one")
	mustPut(t, s, Candidates, listOf(a, b, c))
	requireOrderRow(t, s, "")

	before := settingRows(t, s)
	mustPut(t, s, Candidates, listOf(c, a, b))
	first := requireOrderRow(t, s, `["c","a","b"]`)
	if first.Stamp == 0 {
		t.Error("a move has no stamp")
	}
	for key, row := range settingRows(t, s) {
		if key != "order/candidates" && row.Stamp != before[key].Stamp {
			t.Errorf("the move gave %s a new stamp", key)
		}
	}

	// None of these says anything new about the order.
	mustPut(t, s, Candidates, listOf(c, a, b, d))
	mustPut(t, s, Candidates, listOf(c, b, d))
	mustPut(t, s, Candidates, listOf(candidateNamed("c", "two"), b, d))
	if got := requireOrderRow(t, s, `["c","a","b"]`); got.Stamp != first.Stamp {
		t.Error("an edit that moved nothing wrote the order")
	}
	mustPut(t, s, Candidates, listOf(a, candidateNamed("c", "two"), b, d))
	if got := requireOrderRow(t, s, `["a","c","b","d"]`); got.Stamp <= first.Stamp {
		t.Error("the second move has no later stamp")
	}
	requireOrder(t, s, Candidates, "a", "c", "b", "d")

	const work = `{"name":"work","harness":"claude","groups":["anthropic"],"config_dir":"/w"}`
	const home = `{"name":"home","harness":"claude","groups":["anthropic"],"config_dir":"/h"}`
	mustPut(t, s, Accounts, listOf(work, home))
	if got := settingRows(t, s)["order/accounts"]; string(got.Value) != `["work","home"]` || got.Stamp == 0 {
		t.Errorf("the order of the accounts = %+v", got)
	}
}

// TestAnArrivingItemIsPutInOrder pins that an item from another machine goes where every
// machine puts it and is no edit of the order.
func TestAnArrivingItemIsPutInOrder(t *testing.T) {
	t.Parallel()
	s := openStore(t).As("cli", "edit")
	mustPut(t, s, Candidates, listOf(candidateNamed("z", "one"), candidateNamed("m", "one")))
	order := requireOrderRow(t, s, `["z","m"]`)
	for _, name := range []string{"k", "b"} {
		if err := arrive(s.Doc(), "candidates/"+name, rm(candidateNamed(name, "one"))); err != nil {
			t.Fatalf("arrive: %v", err)
		}
	}
	requireOrder(t, s, Candidates, "z", "m", "b", "k")
	if got := requireOrderRow(t, s, `["z","m"]`); got.Stamp != order.Stamp {
		t.Error("an arriving item wrote the order")
	}
}

// TestNoteOrders pins the store that was filled row by row: the order its places give is
// written once, as nobody's edit, and only where it is not the one by name.
func TestNoteOrders(t *testing.T) {
	t.Parallel()
	s := openStore(t)
	if err := s.db.Tx(func(tx *db.Tx) error {
		return putRows(tx,
			db.Setting{Key: "candidates/b", Value: rm(candidateNamed("b", "one")), Position: 1, Stamp: 3},
			db.Setting{Key: "candidates/a", Value: rm(candidateNamed("a", "one")), Position: 2, Stamp: 3},
			db.Setting{Key: "accounts/x", Value: rm(`{"name":"x","harness":"claude","groups":["anthropic"],"config_dir":"/x"}`), Position: 1, Stamp: 3})
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	for range 2 {
		if err := s.NoteOrders(); err != nil {
			t.Fatalf("NoteOrders: %v", err)
		}
		if got := requireOrderRow(t, s, `["b","a"]`); got.Stamp != 0 {
			t.Errorf("the order has the stamp %d, want none", got.Stamp)
		}
		if _, ok := settingRows(t, s)["order/accounts"]; ok {
			t.Error("an order that says nothing was written")
		}
	}
	// What is written holds, also against the places.
	mustPut(t, s.As("cli", "edit"), Candidates, listOf(candidateNamed("a", "one"), candidateNamed("b", "one")))
	if err := s.NoteOrders(); err != nil {
		t.Fatalf("NoteOrders: %v", err)
	}
	requireOrderRow(t, s, `["a","b"]`)
}

// TestAnOrderThatCannotBeReadRefusesTheEdit pins that such a row is an error and is not
// written over.
func TestAnOrderThatCannotBeReadRefusesTheEdit(t *testing.T) {
	t.Parallel()
	s := openStore(t).As("cli", "edit")
	if err := s.db.Tx(func(tx *db.Tx) error {
		return putRows(tx, db.Setting{Key: "order/candidates", Value: json.RawMessage(`{}`)})
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if _, err := s.Put(Candidates, []byte(listOf(candidateNamed("a", "one")))); err == nil {
		t.Error("Put returned no error")
	}
	if rows := settingRows(t, s); len(rows) != 1 {
		t.Errorf("rows = %v, want nothing written", rows)
	}
}

// TestARollbackAndAnImportMoveTheOrder pins that both are edits of the order too.
func TestARollbackAndAnImportMoveTheOrder(t *testing.T) {
	t.Parallel()
	s := openStore(t).As("cli", "edit")
	a, b := candidateNamed("a", "one"), candidateNamed("b", "one")
	mustPut(t, s, Candidates, listOf(b, a))
	target, err := s.Log(1)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "config")
	writeFile(t, filepath.Join(dir, "candidates.json"), listOf(a, b), 0o644)
	if _, err := s.ImportFiles(dir, revAt); err != nil {
		t.Fatalf("ImportFiles: %v", err)
	}
	imported := requireOrderRow(t, s, `["a","b"]`)
	if _, err := s.Rollback(target[0].Rev); err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	if got := requireOrderRow(t, s, `["b","a"]`); imported.Stamp == 0 || got.Stamp <= imported.Stamp {
		t.Errorf("stamps = %v then %v, want each later than the last", imported.Stamp, got.Stamp)
	}
}

// bring gives to every candidate of from that it has not or has an older edit of, the way
// another machine's edits arrive.
func bring(t *testing.T, from, to *Store) {
	t.Helper()
	held := settingRows(t, to)
	for key, row := range settingRows(t, from) {
		if held[key].Stamp >= row.Stamp {
			continue
		}
		if sec, _, ok := rowKey(key); !ok || sec != Candidates {
			t.Fatalf("%s is no candidate", key)
		}
		if err := arrive(to.Doc(), key, row.Value); err != nil {
			t.Fatalf("arrive: %v", err)
		}
	}
}

func candidatesNamed(names ...string) string {
	values := make([]string, len(names))
	for i, name := range names {
		values[i] = candidateNamed(name, "one")
	}
	return listOf(values...)
}

// TestTwoMachinesThatAddAnItemEndUpWithOneOrder: where the order is the one by name nobody
// wrote it, and an item that is added to it on each of two machines is put in the same place
// on both.
func TestTwoMachinesThatAddAnItemEndUpWithOneOrder(t *testing.T) {
	t.Parallel()
	x, y := openStore(t).As("cli", "edit"), openStore(t).As("cli", "edit")
	mustPut(t, x, Candidates, candidatesNamed("a", "b"))
	bring(t, x, y)
	mustPut(t, x, Candidates, candidatesNamed("a", "b", "n"))
	mustPut(t, y, Candidates, candidatesNamed("a", "b", "m"))
	bring(t, x, y)
	bring(t, y, x)
	for _, s := range []*Store{x, y} {
		requireOrder(t, s, Candidates, "a", "b", "m", "n")
		requireOrderRow(t, s, "")
	}
}

// TestAnyOrderButTheOneByNameIsWritten: also where the items stand out of order already and
// nobody wrote that down, so that an edit of one of them tells the other machines.
func TestAnyOrderButTheOneByNameIsWritten(t *testing.T) {
	t.Parallel()
	s := openStore(t).As("cli", "edit")
	if err := s.db.Tx(func(tx *db.Tx) error {
		return putRows(tx,
			db.Setting{Key: "candidates/a", Value: rm(candidateNamed("a", "one")), Position: 1, Stamp: 3},
			db.Setting{Key: "candidates/c", Value: rm(candidateNamed("c", "one")), Position: 2, Stamp: 3},
			db.Setting{Key: "candidates/b", Value: rm(candidateNamed("b", "one")), Position: 3, Stamp: 3})
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	mustPut(t, s, Candidates, listOf(candidateNamed("a", "one"), candidateNamed("c", "two"), candidateNamed("b", "one")))
	requireOrderRow(t, s, `["a","c","b"]`)
}
