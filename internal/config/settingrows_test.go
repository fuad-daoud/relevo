package config

import (
	"encoding/json"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/fuad-daoud/relevo/internal/db"
)

func candidateNamed(name, model string) string {
	return `{"name":"` + name + `","harness":"claude","provider":"anthropic","model":"` + name + `-` + model + `","roles":["builder"]}`
}

func listOf(items ...string) string { return "[" + strings.Join(items, ",") + "]" }

func mustPut(t *testing.T, s *Store, sec Section, body string) {
	t.Helper()
	if _, err := s.Put(sec, []byte(body)); err != nil {
		t.Fatalf("Put(%s): %v", sec, err)
	}
}

// changedRows is the keys whose row differs between two readings of them all.
func changedRows(before, after map[string]db.Setting) []string {
	var keys []string
	for key, row := range after {
		if !reflect.DeepEqual(before[key], row) {
			keys = append(keys, key)
		}
	}
	return keys
}

func requireChanged(t *testing.T, before, after map[string]db.Setting, want ...string) {
	t.Helper()
	got := changedRows(before, after)
	if len(got) != len(want) {
		t.Fatalf("rows written = %v, want %v", got, want)
	}
	for _, key := range want {
		if !contains(got, key) {
			t.Fatalf("rows written = %v, want %v", got, want)
		}
	}
}

func historyLen(t *testing.T, s *Store) int {
	t.Helper()
	rows, err := s.Log(0)
	if err != nil {
		t.Fatalf("Log: %v", err)
	}
	return len(rows)
}

func candidateOrder(t *testing.T, s *Store, sec Section) []string {
	t.Helper()
	body, _, err := s.Body(sec)
	if err != nil {
		t.Fatalf("Body(%s): %v", sec, err)
	}
	items, err := splits(sec, body)
	if err != nil {
		t.Fatalf("splits(%s): %v", sec, err)
	}
	var names []string
	for _, it := range items {
		names = append(names, it.name)
	}
	return names
}

func requireOrder(t *testing.T, s *Store, sec Section, want ...string) {
	t.Helper()
	if got := candidateOrder(t, s, sec); !reflect.DeepEqual(got, want) {
		t.Errorf("%s = %v, want %v", sec, got, want)
	}
}

func TestEditingOneItemWritesOneRow(t *testing.T) {
	t.Parallel()
	s := openStore(t).As("cli", "edit")
	mustPut(t, s, Candidates, listOf(candidateNamed("a", "one"), candidateNamed("b", "one"), candidateNamed("c", "one")))
	before, lines := settingRows(t, s), historyLen(t, s)

	mustPut(t, s, Candidates, listOf(candidateNamed("a", "one"), candidateNamed("b", "two"), candidateNamed("c", "one")))
	after := settingRows(t, s)
	requireChanged(t, before, after, "candidates/b")
	if got := historyLen(t, s); got != lines+1 {
		t.Errorf("history grew by %d lines, want one", got-lines)
	}
	if after["candidates/b"].Stamp <= before["candidates/b"].Stamp {
		t.Errorf("stamp of the edited item = %v after %v, want a later one", after["candidates/b"].Stamp, before["candidates/b"].Stamp)
	}

	// Saying the same again is no edit: no row, no line, only the counter.
	version, err := s.Version()
	if err != nil {
		t.Fatal(err)
	}
	mustPut(t, s, Candidates, listOf(candidateNamed("a", "one"), candidateNamed("b", "two"), candidateNamed("c", "one")))
	requireChanged(t, after, settingRows(t, s))
	if got := historyLen(t, s); got != lines+1 {
		t.Errorf("an identical write added %d history lines", got-lines-1)
	}
	if now, err := s.Version(); err != nil || now != version+1 {
		t.Errorf("version = %d, %v, want %d", now, err, version+1)
	}
}

// TestAWholeDocumentWritesOnlyWhatChanged pins the same for the write that names
// every section at once, which is what an editor saves.
func TestAWholeDocumentWritesOnlyWhatChanged(t *testing.T) {
	t.Parallel()
	s := openStore(t)
	seedDocConfig(t, s)
	before, lines := settingRows(t, s), historyLen(t, s)

	doc, err := s.mergedDoc()
	if err != nil {
		t.Fatalf("mergedDoc: %v", err)
	}
	doc[Servers] = json.RawMessage(`{"zen":{"url":"https://zen:7778","fingerprint":"sha256:abcd"}}`)
	if _, err := s.As("cli", "config edit").PutDoc(doc); err != nil {
		t.Fatalf("PutDoc: %v", err)
	}
	requireChanged(t, before, settingRows(t, s), "servers/zen")
	if got := historyLen(t, s); got != lines+1 {
		t.Errorf("history grew by %d lines, want one", got-lines)
	}
}

func TestRemovedSettingKeepsItsStamp(t *testing.T) {
	t.Parallel()
	s := openStore(t).As("cli", "edit")
	a, b := candidateNamed("a", "one"), candidateNamed("b", "one")
	mustPut(t, s, Candidates, listOf(a, b))
	edited := settingRows(t, s)["candidates/b"]
	mustPut(t, s, Candidates, listOf(a))

	gone := settingRows(t, s)["candidates/b"]
	if !gone.Removed || gone.Value != nil || gone.Stamp <= edited.Stamp {
		t.Fatalf("row of the removed item = %+v, want no value and a later stamp than its last edit's, %v", gone, edited.Stamp)
	}
	requireOrder(t, s, Candidates, "a")
	items, err := s.Doc().Items()
	if err != nil {
		t.Fatalf("Items: %v", err)
	}
	if _, shown := items["candidates/b"]; shown || len(items) != 1 {
		t.Errorf("Items = %v, want the removed item neither shown nor counted", items)
	}
	if revs, err := s.Log(1); err != nil || strings.Count(string(revs[0].Changes), `"op":"remove"`) != 1 {
		t.Errorf("the removal's history line = %v, %v", revs, err)
	}

	// A later write of the whole section neither touches the removal nor undoes it,
	// also when its writer still held the item.
	mustPut(t, s, Candidates, listOf(candidateNamed("a", "two")))
	stale := s.EditOf(Doc{Candidates: rm(listOf(candidateNamed("a", "two"), b))})
	mustPut(t, stale, Candidates, listOf(candidateNamed("a", "three"), b))
	if got := settingRows(t, s)["candidates/b"]; !reflect.DeepEqual(got, gone) {
		t.Errorf("the removal after later writes = %+v, want %+v", got, gone)
	}
	requireOrder(t, s, Candidates, "a")

	// Adding it again is an edit of its own, and it comes last.
	mustPut(t, s, Candidates, listOf(candidateNamed("a", "three"), b))
	if got := settingRows(t, s)["candidates/b"]; got.Removed || got.Stamp <= gone.Stamp {
		t.Errorf("the item added again = %+v, want it live with a later stamp than %v", got, gone.Stamp)
	}
	requireOrder(t, s, Candidates, "a", "b")
}

// TestAnImportStampsWhatItChanges pins that files a person drops in are an edit of every
// item they change or drop and of no other, so that the import reaches the other machines
// and is not undone by what they hold.
func TestAnImportStampsWhatItChanges(t *testing.T) {
	t.Parallel()
	s := openStore(t)
	a, b := candidateNamed("a", "one"), candidateNamed("b", "one")
	mustPut(t, s.As("cli", "edit"), Candidates, listOf(a, b))
	before := settingRows(t, s)

	importFile(t, s, "candidates.json", listOf(a, candidateNamed("c", "one")))
	after := settingRows(t, s)
	requireChanged(t, before, after, "candidates/b", "candidates/c")
	if got := after["candidates/b"]; !got.Removed || got.Stamp <= before["candidates/b"].Stamp {
		t.Errorf("the dropped item = %+v, want it removed with a later stamp than its last edit's", got)
	}
	if got := after["candidates/c"]; got.Stamp == 0 {
		t.Errorf("the imported item = %+v, want a stamp", got)
	}
}

// TestWhatAMachineIsSetUpWithHasNoStamp pins the writes that are nobody's edit: what is
// there for the first time never outranks an edit made elsewhere. A value that replaces
// one gets a stamp also there, because two values of one stamp would stay different.
func TestWhatAMachineIsSetUpWithHasNoStamp(t *testing.T) {
	t.Parallel()
	s := openStore(t)
	for _, source := range []string{"init", "migration"} {
		mustPut(t, s.As(source, ""), Candidates, listOf(candidateNamed(source, "one")))
		if got := settingRows(t, s)["candidates/"+source]; got.Stamp != 0 {
			t.Errorf("%s: the new item = %+v, want no stamp", source, got)
		}
		mustPut(t, s.As(source, ""), Candidates, listOf(candidateNamed(source, "two")))
		if got := settingRows(t, s)["candidates/"+source]; got.Stamp == 0 {
			t.Errorf("%s: the replaced item = %+v, want a stamp", source, got)
		}
	}
}

// importFile imports as the program does: the label decides whether it is an edit.
func importFile(t *testing.T, s *Store, name, body string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "config")
	writeFile(t, filepath.Join(dir, name), body, 0o644)
	if _, err := s.As("import", "").ImportFiles(dir, revAt); err != nil {
		t.Fatalf("ImportFiles(%s): %v", name, err)
	}
}

// TestRollbackStampsWhatItChanges pins that a rollback is an edit of the items it
// changes and of no other, so it reaches the other machines and drags nothing
// along.
func TestRollbackStampsWhatItChanges(t *testing.T) {
	t.Parallel()
	s := openStore(t).As("cli", "edit")
	a, b := candidateNamed("a", "one"), candidateNamed("b", "one")
	mustPut(t, s, Candidates, listOf(a, b))
	mustPut(t, s, Servers, heldServers)
	target, err := s.Log(1)
	if err != nil {
		t.Fatal(err)
	}
	mustPut(t, s, Candidates, listOf(a, candidateNamed("b", "two"), candidateNamed("c", "one")))
	before, lines := settingRows(t, s), historyLen(t, s)

	if _, err := s.Rollback(target[0].Rev); err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	after := settingRows(t, s)
	requireChanged(t, before, after, "candidates/b", "candidates/c")
	for _, key := range []string{"candidates/b", "candidates/c"} {
		if after[key].Stamp <= before[key].Stamp {
			t.Errorf("stamp of %s = %v after %v, want a later one", key, after[key].Stamp, before[key].Stamp)
		}
	}
	if !after["candidates/c"].Removed {
		t.Error("the item the revision did not hold is still there")
	}
	if got := historyLen(t, s); got != lines+1 {
		t.Errorf("history grew by %d lines, want one", got-lines)
	}
	requireOrder(t, s, Candidates, "a", "b")
}

// TestAListKeepsItsOrder pins the order of the sections that have one, which the
// rows of a table do not.
func TestAListKeepsItsOrder(t *testing.T) {
	t.Parallel()
	s := openStore(t).As("cli", "edit")
	z, a, m := candidateNamed("z", "one"), candidateNamed("a", "one"), candidateNamed("m", "one")
	mustPut(t, s, Candidates, listOf(z, a, m))
	requireOrder(t, s, Candidates, "z", "a", "m")

	before := settingRows(t, s)
	mustPut(t, s, Candidates, listOf(z, a, candidateNamed("k", "one"), m))
	requireOrder(t, s, Candidates, "z", "a", "k", "m")
	after := settingRows(t, s)
	if after["candidates/m"].Stamp != before["candidates/m"].Stamp {
		t.Error("an item that only moved down got a new stamp")
	}
	mustPut(t, s, Candidates, listOf(m, z, a))
	requireOrder(t, s, Candidates, "m", "z", "a")

	// An item that arrives from a peer takes no other's place.
	if err := arrive(s.Doc(), "candidates/b", rm(candidateNamed("b", "one"))); err != nil {
		t.Fatalf("arrive: %v", err)
	}
	if err := arrive(s.Doc(), "candidates/z", rm(candidateNamed("z", "two"))); err != nil {
		t.Fatalf("arrive: %v", err)
	}
	requireOrder(t, s, Candidates, "m", "z", "a", "b")

	account := func(name, dir string) string {
		return `{"name":"` + name + `","harness":"claude","groups":["anthropic"],"config_dir":"` + dir + `"}`
	}
	mustPut(t, s, Accounts, listOf(account("work", "/w"), account("home", "/h"), account("alt", "/a")))
	requireOrder(t, s, Accounts, "work", "home", "alt")
	if err := s.PutLocal(Doc{Accounts: rm(listOf(account("work", "/w"), account("home", "/other"), account("alt", "/a")))}); err != nil {
		t.Fatalf("PutLocal: %v", err)
	}
	requireOrder(t, s, Accounts, "work", "home", "alt")

	const actor = `{"b1":{"shape":"writer","agent":"my-exec","candidates":["z","m","a"]}}`
	mustPut(t, s, Agents, docAgents)
	mustPut(t, s, Actors, actor)
	if body, _, err := s.Body(Actors); err != nil || !strings.Contains(string(body), `["z","m","a"]`) {
		t.Errorf("actors = %s, %v, want the actor's list as written", body, err)
	}
}

// TestAnEmptySectionIsNotAnAbsentOne pins the difference through the rows, which an
// empty section has none of.
func TestAnEmptySectionIsNotAnAbsentOne(t *testing.T) {
	t.Parallel()
	s := openStore(t).As("cli", "edit")
	present := func(sec Section, want bool, wantBody string) {
		t.Helper()
		body, ok, err := s.Body(sec)
		if err != nil || ok != want || string(body) != wantBody {
			t.Errorf("Body(%s) = %q, %v, %v, want %q, %v", sec, body, ok, err, wantBody, want)
		}
	}
	present(Servers, false, "")
	mustPut(t, s, Servers, `{}`)
	present(Servers, true, `{}`)
	mustPut(t, s, Accounts, `[]`)
	present(Accounts, true, `[]`)

	mustPut(t, s, Servers, docServers)
	mustPut(t, s, Servers, `{}`)
	present(Servers, true, `{}`)
	if err := s.Delete(Servers); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	present(Servers, false, "")
	present(Accounts, true, `[]`)
}

// TestRowsOfAnotherShapeAreLeftAlone pins that a row this build has no section for
// is neither read nor removed by the writes of the sections it has.
func TestRowsOfAnotherShapeAreLeftAlone(t *testing.T) {
	t.Parallel()
	s := openStore(t).As("cli", "edit")
	if err := s.db.Tx(func(t *db.Tx) error {
		return putRows(t,
			db.Setting{Key: "later", Value: rm(`{}`)},
			db.Setting{Key: "servers", Value: rm(`{}`)},
			db.Setting{Key: "policy/x", Value: rm(`{}`)})
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	before := settingRows(t, s)
	mustPut(t, s, Servers, docServers)
	mustPut(t, s, Policy, `{"max_switches":1}`)
	requireChanged(t, before, settingRows(t, s), "servers/zen", "policy")
	doc, err := s.Current()
	if err != nil || len(doc) != 2 {
		t.Errorf("Current = %v, %v, want the two sections", doc, err)
	}
}

func TestSplitsRefusesWhatRowsCannotHold(t *testing.T) {
	t.Parallel()
	for name, body := range map[string]string{
		"an item without a name": `[{"harness":"claude"}]`,
		"two of one name":        listOf(candidateNamed("a", "one"), candidateNamed("a", "two")),
		"an item that is text":   `["a"]`,
		"an object for a list":   `{}`,
	} {
		if _, err := splits(Candidates, rm(body)); err == nil {
			t.Errorf("%s: splits = nil, want a refusal", name)
		}
	}
}

// TestAStoredBodyReadsAsItWasWritten pins the bytes of an item: a person reads back
// the command they wrote, and an indented section stays readable.
func TestAStoredBodyReadsAsItWasWritten(t *testing.T) {
	t.Parallel()
	s := openStore(t).As("cli", "edit")
	for sec, body := range map[Section]string{
		Repos:      `{"aaaaaaaa":{"gate":"make build && make check"},"bbbbbbbb":{"gate":"x"}}`,
		Candidates: "[\n  {\n    \"name\": \"a\",\n    \"harness\": \"claude\",\n    \"provider\": \"anthropic\",\n    \"model\": \"m\",\n    \"roles\": [\"builder\"]\n  }\n]\n",
		Servers:    "{\n  \"zen\": {\n    \"url\": \"https://zen:1\",\n    \"fingerprint\": \"sha256:aa\"\n  }\n}\n",
	} {
		mustPut(t, s, sec, body)
		if got, _, err := s.Body(sec); err != nil || string(got) != body {
			t.Errorf("Body(%s) = %q, %v, want %q", sec, got, err, body)
		}
	}
}

// TestAnEditIsDatedWithTheMachineThatMadeIt pins both halves of what decides between
// two edits: an item last edited elsewhere becomes this machine's when it is edited
// or removed here, and stays the other's when it is only written along.
func TestAnEditIsDatedWithTheMachineThatMadeIt(t *testing.T) {
	t.Parallel()
	s := openStore(t).As("cli", "edit")
	mustPut(t, s, Servers, docServers)
	own := settingRows(t, s)["servers/zen"].Machine

	items := []string{candidateNamed("a", "one"), candidateNamed("b", "one"), candidateNamed("c", "one")}
	if err := s.db.Tx(func(t *db.Tx) error {
		var rows []db.Setting
		for i, name := range []string{"a", "b", "c"} {
			rows = append(rows, db.Setting{Key: "candidates/" + name, Value: rm(items[i]), Stamp: 7, Machine: "other", Position: int64(i + 1)})
		}
		return putRows(t, rows...)
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	mustPut(t, s, Candidates, listOf(candidateNamed("a", "two"), items[1]))

	rows := settingRows(t, s)
	for _, key := range []string{"candidates/a", "candidates/c"} {
		if got := rows[key]; got.Machine != own || got.Stamp <= 7 {
			t.Errorf("%s = machine %q, stamp %v, want %q and a later stamp", key, got.Machine, got.Stamp, own)
		}
	}
	if got := rows["candidates/b"]; got.Machine != "other" || got.Stamp != 7 {
		t.Errorf("the untouched item = machine %q, stamp %v, want the other machine's as it was", got.Machine, got.Stamp)
	}
}
