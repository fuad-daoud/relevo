package remote

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"
)

func testManifest() Manifest {
	at := time.Date(2026, 12, 16, 10, 0, 0, 120_000_000, time.UTC)
	return Manifest{
		Binding: "01SERVER", Round: 3, ClosedAt: at,
		Row:    json.RawMessage(`{"outcome": "reported", "note": "a < b"}`),
		Events: []json.RawMessage{json.RawMessage(`{"kind":"report"}`), json.RawMessage(`{ "kind":"diff" }`)},
		Files: []ManifestFile{
			{Name: "003-report.md", Hash: strings.Repeat("a", 64), Bytes: 7, MTime: at.Add(123456789)},
			{Name: "003-diff.patch", Hash: strings.Repeat("b", 64), Bytes: 8, MTime: at},
			{Name: "003-builder/caf\xe9\xe8: a\\b.txt", Hash: strings.Repeat("c", 64), Bytes: 9, MTime: at},
		},
		Commits: []string{"c1", "c2"}, DirtyCommit: "d1",
	}
}

// TestManifestHashSurvivesTheWire pins that both sides compute one hash: a manifest
// that was sent, with other spacing, in another zone, is the same manifest, and so is
// one that names a file in bytes that are no UTF-8.
func TestManifestHashSurvivesTheWire(t *testing.T) {
	m := testManifest()
	want := m.Hash()
	if len(want) != 64 {
		t.Fatalf("hash = %q, want 64 hex characters", want)
	}
	zone := time.FixedZone("CEST", 2*60*60)
	m.ClosedAt = m.ClosedAt.In(zone)
	m.Files[0].MTime = m.Files[0].MTime.In(zone)
	raw, err := json.MarshalIndent(m, "", "   ")
	if err != nil {
		t.Fatal(err)
	}
	var got Manifest
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got.Hash() != want {
		t.Errorf("hash after the wire = %s, want %s", got.Hash(), want)
	}
	if m.Files[0].MTime.Location() != zone {
		t.Error("Hash changed the manifest it was asked about")
	}
}

// TestManifestHashChangesWithEveryField pins that nothing of a round can change under
// a confirmation: every field, found by reflection, moves the hash.
func TestManifestHashChangesWithEveryField(t *testing.T) {
	base := testManifest().Hash()
	changes := map[string]func(*Manifest){
		"Binding":     func(m *Manifest) { m.Binding = "01OTHER" },
		"Round":       func(m *Manifest) { m.Round++ },
		"ClosedAt":    func(m *Manifest) { m.ClosedAt = m.ClosedAt.Add(time.Millisecond) },
		"Row":         func(m *Manifest) { m.Row = json.RawMessage(`{"outcome":"halted"}`) },
		"Events":      func(m *Manifest) { m.Events = m.Events[:1] },
		"Files":       func(m *Manifest) { m.Files = m.Files[:1] },
		"Commits":     func(m *Manifest) { m.Commits = []string{"c2", "c1"} },
		"DirtyCommit": func(m *Manifest) { m.DirtyCommit = "" },
		"Old":         func(m *Manifest) { m.Old = json.RawMessage(`{"old_row":"x"}`) },
	}
	fileChanges := map[string]func(*ManifestFile){
		"Name":  func(f *ManifestFile) { f.Name = "003-other.md" },
		"Hash":  func(f *ManifestFile) { f.Hash = strings.Repeat("c", 64) },
		"Bytes": func(f *ManifestFile) { f.Bytes++ },
		"MTime": func(f *ManifestFile) { f.MTime = f.MTime.Add(time.Nanosecond) },
	}
	for _, f := range reflect.VisibleFields(reflect.TypeFor[Manifest]()) {
		change, ok := changes[f.Name]
		if !ok {
			t.Errorf("field %s has no change in this test", f.Name)
			continue
		}
		m := testManifest()
		change(&m)
		if m.Hash() == base {
			t.Errorf("changing %s keeps the hash", f.Name)
		}
	}
	for _, f := range reflect.VisibleFields(reflect.TypeFor[ManifestFile]()) {
		change, ok := fileChanges[f.Name]
		if !ok {
			t.Errorf("file field %s has no change in this test", f.Name)
			continue
		}
		m := testManifest()
		change(&m.Files[0])
		if m.Hash() == base {
			t.Errorf("changing a file's %s keeps the hash", f.Name)
		}
	}
}

func TestManifestThatIsNotJSONHasNoHash(t *testing.T) {
	m := testManifest()
	m.Row = json.RawMessage(`{`)
	if got := m.Hash(); got != "" {
		t.Errorf("hash of a broken manifest = %q, want none", got)
	}
}
