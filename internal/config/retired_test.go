package config

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/fuad-daoud/relevo/internal/db"
)

const (
	retiredThemes = `{"blueprint":{"bg":"#0b1220"},"cockpit":{"bg":"#0f1115"}}`
	// retiredSync is what cloud sync kept in the config: a machine that had it on
	// still holds this row.
	retiredSync = `{"enabled":true,"remote_url":"libsql://relevo-example.turso.io","namespace":"relevo"}`
	// retiredHooks is the document a hooks section was last written as, and
	// retiredHooksMap the bare map an older install holds.
	retiredHooks    = `{"events":{"state_changed":[["hooks/state_changed.d/a.sh"]]},"files":{"hooks/state_changed.d/a.sh":{"contents":"eA==","exec":true}}}`
	retiredHooksMap = `{"state_changed":[["/opt/ring.sh"]]}`
	retiredRepos    = `{"` + reposTestKey + `":{"name":"laptop","gate":"make check","board_theme":"midnight"}}`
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

	for _, tc := range []struct{ name, body string }{
		{"themes", retiredThemes}, {"themes", `null`}, {"themes", `["not a palette"]`},
		{"sync", retiredSync}, {"sync", `["not settings"]`},
		{"hooks", retiredHooks}, {"hooks", retiredHooksMap}, {"hooks", `null`}, {"hooks", `"not a map"`}, {"hooks", `{"events":7}`},
	} {
		name, body := tc.name, tc.body
		s := openStore(t).WithClock(atTime(revAt))
		storeRaw(t, s, map[string]string{name: body, "policy": `{"max_switches":1}`})
		// What a machine kept to itself of the section sits beside it, and must not
		// bring the section back.
		if err := s.db.Tx(func(tx *db.Tx) error {
			return tx.ConfigLocalPut(name, []byte(`{"local":{"state_changed":[["/opt/ring.sh"]]}}`), revAt)
		}); err != nil {
			t.Fatalf("ConfigLocalPut: %v", err)
		}

		if _, err := s.Load(); err != nil {
			t.Fatalf("Load over %s %s: %v", name, body, err)
		}
		doc, err := s.Current()
		if err != nil {
			t.Fatalf("Current: %v", err)
		}
		if got := slices.Collect(maps.Keys(doc)); !slices.Equal(got, []Section{Policy}) {
			t.Errorf("Current holds %v, want the policy alone", got)
		}

		if _, err := s.As("cli", "").Put(Policy, []byte(`{"max_switches":2}`)); err != nil {
			t.Fatalf("Put beside %s %s: %v", name, body, err)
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
		if got := storedRow(t, s, name); got != body {
			t.Errorf("%s row = %s, want %s untouched", name, got, body)
		}
	}
}

// TestRetiredSectionAloneEarnsNoBaseline pins that a database holding nothing but
// the section counts as empty: its first write has no config to roll back to.
func TestRetiredSectionAloneEarnsNoBaseline(t *testing.T) {
	t.Parallel()

	s := openStore(t).WithClock(atTime(revAt))
	storeRaw(t, s, map[string]string{"themes": retiredThemes, "sync": retiredSync, "hooks": retiredHooks})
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
		return Doc{"themes": json.RawMessage(retiredThemes), "sync": json.RawMessage(retiredSync), "hooks": json.RawMessage(retiredHooks), Policy: json.RawMessage(`{"max_switches":3}`), Repos: json.RawMessage(retiredRepos)}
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
	for _, name := range retiredSections {
		if got := storedRow(t, s, string(name)); got != "" {
			t.Errorf("%s row = %s, want nothing stored", name, got)
		}
	}

	unknown := doc()
	unknown["themez"] = json.RawMessage(`{}`)
	if _, err := s.PutDoc(unknown); err == nil || !strings.Contains(err.Error(), `"themez"`) {
		t.Errorf("PutDoc with an unknown section = %v, want it refused by name", err)
	}
	for name, body := range map[Section]string{"themes": retiredThemes, "sync": retiredSync, "hooks": retiredHooksMap} {
		if _, err := s.Put(name, []byte(body)); err == nil {
			t.Errorf("Put(%s) stored a retired section, want a refusal", name)
		}
	}
}

// TestRollbackSkipsRetiredNames pins a rollback to a revision whose snapshot holds
// them: the rest of the snapshot is restored, and a snapshot that differs from the
// stored config by the section alone has nothing to restore.
func TestRollbackSkipsRetiredNames(t *testing.T) {
	t.Parallel()

	s := openStore(t).WithClock(atTime(revAt))
	old := `{"hooks":` + retiredHooks + `,"policy":{"max_switches":1},"repos":` + retiredRepos + `,"sync":` + retiredSync + `,"themes":` + retiredThemes + `}`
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
	for _, name := range retiredSections {
		if got := storedRow(t, s, string(name)); got != "" {
			t.Errorf("%s row = %s, want the rollback to store none", name, got)
		}
	}
	if _, err := s.Rollback(1); err == nil || !strings.Contains(err.Error(), ErrNoChange.Error()) {
		t.Errorf("second Rollback = %v, want %v", err, ErrNoChange)
	}
}
