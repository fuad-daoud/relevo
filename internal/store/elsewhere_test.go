package store

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/db/dbtest"
)

// otherMachineID is a machine whose bindings a test puts into this one's database.
const otherMachineID = "01LAPTOP"

// copyFromLaptop stores a binding as the laptop would have sent it: the shared half of
// its row, its log, and the rounds. It returns the binding's id.
func copyFromLaptop(t *testing.T, s *Store, b Binding) string {
	t.Helper()
	doc, _, err := splitBinding(b)
	if err != nil {
		t.Fatalf("splitBinding: %v", err)
	}
	testDB(t, s)
	laptop, err := db.Open(s.StoresDir(), db.Options{Machine: otherMachineID})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = laptop.Close() }()
	id := db.NewID()
	ev, err := eventOf(LogEntry{Seq: 1, TS: time.Unix(1, 0).UTC(), Round: 1, Direction: DirToBuilder, Kind: KindPrompt})
	if err != nil {
		t.Fatalf("eventOf: %v", err)
	}
	if err := laptop.Tx(func(tx *db.Tx) error {
		if err := tx.InstallationTouch(otherMachineID, "laptop", time.Now()); err != nil {
			return err
		}
		return tx.BindingSave(db.BindingWrite{
			Binding: db.Binding{ID: id, Name: b.Name, State: string(b.State), Round: b.Round, CreatedAt: time.Unix(1, 0), Doc: string(doc)},
			Events:  []db.Event{ev},
		})
	}); err != nil {
		t.Fatalf("copy %s: %v", b.Name, err)
	}
	return id
}

// TestAnotherMachinesBindingIsReadOnly gives this machine a copy of a binding the laptop
// writes, and asks for each change by the name a person gives it. Every one is refused
// with the same error and changes nothing, while the copy can be read.
func TestAnotherMachinesBindingIsReadOnly(t *testing.T) {
	s := newStore(t)
	own := newBinding("api", "/repo")
	if err := s.Save(own); err != nil {
		t.Fatalf("Save: %v", err)
	}
	theirs := newBinding("api", "/laptop/repo")
	theirs.Round = 7
	id := copyFromLaptop(t, s, theirs)
	before, ok, err := testDB(t, s).BindingByID(id)
	if err != nil || !ok {
		t.Fatalf("BindingByID = %v, %v", ok, err)
	}

	for _, name := range []string{"laptop/api", otherMachineID + "/api"} {
		changed := newBinding(name, "/repo")
		entry := LogEntry{Round: 1, Direction: DirToBuilder, Kind: KindPrompt}
		for what, do := range map[string]func() error{
			"a load":          func() error { _, err := s.Load(name); return err },
			"a save":          func() error { return s.Save(changed) },
			"a save with log": func() error { return s.WithLock(func(tx *Tx) error { return tx.SaveWithLog(changed, entry) }) },
			"an entry":        func() error { return s.AppendLog(name, entry) },
			"a confirm":       func() error { return s.ConfirmIndex(name, 0, "") },
			"an admit":        func() error { return s.AdmitIndex(name, 0) },
			"a cleared admit": func() error { return s.ClearAdmitIndex(name, 0) },
			"an archive":      func() error { _, err := s.Archive(name); return err },
			"a removal":       func() error { return s.Delete(name) },
		} {
			err := do()
			var other *OtherMachineError
			if !errors.Is(err, ErrOtherMachine) || !errors.As(err, &other) || other.RecordID != id || other.Machine != otherMachineID {
				t.Errorf("%s of %s = %v, want ErrOtherMachine with the copy's id", what, name, err)
			}
			if errors.Is(err, ErrNotFound) {
				t.Errorf("%s of %s reads as a binding that is gone: %v", what, name, err)
			}
		}
	}
	if after, _, err := testDB(t, s).BindingByID(id); err != nil || after.Doc != before.Doc || after.RemovedAt != nil || !after.UpdatedAt.Equal(before.UpdatedAt) {
		t.Errorf("the copy = %+v, %v\nwant %+v", after, err, before)
	}

	// The bare name is this machine's own.
	if got, err := s.Load("api"); err != nil || got.Round != 1 || got.CWD != "/repo" {
		t.Errorf("Load(api) = round %d in %s, %v, want this machine's own", got.Round, got.CWD, err)
	}
	if list, err := s.List(); err != nil || len(list) != 1 || list[0].Round != 1 {
		t.Errorf("List = %+v, %v, want this machine's own alone", list, err)
	}
	ab, err := s.Copy(id)
	if err != nil || ab.Binding.Round != 7 || ab.Binding.CWD != "" || !ab.ArchivedAt.IsZero() {
		t.Errorf("Copy = %+v, %v, want the laptop's round 7 without its directory", ab, err)
	}
	if log, err := s.ArchivedLog(id); err != nil || len(log) != 1 || log[0].Kind != KindPrompt {
		t.Errorf("ArchivedLog of the copy = %+v, %v, want its entry", log, err)
	}
}

// TestOtherMachineErrorNamesTheMachine pins the sentence: it names the machine as the
// one who asked did, and carries none of the control bytes a peer can put in a name.
func TestOtherMachineErrorNamesTheMachine(t *testing.T) {
	t.Parallel()
	err := &OtherMachineError{Name: "hw", Asked: "zen/hw"}
	if got, want := err.Error(), `binding "hw" belongs to zen, and this machine only reads it`; got != want {
		t.Errorf("Error() = %q, want %q", got, want)
	}
	if got := (&OtherMachineError{Name: "hw", Asked: "my/box/hw"}).Who(); got != "my/box" {
		t.Errorf("Who() = %q, want a label with a slash whole", got)
	}
	msg := (&OtherMachineError{Name: "bind\x1b[2Jing", Asked: "box\u009b31m-b\a/x"}).Error()
	if strings.ContainsAny(msg, "\x1b\a\u009b") {
		t.Errorf("the error carries control bytes: %q", msg)
	}
}

// TestANameOfNoOtherMachineIsNoName pins that machine/name is refused as any other name
// that cannot be one when this machine has no copy of it, with or without a database.
func TestANameOfNoOtherMachineIsNoName(t *testing.T) {
	t.Parallel()
	opened := newStore(t)
	testDB(t, opened)
	for what, s := range map[string]*Store{"no database": newStore(t), "no such binding": opened} {
		_, err := s.Load("laptop/api")
		if err == nil || errors.Is(err, ErrOtherMachine) || errors.Is(err, ErrNotFound) || err.Error() != ValidName("laptop/api").Error() {
			t.Errorf("%s: Load = %v, want the refusal of a bad name", what, err)
		}
		if _, err := s.Copy("missing"); !errors.Is(err, ErrNotFound) {
			t.Errorf("%s: Copy = %v, want not found", what, err)
		}
	}
}

// TestAFailedReadIsNotAMissingBinding pins that a load, a sealed round file and a name of
// another machine report the read that failed: a chain ends on a member that answers not
// found, and a failed read says nothing about whether the member is there.
func TestAFailedReadIsNotAMissingBinding(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	testDB(t, s)
	path := s.ReportPath("webshop", 1)
	if _, err := s.Load("webshop"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Load before the failure = %v, want not found", err)
	}
	if _, _, _, found, err := s.sealedLookup(path); err != nil || found {
		t.Fatalf("sealedLookup before the failure = %v, %v, want not found", found, err)
	}

	if _, err := dbtest.RawOpen(t, db.SharedPath(s.StoresDir())).Exec(`ALTER TABLE binding RENAME COLUMN owner TO owner_gone`); err != nil {
		t.Fatalf("break the reads: %v", err)
	}
	for _, name := range []string{"webshop", "laptop/webshop"} {
		if _, err := s.Load(name); err == nil || errors.Is(err, ErrNotFound) || errors.Is(err, ErrOtherMachine) || !strings.Contains(err.Error(), "owner") {
			t.Errorf("Load(%s) = %v, want the failed read", name, err)
		}
	}
	if _, _, _, _, err := s.sealedLookup(path); err == nil || !strings.Contains(err.Error(), "owner") {
		t.Errorf("sealedLookup of %s = %v, want the failed read", filepath.Base(path), err)
	}
}

// TestAnArrivedEventWaitsForNobody pins that the text of another machine's log entry is kept
// as it came, unknown fields too, and that it is delivered, which it was over there.
func TestAnArrivedEventWaitsForNobody(t *testing.T) {
	t.Parallel()
	const text = `{"seq":203,"ts":"2026-12-01T08:00:00Z","round":2,"direction":"to_planner","kind":"report","weather":"rain"}`
	ev, err := ArrivedEvent(2, 203, text)
	if err != nil || ev.Entry != text || !ev.Confirmed || ev.Seq != 203 || ev.Round != 2 || ev.Kind != string(KindReport) || ev.Direction != string(DirToMasterMind) ||
		!ev.TS.Equal(time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)) {
		t.Errorf("ArrivedEvent = %+v, %v", ev, err)
	}
	if _, err := ArrivedEvent(2, 203, "rain"); err == nil {
		t.Error("a text that is no log entry is taken")
	}
}
