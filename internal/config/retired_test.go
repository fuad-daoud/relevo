package config

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/synclog"
)

const (
	retiredThemes = `{"blueprint":{"bg":"#0b1220"},"cockpit":{"bg":"#0f1115"}}`
	retiredRepos  = `{"` + reposTestKey + `":{"name":"laptop","gate":"make check","board_theme":"midnight"}}`
)

// storeRaw writes section bodies as rows, past the checks a write through the
// store makes, which is how an install already holding them reads.
func storeRaw(t *testing.T, s *Store, rows map[string]string) {
	t.Helper()
	if err := s.db.Tx(func(tx *db.Tx) error {
		for _, name := range slices.Sorted(maps.Keys(rows)) {
			if err := tx.ConfigPut(name, []byte(rows[name]), revAt); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("store raw rows: %v", err)
	}
}

func storedRow(t *testing.T, s *Store, name string) string {
	t.Helper()
	body, _, err := s.db.ConfigGet(name)
	if err != nil {
		t.Fatalf("ConfigGet(%s): %v", name, err)
	}
	return string(body)
}

// TestStoredRetiredSectionIsIgnored pins the reads of an install whose database
// holds the section, whatever its body: the config loads, the document leaves it
// out, a write records and rolls back beside it, and the row is never touched.
func TestStoredRetiredSectionIsIgnored(t *testing.T) {
	t.Parallel()

	for _, body := range []string{retiredThemes, `null`, `["not a palette"]`} {
		s := openStore(t).WithClock(atTime(revAt))
		storeRaw(t, s, map[string]string{"themes": body, "policy": `{"max_switches":1}`})

		if _, err := s.Load(); err != nil {
			t.Fatalf("Load over themes %s: %v", body, err)
		}
		doc, err := s.Current()
		if err != nil {
			t.Fatalf("Current: %v", err)
		}
		if got := slices.Collect(maps.Keys(doc)); !slices.Equal(got, []Section{Policy}) {
			t.Errorf("Current holds %v, want the policy alone", got)
		}

		if _, err := s.As("cli", "").Put(Policy, []byte(`{"max_switches":2}`)); err != nil {
			t.Fatalf("Put beside themes %s: %v", body, err)
		}
		rows, err := s.Log(0)
		if err != nil || len(rows) != 2 {
			t.Fatalf("Log = %d rows, %v; want the write over its baseline", len(rows), err)
		}
		if _, err := s.Rollback(rows[1].Rev); err != nil {
			t.Fatalf("Rollback to the baseline: %v", err)
		}
		L, err := s.Load()
		if err != nil {
			t.Fatalf("Load after the rollback: %v", err)
		}
		if got := L.Policy.MaxSwitches; got == nil || *got != 1 {
			t.Errorf("max_switches = %v after the rollback, want 1", got)
		}
		if got := storedRow(t, s, "themes"); got != body {
			t.Errorf("themes row = %s, want %s untouched", got, body)
		}
	}
}

// TestRetiredSectionAloneEarnsNoBaseline pins that a database holding nothing but
// the section counts as empty: its first write has no config to roll back to.
func TestRetiredSectionAloneEarnsNoBaseline(t *testing.T) {
	t.Parallel()

	s := openStore(t).WithClock(atTime(revAt))
	storeRaw(t, s, map[string]string{"themes": retiredThemes})
	if _, err := s.As("cli", "").Put(Policy, []byte(`{"max_switches":1}`)); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if got := revisionCount(t, s); got != 1 {
		t.Errorf("revisions = %d, want the write alone", got)
	}
}

// TestRetiredRepoFieldIsSkipped pins that an entry holding the field keeps every
// other one, whatever the field's value is, and that it is gone from the entry the
// next write encodes.
func TestRetiredRepoFieldIsSkipped(t *testing.T) {
	t.Parallel()

	s := openStore(t)
	storeRaw(t, s, map[string]string{"repos": retiredRepos})
	L, err := s.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	want := RepoEntry{Name: "laptop", Gate: "make check"}
	if got := L.Repos[reposTestKey]; got != want {
		t.Errorf("entry = %+v, want %+v", got, want)
	}
	encoded, err := EncodeRepos(L.Repos)
	if err != nil {
		t.Fatalf("EncodeRepos: %v", err)
	}
	if strings.Contains(string(encoded), "board_theme") {
		t.Errorf("encoded = %s, want no board_theme", encoded)
	}

	got, err := ParseRepos([]byte(`{"a":{"board_theme":{"nested":1},"gate":"x"},"b":{"board_theme":"only"}}`))
	if err != nil {
		t.Fatalf("ParseRepos: %v", err)
	}
	if want := map[string]RepoEntry{"a": {Gate: "x"}}; !maps.Equal(got, want) {
		t.Errorf("ParseRepos = %+v, want %+v", got, want)
	}
}

// TestImportSkipsRetiredNames pins that a document exported with the retired names
// imports: its other sections land and the section stores nothing, while a section
// nobody ever had still refuses the whole document.
func TestImportSkipsRetiredNames(t *testing.T) {
	t.Parallel()

	s := openStore(t)
	doc := func() Doc {
		return Doc{"themes": json.RawMessage(retiredThemes), Policy: json.RawMessage(`{"max_switches":3}`), Repos: json.RawMessage(retiredRepos)}
	}
	if _, err := s.As("cli", "config import").PutDoc(doc()); err != nil {
		t.Fatalf("PutDoc: %v", err)
	}
	L, err := s.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := L.Policy.MaxSwitches; got == nil || *got != 3 {
		t.Errorf("max_switches = %v, want the imported 3", got)
	}
	if got := L.Repos[reposTestKey].Gate; got != "make check" {
		t.Errorf("gate = %q, want the imported one", got)
	}
	if got := storedRow(t, s, "themes"); got != "" {
		t.Errorf("themes row = %s, want nothing stored", got)
	}

	unknown := doc()
	unknown["themez"] = json.RawMessage(`{}`)
	if _, err := s.PutDoc(unknown); err == nil || !strings.Contains(err.Error(), `"themez"`) {
		t.Errorf("PutDoc with an unknown section = %v, want it refused by name", err)
	}
	if _, err := s.Put("themes", []byte(retiredThemes)); err == nil {
		t.Error("Put(themes) stored a retired section, want a refusal")
	}
}

// TestRollbackSkipsRetiredNames pins a rollback to a revision whose snapshot holds
// them: the rest of the snapshot is restored, and a snapshot that differs from the
// stored config by the section alone has nothing to restore.
func TestRollbackSkipsRetiredNames(t *testing.T) {
	t.Parallel()

	s := openStore(t).WithClock(atTime(revAt))
	old := `{"policy":{"max_switches":1},"repos":` + retiredRepos + `,"themes":` + retiredThemes + `}`
	if err := s.db.Tx(func(tx *db.Tx) error {
		_, err := tx.RevisionInsert(db.RevisionRow{At: revAt, Source: "cli", Version: 1, Changes: []byte(`[{"path":"themes","op":"add"}]`), Snapshot: []byte(old)})
		return err
	}); err != nil {
		t.Fatalf("RevisionInsert: %v", err)
	}
	storeRaw(t, s, map[string]string{"policy": `{"max_switches":2}`})

	if _, err := s.RollbackPlan(1); err != nil {
		t.Fatalf("RollbackPlan: %v", err)
	}
	if _, err := s.Rollback(1); err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	L, err := s.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := L.Policy.MaxSwitches; got == nil || *got != 1 {
		t.Errorf("max_switches = %v, want the snapshot's 1", got)
	}
	if got, want := L.Repos[reposTestKey], (RepoEntry{Name: "laptop", Gate: "make check"}); got != want {
		t.Errorf("entry = %+v, want %+v", got, want)
	}
	if got := storedRow(t, s, "themes"); got != "" {
		t.Errorf("themes row = %s, want the rollback to store none", got)
	}
	if _, err := s.Rollback(1); err == nil || !strings.Contains(err.Error(), ErrNoChange.Error()) {
		t.Errorf("second Rollback = %v, want %v", err, ErrNoChange)
	}
}

// heldDoc is the config document of a build that still has the retired names: it
// answers with the items it is given.
type heldDoc struct{ items map[string]json.RawMessage }

func (d heldDoc) Name() string { return Config }

func (d heldDoc) Items() (map[string]json.RawMessage, error) { return d.items, nil }

func (d heldDoc) Apply(string, json.RawMessage) error { return nil }

func exportHeld(t *testing.T, m *syncMachine, items map[string]json.RawMessage) {
	t.Helper()
	// A config row write raises the signal the exporter answers.
	storeRaw(t, m.s, map[string]string{"policy": `{"max_switches":4}`})
	e := synclog.NewExporter(m.d, m.log.OnLog(m.origin))
	e.SetKey(syncKey)
	e.UseDocs(heldDoc{items: items})
	res, err := e.Export()
	if err != nil {
		t.Fatalf("export from %s: %v", m.origin, err)
	}
	if res.Appended == 0 {
		t.Fatalf("%s exported nothing", m.origin)
	}
}

func loggedKeys(t *testing.T, m *syncMachine) []string {
	t.Helper()
	entries, err := m.log.PullRange(m.origin, 0, 1000)
	if err != nil {
		t.Fatalf("pull: %v", err)
	}
	var keys []string
	for _, e := range entries {
		keys = append(keys, e.PK)
	}
	return keys
}

// TestArrivingRetiredKeyIsACleanSkip pins a peer still writing the section: its
// entries leave no revision, no parked row and no bookkeeping, hold nothing back,
// and the entry beside them lands -- for a set, a removal, and a machine that had
// to park what arrived before it held the key.
func TestArrivingRetiredKeyIsACleanSkip(t *testing.T) {
	t.Parallel()

	items := func() map[string]json.RawMessage {
		return map[string]json.RawMessage{
			"themes/cockpit":        json.RawMessage(`{"bg":"#0f1115"}`),
			"themes/blueprint":      json.RawMessage(`{"bg":"#0b1220"}`),
			"repos/" + reposTestKey: json.RawMessage(`{"gate":"make check","board_theme":"midnight"}`),
		}
	}
	log := synclog.NewMemTransport("old")
	old, upgraded := newSyncMachine(t, "old", log), newSyncMachine(t, "new", log)
	exportHeld(t, old, items())

	locked := synclog.NewImporter(upgraded.d, log.OnLog("new"))
	locked.UseDocs(upgraded.s.Doc())
	if _, err := locked.Import(); err != nil {
		t.Fatalf("locked import: %v", err)
	}
	parked, err := upgraded.d.PendingDocs()
	if err != nil {
		t.Fatalf("PendingDocs: %v", err)
	}
	for _, row := range parked {
		if strings.Contains(row.Entry, "themes/") {
			t.Errorf("parked %s, want the retired key skipped", row.Entry)
		}
	}

	check := func(step string, res synclog.ImportResult, revisions int) {
		t.Helper()
		if len(res.Stalled)+len(res.Dropped) != 0 {
			t.Errorf("%s: result %+v, want nothing stalled or dropped", step, res)
		}
		if got := revisionCount(t, upgraded.s); got != revisions {
			t.Errorf("%s: revisions = %d (%s), want %d", step, got, upgraded.sources(t), revisions)
		}
		if rows, err := upgraded.d.PendingDocs(); err != nil || len(rows) != 0 {
			t.Errorf("%s: pending = %v, %v; want none", step, rows, err)
		}
		if got := storedRow(t, upgraded.s, "themes"); got != "" {
			t.Errorf("%s: themes row = %s, want none", step, got)
		}
		L, err := upgraded.s.Load()
		if err != nil {
			t.Fatalf("%s: Load: %v", step, err)
		}
		if got, want := L.Repos[reposTestKey], (RepoEntry{Gate: "make check"}); got != want {
			t.Errorf("%s: entry = %+v, want %+v", step, got, want)
		}
		if n := upgraded.export(t); n != 0 {
			t.Errorf("%s: sent %d entries back, want none", step, n)
		}
	}
	check("set", upgraded.importAll(t), 1)

	gone := items()
	delete(gone, "themes/cockpit")
	gone["themes/blueprint"] = json.RawMessage(`{"bg":"#000000"}`)
	exportHeld(t, old, gone)
	check("removal", upgraded.importAll(t), 1)
}

// TestRetiredKeyIsNeverExportedAsARemoval pins an upgraded machine whose export
// state still lists the section's keys: its next export sends the edit and no
// entry for them, so a peer still using them keeps them. A local write recorded for
// a key changes nothing.
func TestRetiredKeyIsNeverExportedAsARemoval(t *testing.T) {
	t.Parallel()

	log := synclog.NewMemTransport("a")
	a := newSyncMachine(t, "a", log)
	exportHeld(t, a, map[string]json.RawMessage{
		"policy":         json.RawMessage(`{"max_switches":4}`),
		"prices":         json.RawMessage(`{}`),
		"themes/cockpit": json.RawMessage(`{"bg":"#0f1115"}`),
	})
	storeRaw(t, a.s, map[string]string{"themes": retiredThemes})
	if err := a.s.db.Tx(func(tx *db.Tx) error {
		return tx.ConfigWriteStampPut("themes/cockpit", synclog.Stamp(1<<40).String())
	}); err != nil {
		t.Fatalf("ConfigWriteStampPut: %v", err)
	}
	before := len(loggedKeys(t, a))

	if _, err := a.s.As("cli", "").Put(Policy, []byte(`{"max_switches":5}`)); err != nil {
		t.Fatalf("Put: %v", err)
	}
	a.export(t)
	// The prices item is absent for a reason other than retirement, so it shows the
	// same export does send removals.
	if got, want := loggedKeys(t, a)[before:], []string{`["policy"]`, `["prices"]`}; !slices.Equal(got, want) {
		t.Errorf("exported %v, want %v", got, want)
	}
}
