package store

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/db/dbtest"
)

// history is what a name's binding has in the database: its round numbers, the kinds of
// its log and the names of its files.
type history struct {
	rounds []int
	kinds  []string
	files  []string
}

func historyOf(t *testing.T, s *Store, id string) history {
	t.Helper()
	d := testDB(t, s)
	var h history
	rounds, rerr := d.Rounds(id)
	events, eerr := d.Events(id, 0)
	files, ferr := d.RoundFileList(id)
	if err := errors.Join(rerr, eerr, ferr); err != nil {
		t.Fatalf("history of %s: %v", id, err)
	}
	for _, r := range rounds {
		h.rounds = append(h.rounds, r.Number)
	}
	for _, e := range events {
		h.kinds = append(h.kinds, e.Kind)
	}
	for _, f := range files {
		h.files = append(h.files, f.Name)
	}
	return h
}

// closeRound saves the close of a binding's round: its report on the disk, the entry
// that says so, and the binding on the round after it.
func closeRound(t *testing.T, s *Store, b Binding, report string) (Binding, error) {
	t.Helper()
	write(t, s.ReportPath(b.Name, b.Round), report)
	entry := LogEntry{Round: b.Round, Direction: DirToMasterMind, Kind: KindReport}
	b.Round++
	return b, s.WithLock(func(tx *Tx) error { return tx.SaveWithLog(b, entry) })
}

// TestABindingAndItsHistoryCommitTogether fails the close of a round at each table it
// writes, and pins that the binding, its log, its round row and its files are all as they
// were before. The same close then goes through and writes all four.
func TestABindingAndItsHistoryCommitTogether(t *testing.T) {
	for _, at := range []struct{ op, table string }{
		{"UPDATE", "binding"}, {"INSERT", "event"}, {"UPDATE", "round"}, {"INSERT", "round_file"},
	} {
		t.Run(at.table, func(t *testing.T) {
			s := newStore(t)
			prompt := LogEntry{Round: 1, Direction: DirToBuilder, Kind: KindPrompt}
			if err := s.WithLock(func(tx *Tx) error { return tx.SaveWithLog(newBinding("api", "/repo"), prompt) }); err != nil {
				t.Fatalf("SaveWithLog: %v", err)
			}
			b, err := s.Load("api")
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			id := bindingRow(t, s, "api").ID
			before := historyOf(t, s, id)

			heal := failOn(t, s, at.op, at.table)
			if _, err := closeRound(t, s, b, "done\n"); err == nil {
				t.Fatalf("a close that failed on %s said nothing", at.table)
			}
			heal()
			if got, err := s.Load("api"); err != nil || !reflect.DeepEqual(got, b) {
				t.Errorf("binding = %+v, %v\nwant %+v", got, err, b)
			}
			if got := historyOf(t, s, id); !reflect.DeepEqual(got, before) {
				t.Errorf("history = %+v, want %+v", got, before)
			}

			if _, err := closeRound(t, s, b, "done\n"); err != nil {
				t.Fatalf("the close after it: %v", err)
			}
			want := history{rounds: []int{1}, kinds: []string{string(KindPrompt), string(KindReport)}, files: []string{"001-report.md"}}
			if got := historyOf(t, s, id); !reflect.DeepEqual(got, want) {
				t.Errorf("history = %+v, want %+v", got, want)
			}
			if rounds, err := testDB(t, s).Rounds(id); err != nil || rounds[0].Outcome != db.OutcomeReported || rounds[0].ClosedAt == nil {
				t.Errorf("round = %+v, %v, want it reported and closed", rounds, err)
			}
		})
	}
}

// TestTheRowsOfAnAppendedEntry pins that an entry that comes without its binding moves
// the round's row too, in the same write.
func TestTheRowsOfAnAppendedEntry(t *testing.T) {
	s, name := seedBinding(t)
	id := bindingRow(t, s, name).ID
	heal := failOn(t, s, "INSERT", "round")
	entry := LogEntry{Round: 1, Direction: DirToBuilder, Kind: KindPrompt, Path: "/state/001-prompt.md"}
	if err := s.AppendLog(name, entry); err == nil {
		t.Error("an entry whose round has no row was taken")
	}
	heal()
	if got := historyOf(t, s, id); len(got.kinds) != 0 {
		t.Errorf("history = %+v, want none", got)
	}
	if err := s.AppendLog(name, entry); err != nil {
		t.Fatalf("AppendLog: %v", err)
	}
	if got := historyOf(t, s, id); !slices.Equal(got.rounds, []int{1}) || len(got.kinds) != 1 {
		t.Errorf("history = %+v, want round 1 and its entry", got)
	}
	ev := bindingEvents(t, s, name)[0]
	if log, err := s.ReadLog(name); err != nil || log[0].Path != entry.Path || ev.Path != entry.Path || strings.Contains(ev.Entry, entry.Path) {
		t.Errorf("path = %+v, %v, in a column %q of entry %s, want it read back and not in the entry", log, err, ev.Path, ev.Entry)
	}
}

// TestUnbindKeepsHistory pins a plain removal: the name is off every list and free, and
// its rounds, log and files are all there under its id, with what nobody had saved yet.
// It is not archived.
func TestUnbindKeepsHistory(t *testing.T) {
	s := newStore(t)
	if err := s.Save(newBinding("api", "/repo")); err != nil {
		t.Fatalf("Save: %v", err)
	}
	b, err := s.Load("api")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if b, err = closeRound(t, s, b, "first\n"); err != nil {
		t.Fatalf("close: %v", err)
	}
	write(t, s.ReportPath("api", b.Round), "never settled\n")
	id := bindingRow(t, s, "api").ID

	if err := s.Delete("api"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := s.Load("api"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Load = %v, want not found", err)
	}
	if list, err := s.List(); err != nil || len(list) != 0 {
		t.Errorf("List = %+v, %v, want none", list, err)
	}
	if _, err := os.Stat(s.Dir("api")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the directory: %v, want it gone", err)
	}
	if got := historyOf(t, s, id); !slices.Equal(got.files, []string{"001-report.md", "002-report.md"}) || len(got.kinds) != 1 || got.rounds[0] != 1 {
		t.Errorf("history = %+v, want both reports, the entry and the rounds", got)
	}
	if body, err := s.ReadFile(filepath.Join(s.Dir("api"), "002-report.md")); err != nil || string(body) != "never settled\n" {
		t.Errorf("ReadFile = %q, %v, want what the removal saved", body, err)
	}
	if names, err := s.ArchivedFiles(id); err != nil || !slices.Equal(names, []string{"001-report.md", "002-report.md"}) {
		t.Errorf("ArchivedFiles = %v, %v, want both reports", names, err)
	}
	if saved, err := s.SavedFiles(id); err != nil || len(saved) != 2 || saved[0].Bytes != int64(len("first\n")) {
		t.Errorf("SavedFiles = %+v, %v, want both reports with their sizes", saved, err)
	}
	ab, ok, err := s.Removed("api")
	if err != nil || !ok || ab.RecordID != id || ab.Binding.Round != 2 || ab.Binding.Archived || !ab.ArchivedAt.IsZero() {
		t.Errorf("Removed = %+v, %v, %v, want the binding, not archived", ab, ok, err)
	}
	if has, err := s.HasArchived("api"); err != nil || has {
		t.Errorf("HasArchived = %v, %v, want false", has, err)
	}
	if err := s.Delete("api"); err != nil {
		t.Errorf("a second removal = %v, want nothing to do", err)
	}
}

// TestTheSameNameAgainIsAnotherBinding pins a fresh bind of a used name: it has its own
// id and begins with no round, log or file of the first, while a process that died
// during the first one's removal left its directory behind.
func TestTheSameNameAgainIsAnotherBinding(t *testing.T) {
	for _, died := range []bool{false, true} {
		s := newStore(t)
		if err := s.Save(newBinding("api", "/repo")); err != nil {
			t.Fatalf("Save: %v", err)
		}
		b, err := s.Load("api")
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if _, err := closeRound(t, s, b, "first\n"); err != nil {
			t.Fatalf("close: %v", err)
		}
		first := bindingRow(t, s, "api").ID
		d := testDB(t, s)
		if died {
			if err := s.WithLock(func(tx *Tx) error {
				if _, err := tx.SealAll("api"); err != nil {
					return err
				}
				write(t, filepath.Join(s.Dir("api"), "001-report.md"), "left behind\n")
				return d.Tx(func(dtx *db.Tx) error { return dtx.BindingRemove(first, time.Now().Add(time.Second)) })
			}); err != nil {
				t.Fatalf("half a removal: %v", err)
			}
		} else if err := s.Delete("api"); err != nil {
			t.Fatalf("Delete: %v", err)
		}

		if err := s.Save(newBinding("api", "/repo")); err != nil {
			t.Fatalf("Save: %v", err)
		}
		second := bindingRow(t, s, "api").ID
		if first == second {
			t.Fatal("the second binding has the first one's id")
		}
		if got := historyOf(t, s, second); len(got.rounds)+len(got.kinds)+len(got.files) != 0 {
			t.Errorf("died %v: the second binding begins with %+v", died, got)
		}
		if names, err := s.RoundFiles("api"); err != nil || len(names) != 0 {
			t.Errorf("died %v: the second binding begins with the files %v (%v)", died, names, err)
		}
		if doc, err := d.LiveGet(first); err != nil || doc != "" {
			t.Errorf("died %v: the first one's live document is still %q (%v)", died, doc, err)
		}
		if got := historyOf(t, s, first); len(got.files) != 1 || len(got.kinds) != 1 {
			t.Errorf("died %v: the first one's history = %+v, want it kept", died, got)
		}
	}
}

// TestAHalfRemovedDirectoryIsNoPartOfTheNextBinding pins a removal that did not get through
// the files, as when its process died among them: the binding is gone, the next one of the
// name begins with an empty directory, and what stayed goes with the next removal.
func TestAHalfRemovedDirectoryIsNoPartOfTheNextBinding(t *testing.T) {
	s := newStore(t)
	if err := s.Save(newBinding("api", "/repo")); err != nil {
		t.Fatalf("Save: %v", err)
	}
	// A file cannot be deleted from a directory that may not be written.
	stuck := filepath.Join(s.OutDir("api"), ".cache")
	if err := os.MkdirAll(stuck, 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(stuck, "mod"), "kept\n")
	if err := os.Chmod(stuck, 0o500); err != nil {
		t.Fatal(err)
	}
	removed := func() []string {
		dirs, err := filepath.Glob(filepath.Join(s.Root(), removedPrefix+"*"))
		if err != nil {
			t.Fatal(err)
		}
		return dirs
	}
	t.Cleanup(func() {
		for _, dir := range append(removed(), s.Dir("api")) {
			_ = os.Chmod(filepath.Join(dir, "out", ".cache"), 0o755)
		}
	})

	if err := s.Delete("api"); err != nil {
		t.Fatalf("Delete: %v, want the binding gone whatever becomes of its files", err)
	}
	if err := s.Save(newBinding("api", "/repo")); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if entries, err := os.ReadDir(s.Dir("api")); err != nil || len(entries) != 0 {
		t.Errorf("the next binding begins with %v (%v), want nothing", entries, err)
	}

	for _, dir := range removed() {
		if err := os.Chmod(filepath.Join(dir, "out", ".cache"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Delete("api"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if dirs := removed(); len(dirs) != 0 {
		t.Errorf("%v stay after the next removal", dirs)
	}
}

// TestADirectoryThatStayedIsNoPartOfTheNextBinding pins a removal that could not touch the
// directory at all: it says so, the binding is gone, and the next one of the name does not
// begin with the files.
func TestADirectoryThatStayedIsNoPartOfTheNextBinding(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root writes everywhere")
	}
	s := newStore(t)
	if err := s.Save(newBinding("api", "/repo")); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if err := os.MkdirAll(s.OutDir("api"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(s.Root(), 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(s.Root(), 0o755) })
	if err := s.Delete("api"); !errors.Is(err, fs.ErrPermission) {
		t.Errorf("Delete = %v, want what kept the directory", err)
	}
	if _, err := s.Load("api"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Load = %v, want the binding gone", err)
	}

	if err := os.Chmod(s.Root(), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := s.Save(newBinding("api", "/repo")); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if entries, err := os.ReadDir(s.Dir("api")); err != nil || len(entries) != 0 {
		t.Errorf("the next binding begins with %v (%v), want nothing", entries, err)
	}
}

// TestADirectoryPreparedForANewBindingStays pins what the cleanup of a leftover must not
// take: files somebody put into the directory after the earlier binding was removed.
func TestADirectoryPreparedForANewBindingStays(t *testing.T) {
	s := newStore(t)
	if err := s.Save(newBinding("api", "/repo")); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if err := s.Delete("api"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	time.Sleep(5 * time.Millisecond)
	path := filepath.Join(s.Dir("api"), "001-prompt.md")
	if err := os.MkdirAll(s.Dir("api"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, path, "the first prompt\n")
	if err := s.Save(newBinding("api", "/repo")); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if body, err := os.ReadFile(path); err != nil || string(body) != "the first prompt\n" {
		t.Errorf("the prepared file = %q, %v, want it left", body, err)
	}
}

// TestASaveSaysWhereTheBindingIs pins the project and the session of a binding: both are
// looked up when it is new, not again while it names the same ones, and again when it
// names others.
func TestASaveSaysWhereTheBindingIs(t *testing.T) {
	s := newStore(t)
	b := newBinding("api", "/repo")
	b.MasterMindID = "mm_one"
	b.RepoRef = &RepoRef{OriginURL: "https://example.test/o/r", CommonDir: "/repo/.git"}
	if err := s.Save(b); err != nil {
		t.Fatalf("Save: %v", err)
	}
	row := bindingRow(t, s, "api")
	if row.ProjectURL != b.RepoRef.OriginURL || row.Project == "" || row.MasterMindID != "mm_one" {
		t.Fatalf("row = %+v, want the repository and the session", row)
	}

	writes := dbtest.CountWrites(t, s.StoresDir())
	b, err := s.Load("api")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	b.Halt = "why"
	if err := s.Save(b); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if got := writes.Rows(t, "project", "project_dir", "session"); len(got) != 0 {
		t.Errorf("a save that names the same ones wrote %v", got)
	}

	b.RepoRef = &RepoRef{OriginURL: "https://example.test/o/renamed", CommonDir: "/repo/.git"}
	if err := s.Save(b); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if next := bindingRow(t, s, "api"); next.ProjectURL != b.RepoRef.OriginURL || next.Project == row.Project {
		t.Errorf("row = %s %s, want the other repository", next.Project, next.ProjectURL)
	}

	served := newBinding("served", "/srv/tree")
	served.Serve = &ServeFacts{RepoID: "r", BareRepo: "/srv/r.git"}
	if err := s.Save(served); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if got := bindingRow(t, s, "served"); got.Project == "" || got.ProjectURL != "" {
		t.Errorf("a served binding is in %q %q, want the project of its bare repository", got.Project, got.ProjectURL)
	}
}

// TestAServedRoundIsStored pins the two numbers a server keeps about a binding it holds
// for a client: they come back with the binding and are rows the client's machine takes.
func TestAServedRoundIsStored(t *testing.T) {
	s := newStore(t)
	s.owner = "c1"
	b := newBinding("api", "/srv/tree")
	b.Serve = &ServeFacts{RepoID: "r", BareRepo: "/srv/r.git"}
	for _, n := range [][2]int{{0, 0}, {1, 0}, {1, 1}, {2, 1}} {
		b.Round, b.Serve.ClosedRound = n[0]+1, n[0]
		// A save cannot confirm anything, whatever it says.
		b.Serve.ConfirmedRound = 9
		if err := s.Save(b); err != nil {
			t.Fatalf("Save: %v", err)
		}
		if n[0] == n[1] && n[1] > 0 {
			confirmServed(t, s, "api", n[1])
		}
		got, err := s.Load("api")
		if err != nil || got.Serve.ClosedRound != n[0] || got.Serve.ConfirmedRound != n[1] {
			t.Fatalf("Load = %+v, %v, want closed %d and confirmed %d", got.Serve, err, n[0], n[1])
		}
		list, err := s.List()
		if err != nil || len(list) != 1 || !reflect.DeepEqual(list[0].Serve, got.Serve) {
			t.Fatalf("List = %+v, %v, want what Load gives", list, err)
		}
		b = got
	}
}

// TestALabelThatChangesMovesEveryRound pins a save that gives a binding another feature:
// the rounds it had before are found under the new one.
func TestALabelThatChangesMovesEveryRound(t *testing.T) {
	s, _ := saveFixture(t)
	b, err := s.Load("fixture")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	b.Feature = "billing"
	if err := s.Save(b); err != nil {
		t.Fatalf("Save: %v", err)
	}
	for feature, want := range map[string]int{"billing": 3, "auth": 0} {
		if rows, err := testDB(t, s).Query(db.Filter{Feature: feature}); err != nil || len(rows) != want {
			t.Errorf("rounds of %s = %d, %v, want %d", feature, len(rows), err, want)
		}
	}
}

// TestADatabaseThatCannotBeReadIsNotAnAbsentBinding pins that a failed read is an error
// and never an answer: a save that took it for a name nobody has would make a second
// binding of it.
func TestADatabaseThatCannotBeReadIsNotAnAbsentBinding(t *testing.T) {
	s, id := saveFixture(t)
	b, err := s.Load("fixture")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	raw := dbtest.RawOpen(t, db.SharedPath(s.StoresDir()))
	for table, calls := range map[string]map[string]func() error{
		"binding": {
			"Load":       func() error { _, err := s.Load("fixture"); return err },
			"List":       func() error { _, err := s.List(); return err },
			"FindByCWD":  func() error { _, _, err := s.FindByCWD("/elsewhere"); return err },
			"Save":       func() error { return s.Save(b) },
			"Append":     func() error { return s.AppendLog("fixture", LogEntry{Round: 1, Kind: KindAnswer}) },
			"Archive":    func() error { _, err := s.Archive("fixture"); return err },
			"Delete":     func() error { return s.Delete("fixture") },
			"Removed":    func() error { _, _, err := s.Removed("fixture"); return err },
			"HasArchive": func() error { _, err := s.HasArchived("fixture"); return err },
			"RecordID":   func() error { _, err := s.RecordID("fixture"); return err },
			"Copy":       func() error { _, err := s.Copy(id); return err },
		},
		"event": {
			"ArchivedLog": func() error { _, err := s.ArchivedLog(id); return err },
			"ReadLog":     func() error { _, err := s.ReadLog("fixture"); return err },
		},
		"round_file": {
			"ArchivedFile":  func() error { _, _, err := s.ArchivedFile(id, "001-report.md"); return err },
			"ArchivedFiles": func() error { _, err := s.ArchivedFiles(id); return err },
			"SavedFiles":    func() error { _, err := s.SavedFiles(id); return err },
		},
	} {
		if _, err := raw.Exec(`ALTER TABLE ` + table + ` RENAME TO gone_` + table); err != nil {
			t.Fatalf("take %s away: %v", table, err)
		}
		for name, call := range calls {
			if err := call(); err == nil || errors.Is(err, ErrNotFound) {
				t.Errorf("%s without %s = %v, want an error that is not a missing binding", name, table, err)
			}
		}
		if _, err := raw.Exec(`ALTER TABLE gone_` + table + ` RENAME TO ` + table); err != nil {
			t.Fatalf("give %s back: %v", table, err)
		}
	}
	if got, err := s.Load("fixture"); err != nil || !reflect.DeepEqual(got, b) {
		t.Errorf("the binding after all that = %+v, %v, want it untouched", got, err)
	}
}

// TestTextThatLooksLikeTheArchivedMarkIsNone pins that what a binding says about itself
// cannot make it archived: only the key of its document does.
func TestTextThatLooksLikeTheArchivedMarkIsNone(t *testing.T) {
	s := newStore(t)
	b := newBinding("api", "/repo")
	const mark = `"archived":true`
	b.Feature, b.Halt = mark, "{"+mark+"}"
	if err := s.Save(b); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if err := s.Delete("api"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if has, err := s.HasArchived("api"); err != nil || has {
		t.Errorf("HasArchived = %v, %v, want false", has, err)
	}
	if row, ok, err := testDB(t, s).Binding("api"); err != nil || !ok || row.ArchivedAt != nil {
		t.Errorf("Binding = %+v, %v, %v, want it not archived", row, ok, err)
	}
}
