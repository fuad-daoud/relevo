package db

import (
	"errors"
	"path/filepath"
	"testing"
	"time"
)

// openTwoMachines opens one database file through two handles with distinct
// machines, so a test can show what each installation sees and writes.
func openTwoMachines(t *testing.T, path string) (*DB, *DB) {
	t.Helper()
	a, err := Open(path, Options{Machine: "01AAAAAAAAAAAAAAAAAAAAAAAA"})
	if err != nil {
		t.Fatalf("Open a: %v", err)
	}
	t.Cleanup(func() { _ = a.Close() })
	b, err := Open(path, Options{Machine: "01BBBBBBBBBBBBBBBBBBBBBBBB"})
	if err != nil {
		t.Fatalf("Open b: %v", err)
	}
	t.Cleanup(func() { _ = b.Close() })
	return a, b
}

// TestInstallationTouchUpserts pins the directory row the daemon writes: the
// first touch starts it, a later touch keeps first_seen and moves the label and
// last_seen, and an empty id is refused rather than written.
func TestInstallationTouchUpserts(t *testing.T) {
	d := openTestDB(t)
	first := time.Date(2026, 9, 29, 12, 0, 0, 0, time.UTC)
	second := first.Add(time.Hour)

	touch := func(id, label string, at time.Time) error {
		return d.Tx(func(tx *Tx) error { return tx.InstallationTouch(id, label, at) })
	}

	if err := touch("01INSTALLATION", "laptop", first); err != nil {
		t.Fatalf("InstallationTouch: %v", err)
	}
	if err := touch("01INSTALLATION", "zen", second); err != nil {
		t.Fatalf("second InstallationTouch: %v", err)
	}

	var label, firstSeen, lastSeen string
	if err := d.sqlDB.QueryRow(`SELECT label, first_seen, last_seen FROM installation WHERE id = ?`, "01INSTALLATION").
		Scan(&label, &firstSeen, &lastSeen); err != nil {
		t.Fatalf("select installation: %v", err)
	}
	if label != "zen" {
		t.Errorf("label = %q, want zen", label)
	}
	if firstSeen != formatTime(first) {
		t.Errorf("first_seen = %q, want %q (kept)", firstSeen, formatTime(first))
	}
	if lastSeen != formatTime(second) {
		t.Errorf("last_seen = %q, want %q", lastSeen, formatTime(second))
	}

	if err := touch("", "laptop", first); !errors.Is(err, ErrInvalid) {
		t.Errorf("empty id error = %v, want ErrInvalid", err)
	}
}

// TestRecordsAreScopedByMachine pins the rule every scoped record query follows:
// a handle sees its own machine's rows, and two machines may each hold a live
// binding of the same name.
func TestRecordsAreScopedByMachine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stores")
	a, b := openTwoMachines(t, path)

	if _, err := a.RecordPut(Record{Owner: "", Name: "api", State: "active", Round: 1, CWD: "/work/a"}); err != nil {
		t.Fatalf("a RecordPut: %v", err)
	}
	if _, ok, err := b.RecordGet("", "api"); err != nil || ok {
		t.Fatalf("b RecordGet before its own put = (_, %v, %v), want no row", ok, err)
	}

	// The live uniqueness key is (machine, owner, name): b can hold a live
	// binding of the same name without touching a's row.
	if _, err := b.RecordPut(Record{Owner: "", Name: "api", State: "needs_you", Round: 3, CWD: "/work/b"}); err != nil {
		t.Fatalf("b RecordPut: %v", err)
	}
	got, ok, err := a.RecordGet("", "api")
	if err != nil || !ok {
		t.Fatalf("a RecordGet = (_, %v, %v), want its own row", ok, err)
	}
	if got.CWD != "/work/a" || got.Round != 1 {
		t.Errorf("a's row = cwd %q round %d, want /work/a round 1", got.CWD, got.Round)
	}
	gotB, ok, err := b.RecordGet("", "api")
	if err != nil || !ok {
		t.Fatalf("b RecordGet = (_, %v, %v), want its own row", ok, err)
	}
	if gotB.CWD != "/work/b" {
		t.Errorf("b's row = cwd %q, want /work/b", gotB.CWD)
	}

	for name, d := range map[string]*DB{"a": a, "b": b} {
		list, err := d.RecordList("")
		if err != nil || len(list) != 1 {
			t.Errorf("%s RecordList = %+v, %v, want its own row alone", name, list, err)
		}
	}
}

// TestUpsertBindingIsScopedByMachine pins the mirror binding's natural key,
// (machine, name, created_at): two installations' ingests of one binding are two
// rows, while one machine's second upsert still updates its own row.
func TestUpsertBindingIsScopedByMachine(t *testing.T) {
	a, b := openTwoMachines(t, filepath.Join(t.TempDir(), "stores"))
	created := time.Date(2026, 9, 29, 12, 0, 0, 0, time.UTC)
	binding := Binding{Name: "api", CWD: "/work/api", BuilderMode: "pane", CreatedAt: created, IngestSource: IngestLive}

	idA, err := a.UpsertBinding(binding)
	if err != nil {
		t.Fatalf("a UpsertBinding: %v", err)
	}
	idB, err := b.UpsertBinding(binding)
	if err != nil {
		t.Fatalf("b UpsertBinding: %v", err)
	}
	if idA == idB {
		t.Errorf("both machines got mirror binding id %q, want two rows", idA)
	}

	binding.CWD = "/work/api2"
	againA, err := a.UpsertBinding(binding)
	if err != nil {
		t.Fatalf("a second UpsertBinding: %v", err)
	}
	if againA != idA {
		t.Errorf("second upsert of one machine's binding = %q, want %q", againA, idA)
	}
	var mirrorBindings int
	if err := a.sqlDB.QueryRow(`SELECT COUNT(*) FROM binding WHERE name = 'api'`).Scan(&mirrorBindings); err != nil {
		t.Fatalf("count mirror bindings: %v", err)
	}
	if mirrorBindings != 2 {
		t.Errorf("mirror binding rows = %d, want 2 (one per machine)", mirrorBindings)
	}
}

// TestUpsertRepoAndMasterMindAreScopedByMachine pins the same per-machine rule
// for the mirror's repo and session tables.
func TestUpsertRepoAndMasterMindAreScopedByMachine(t *testing.T) {
	a, b := openTwoMachines(t, filepath.Join(t.TempDir(), "stores"))
	created := time.Date(2026, 9, 29, 12, 0, 0, 0, time.UTC)

	url := "git@example.com:acme/api.git"
	repoA, err := a.UpsertRepo(Repo{OriginURL: &url, FirstSeen: created})
	if err != nil {
		t.Fatalf("a UpsertRepo: %v", err)
	}
	repoB, err := b.UpsertRepo(Repo{OriginURL: &url, FirstSeen: created})
	if err != nil {
		t.Fatalf("b UpsertRepo: %v", err)
	}
	if repoA == repoB {
		t.Errorf("both machines got mirror repo id %q, want two rows", repoA)
	}
	againRepoA, err := a.UpsertRepo(Repo{OriginURL: &url, FirstSeen: created})
	if err != nil {
		t.Fatalf("a second UpsertRepo: %v", err)
	}
	if againRepoA != repoA {
		t.Errorf("second upsert of one machine's repo = %q, want %q", againRepoA, repoA)
	}

	session := MasterMind{HarnessKind: "claude", SessionID: "s1", FirstSeen: created, LastSeen: created}
	mmA, err := a.UpsertMasterMind(session)
	if err != nil {
		t.Fatalf("a UpsertMasterMind: %v", err)
	}
	mmB, err := b.UpsertMasterMind(session)
	if err != nil {
		t.Fatalf("b UpsertMasterMind: %v", err)
	}
	if mmA == mmB {
		t.Errorf("both machines got mastermind id %q, want two rows", mmA)
	}
	againMMA, err := a.UpsertMasterMind(session)
	if err != nil {
		t.Fatalf("a second UpsertMasterMind: %v", err)
	}
	if againMMA != mmA {
		t.Errorf("second upsert of one machine's session = %q, want %q", againMMA, mmA)
	}
}
