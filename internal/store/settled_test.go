package store

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/db/dbtest"
	"github.com/fuad-daoud/relevo/internal/filestore"
	"github.com/fuad-daoud/relevo/internal/trail"
)

func write(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), bindingDirMode); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), bindingFileMode); err != nil {
		t.Fatal(err)
	}
}

func save(t *testing.T, s *Store, b Binding) Binding {
	t.Helper()
	if err := s.Save(b); err != nil {
		t.Fatalf("Save: %v", err)
	}
	b, err := s.Load(b.Name)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	return b
}

// savedAs is what the index gives for a name of webshop, whatever is in its
// directory; ok is false when no row has the name.
func savedAs(t *testing.T, s *Store, name string) (string, bool) {
	t.Helper()
	d, err := s.DB()
	if err != nil {
		t.Fatal(err)
	}
	rec, ok, err := d.RecordGet(s.owner, "webshop")
	if err != nil || !ok {
		t.Fatalf("RecordGet: %v, %v", ok, err)
	}
	body, ok, err := s.ArchivedFile(rec.ID, name)
	if err != nil {
		t.Fatalf("saved %s: %v", name, err)
	}
	return string(body), ok
}

func wantSaved(t *testing.T, s *Store, name, want string) {
	t.Helper()
	if got, ok := savedAs(t, s, name); !ok || got != want {
		t.Errorf("%s is saved as %q, %v; want %q", name, got, ok, want)
	}
}

func saveSettled(t *testing.T, s *Store, b Binding) int {
	t.Helper()
	var n int
	if err := s.WithLock(func(tx *Tx) (err error) {
		n, err = tx.SaveSettled(b)
		return err
	}); err != nil {
		t.Fatalf("SaveSettled: %v", err)
	}
	return n
}

func sealRoundOf(t *testing.T, s *Store, round int) {
	t.Helper()
	if err := s.WithLock(func(tx *Tx) error {
		_, err := tx.SealRound("webshop", round)
		return err
	}); err != nil {
		t.Fatalf("SealRound: %v", err)
	}
}

// TestTheSaveThatClosesARoundSavesItsFiles covers both ways a close is written, and
// that the open round's files are left to its own close.
func TestTheSaveThatClosesARoundSavesItsFiles(t *testing.T) {
	for name, closeRound := range map[string]func(*Tx, Binding) error{
		"save":          func(tx *Tx, b Binding) error { return tx.Save(b) },
		"save with log": func(tx *Tx, b Binding) error { return tx.SaveWithLog(b, LogEntry{Round: 1, Kind: KindReport}) },
	} {
		t.Run(name, func(t *testing.T) {
			s := newStore(t)
			b := save(t, s, newBinding("webshop", "/repo"))
			write(t, s.RunnerStreamPath("webshop", 1), "{}\n")
			write(t, filepath.Join(s.OutDir("webshop"), "001-report.md"), "the report\n")
			write(t, filepath.Join(s.OutDir("webshop"), "001-reviewer", "site", "index.html"), "<p>")
			write(t, filepath.Join(s.Dir("webshop"), "002-prompt.md"), "the next\n")

			b.Round = 2
			if err := s.WithLock(func(tx *Tx) error { return closeRound(tx, b) }); err != nil {
				t.Fatal(err)
			}
			wantSaved(t, s, "001-runner.jsonl", "{}\n")
			wantSaved(t, s, "001-report.md", "the report\n")
			wantSaved(t, s, "001-reviewer/site/index.html", "<p>")
			saveSettled(t, s, b)
			if body, ok := savedAs(t, s, "002-prompt.md"); ok {
				t.Errorf("a file of the open round is saved: %q", body)
			}
			if _, err := os.Stat(filepath.Join(s.OutDir("webshop"), "001-report.md")); err != nil {
				t.Errorf("the working copy went with the close: %v", err)
			}
		})
	}
}

// TestACloseThatFailsNamesNoFile pins that a round's rows and its close are one
// commit: the files may be there, but nothing says so.
func TestACloseThatFailsNamesNoFile(t *testing.T) {
	s := newStore(t)
	b := save(t, s, newBinding("webshop", "/repo"))
	write(t, filepath.Join(s.OutDir("webshop"), "001-report.md"), "the report\n")
	s.logCap = 1
	b.Round = 2
	err := s.WithLock(func(tx *Tx) error { return tx.SaveWithLog(b, LogEntry{Round: 1}, LogEntry{Round: 1}) })
	if err == nil {
		t.Fatal("a log over its cap was written")
	}
	if got, err := s.Load("webshop"); err != nil || got.Round != 1 {
		t.Errorf("Round = %d, %v; want 1", got.Round, err)
	}
	if _, ok := savedAs(t, s, "001-report.md"); ok {
		t.Error("the failed close named the round's file")
	}
}

// TestARoundClosesWhenItsFilesCannotBeSaved pins which of the two gives way: the round
// closes, the working copy stays the only copy, and the next pass saves it.
func TestARoundClosesWhenItsFilesCannotBeSaved(t *testing.T) {
	s := newStore(t)
	b := save(t, s, newBinding("webshop", "/repo"))
	report := filepath.Join(s.OutDir("webshop"), "001-report.md")
	write(t, report, "the report\n")
	folder := db.FilesDir(s.StoresDir())
	write(t, folder, "in the way")

	b.Round = 2
	b = save(t, s, b)
	if b.Round != 2 {
		t.Fatalf("Round = %d, want 2", b.Round)
	}
	if _, ok := savedAs(t, s, "001-report.md"); ok {
		t.Error("a row names a file that could not be saved")
	}
	if err := s.WithLock(func(tx *Tx) error { _, err := tx.SaveSettled(b); return err }); err == nil {
		t.Error("SaveSettled does not report what it could not save")
	}
	if err := s.WithLock(func(tx *Tx) error { _, err := tx.SealRound("webshop", 1); return err }); err == nil {
		t.Error("SealRound does not report what it could not save")
	}
	if body, err := os.ReadFile(report); err != nil || string(body) != "the report\n" {
		t.Fatalf("working copy = %q, %v", body, err)
	}

	if err := os.Remove(folder); err != nil {
		t.Fatal(err)
	}
	if n := saveSettled(t, s, b); n != 1 {
		t.Errorf("SaveSettled = %d rounds, want 1", n)
	}
	wantSaved(t, s, "001-report.md", "the report\n")
}

// TestNothingStillWrittenIsSaved goes through every file with a writer that can
// outlive the round: it waits until that writer has ended, and the rest does not wait
// for it. The log waits for the stream it is rendered from, so that one lies beside it.
func TestNothingStillWrittenIsSaved(t *testing.T) {
	const log = "half a li"
	for _, c := range []struct {
		file       string
		begin, end func(*Binding)
	}{
		{"001-runner.jsonl", func(b *Binding) { b.Builder.StreamRound = 1 }, func(b *Binding) { b.Builder.StreamRound = 2 }},
		{"001-builder.jsonl", func(b *Binding) { b.Builder.StreamRound = 1 }, func(b *Binding) { b.Builder.StreamRound = 2 }},
		{"001-builder.log", func(b *Binding) { b.Builder.StreamRound = 1 }, func(b *Binding) { b.Builder.StreamRound = 2 }},
		{"001-gate.log", func(b *Binding) { b.GateRun = &GateRun{Round: 1} }, func(b *Binding) { b.GateRun = nil }},
		{
			"001-served-check.log", func(b *Binding) { b.CheckRun = &CheckRun{Round: 1} },
			func(b *Binding) { b.CheckRun = &CheckRun{Round: 1, Result: "green"} },
		},
		{
			"001-aabbccdd-consult.jsonl",
			func(b *Binding) {
				b.Consults = []Consult{{ID: "aabbccdd", Round: 1, State: ConsultRunning}}
			},
			func(b *Binding) { b.Consults[0].State = ConsultDone },
		},
	} {
		t.Run(c.file, func(t *testing.T) {
			s := newStore(t)
			b := newBinding("webshop", "/repo")
			b = save(t, s, b)
			path := filepath.Join(s.Dir("webshop"), c.file)
			write(t, s.RunnerStreamPath("webshop", 1), "{}\n")
			write(t, path, log)
			write(t, filepath.Join(s.Dir("webshop"), "001-prompt.md"), "do it")
			b.Round = 2
			c.begin(&b)
			b = save(t, s, b)
			saveSettled(t, s, b)
			sealRoundOf(t, s, 1)
			wantSaved(t, s, "001-prompt.md", "do it")
			if body, ok := savedAs(t, s, c.file); ok {
				t.Errorf("%s is saved as %q while it is written", c.file, body)
			}
			if _, err := os.Stat(path); err != nil {
				t.Errorf("the working copy is gone: %v", err)
			}

			write(t, path, log+"ne\n")
			c.end(&b)
			b = save(t, s, b)
			if n := saveSettled(t, s, b); n != 1 {
				t.Errorf("SaveSettled = %d rounds, want 1", n)
			}
			wantSaved(t, s, c.file, log+"ne\n")
		})
	}
}

// TestARunningChainCheckKeepsItsLog is the same for a log that only the chain's own
// row names. A check of another round, or of another binding, holds nothing back.
func TestARunningChainCheckKeepsItsLog(t *testing.T) {
	s := newStore(t)
	b := newBinding("webshop", "/repo")
	if err := s.WithLock(func(tx *Tx) error {
		return tx.CreateChain(testStoreChain("x"), []Binding{b})
	}); err != nil {
		t.Fatalf("CreateChain: %v", err)
	}
	b.Round = 2
	b = save(t, s, b)
	check, cleanup := s.CheckLogPath("webshop", 1, 1), s.CleanupLogPath("webshop", 1, 2)
	write(t, check, "checking")
	write(t, cleanup, "cleaned")
	row := db.ChainCheckRow{Run: 1, Step: "check", Command: "make check", PID: 7, Log: check}
	put := func() {
		t.Helper()
		if err := s.WithLock(func(tx *Tx) error { return tx.ChainCheckPut("x", row) }); err != nil {
			t.Fatal(err)
		}
	}
	put()
	saveSettled(t, s, b)
	wantSaved(t, s, "001-cleanup-002.log", "cleaned")
	if body, ok := savedAs(t, s, "001-check-001.log"); ok {
		t.Errorf("the log of a running check is saved as %q", body)
	}
	row.Result = "green"
	put()
	row = db.ChainCheckRow{Run: 2, Step: "check", Command: "make check", PID: 8, Log: s.CheckLogPath("blog", 1, 1)}
	put()
	saveSettled(t, s, b)
	wantSaved(t, s, "001-check-001.log", "checking")
}

// breakIn runs a statement on the shared database from outside, to make a later one fail.
func breakIn(t *testing.T, s *Store, statement string) {
	t.Helper()
	if _, err := dbtest.RawOpen(t, db.SharedPath(s.StoresDir())).Exec(statement); err != nil {
		t.Fatal(err)
	}
}

// TestARoundThatCannotBeSavedHoldsBackOnlyItself has the first of two rounds fail, at
// the save that closes both and at the pass after it.
func TestARoundThatCannotBeSavedHoldsBackOnlyItself(t *testing.T) {
	t.Run("close", func(t *testing.T) {
		s := newStore(t)
		b := save(t, s, newBinding("webshop", "/repo"))
		check := s.CheckLogPath("webshop", 1, 1)
		write(t, check, "checking")
		write(t, filepath.Join(s.Dir("webshop"), "002-prompt.md"), "the second")
		// Only a round with a check's log asks for the checks that are running.
		breakIn(t, s, `ALTER TABLE chain_check RENAME TO away`)
		b.Round = 3
		save(t, s, b)
		wantSaved(t, s, "002-prompt.md", "the second")
		if body, ok := savedAs(t, s, "001-check-001.log"); ok {
			t.Errorf("the log is saved as %q with no word on whether its check runs", body)
		}
	})
	t.Run("pass", func(t *testing.T) {
		s := newStore(t)
		b := newBinding("webshop", "/repo")
		b.Round = 3
		b = save(t, s, b)
		write(t, filepath.Join(s.Dir("webshop"), "001-prompt.md"), "the first")
		write(t, filepath.Join(s.Dir("webshop"), "002-prompt.md"), "the second")
		breakIn(t, s, `CREATE TRIGGER refuse BEFORE INSERT ON round_file WHEN NEW.round = 1 BEGIN SELECT RAISE(ABORT, 'refused'); END`)
		if err := s.WithLock(func(tx *Tx) error {
			n, err := tx.SaveSettled(b)
			if n != 1 {
				t.Errorf("SaveSettled = %d rounds, want 1", n)
			}
			return err
		}); err == nil || !strings.Contains(err.Error(), "round 1") {
			t.Errorf("SaveSettled = %v, want the round that failed", err)
		}
		wantSaved(t, s, "002-prompt.md", "the second")
	})
}

// TestAFileThatWentAwayIsNoFailure pins the save of a round whose runner removed a file
// after it was listed, for the strict save too: there is nothing left to lose.
func TestAFileThatWentAwayIsNoFailure(t *testing.T) {
	s := newStore(t)
	save(t, s, newBinding("webshop", "/repo"))
	gone := s.GateLogPath("webshop", 1)
	write(t, gone, "ok\n")
	write(t, filepath.Join(s.Dir("webshop"), "001-prompt.md"), "do it")
	if err := s.WithLock(func(tx *Tx) error {
		files, err := s.roundFilesOfDir("webshop", 1)
		if err != nil || len(files) != 2 {
			t.Fatalf("roundFilesOfDir = %v, %v; want two", files, err)
		}
		if err := os.Remove(gone); err != nil {
			t.Fatal(err)
		}
		rows, err := tx.putDisk("webshop", files, true)
		if err == nil && (len(rows) != 1 || rows[0].Name != "001-prompt.md" || rows[0].Bytes != 5) {
			t.Errorf("rows = %+v, want the file that is there", rows)
		}
		return err
	}); err != nil {
		t.Errorf("putDisk: %v", err)
	}
}

func TestLateGateLogIsSavedOnce(t *testing.T) {
	s := newStore(t)
	b := save(t, s, newBinding("webshop", "/repo"))
	gate := s.GateLogPath("webshop", 1)
	// Both files are quiet long before the passes, so only the rows can hold back a
	// second save.
	quiet := time.Now().Add(-time.Hour)
	writeQuiet := func(path, body string) {
		t.Helper()
		write(t, path, body)
		if err := os.Chtimes(path, quiet, quiet); err != nil {
			t.Fatal(err)
		}
	}
	writeQuiet(gate, "running\n")
	writeQuiet(filepath.Join(s.OutDir("webshop"), "001-report.md"), "the report\n")
	b.Round = 2
	b.GateRun = &GateRun{PID: 7, Round: 1}
	b = save(t, s, b)
	if _, ok := savedAs(t, s, "001-gate.log"); ok {
		t.Error("the log of a running gate is saved")
	}

	writeQuiet(gate, "running\nok\n")
	b.GateRun = nil
	b = save(t, s, b)
	writes := dbtest.CountWrites(t, s.StoresDir())
	for range 3 {
		saveSettled(t, s, b)
	}
	wantSaved(t, s, "001-gate.log", "running\nok\n")
	// The round is one transaction, so its report's row is written once more with it.
	if got := writes.Rows(t); len(got) != 2 || got[0] != "INSERT round_file" || got[1] != "UPDATE round_file" {
		t.Errorf("three passes wrote %v, want one save of the round", got)
	}
	if _, err := os.Stat(gate); err != nil {
		t.Errorf("the working copy of the latest closed round is gone: %v", err)
	}
}

// TestAFileWrittenAfterItsSaveIsSavedAgain pins what makes the pass look at a file it
// saved before: another size, or the same size at another time.
func TestAFileWrittenAfterItsSaveIsSavedAgain(t *testing.T) {
	s := newStore(t)
	b := save(t, s, newBinding("webshop", "/repo"))
	report := filepath.Join(s.OutDir("webshop"), "001-report.md")
	write(t, report, "first\n")
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(report, old, old); err != nil {
		t.Fatal(err)
	}
	b.Round = 2
	b = save(t, s, b)
	for _, c := range []struct {
		body string
		at   time.Time
	}{{"longer than the first\n", old}, {"LONGER THAN THE FIRST\n", old.Add(time.Second)}} {
		write(t, report, c.body)
		if err := os.Chtimes(report, c.at, c.at); err != nil {
			t.Fatal(err)
		}
		if n := saveSettled(t, s, b); n != 1 {
			t.Errorf("SaveSettled = %d rounds, want 1", n)
		}
		wantSaved(t, s, "001-report.md", c.body)
	}
}

// TestWorkingCopyGoesOnlyWhenTheIndexHasIt covers each way the index may not hold what
// is on the disk when the copy is about to go.
func TestWorkingCopyGoesOnlyWhenTheIndexHasIt(t *testing.T) {
	for name, change := range map[string]struct {
		do   func(t *testing.T, s *Store, d *db.DB, recordID, path string)
		gone bool
	}{
		"as it was saved": {func(*testing.T, *Store, *db.DB, string, string) {}, true},
		"written to since, with the same size and mtime": {func(t *testing.T, _ *Store, _ *db.DB, _, path string) {
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			write(t, path, "THE REPORT\n")
			if err := os.Chtimes(path, time.Time{}, info.ModTime()); err != nil {
				t.Fatal(err)
			}
		}, false},
		"another row under its name": {func(t *testing.T, _ *Store, d *db.DB, recordID, _ string) {
			if err := index(d, recordID, []db.RoundFile{{Name: "001-report.md", Round: 1, Hash: strings.Repeat("0", 64)}}); err != nil {
				t.Fatal(err)
			}
		}, false},
		"no row": {func(t *testing.T, s *Store, _ *db.DB, recordID, _ string) {
			raw := dbtest.RawOpen(t, db.SharedPath(s.StoresDir()))
			if _, err := raw.Exec(`DELETE FROM round_file WHERE binding_id = ?`, recordID); err != nil {
				t.Fatal(err)
			}
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			s := newStore(t)
			b := save(t, s, newBinding("webshop", "/repo"))
			path := filepath.Join(s.OutDir("webshop"), "001-report.md")
			write(t, path, "the report\n")
			b.Round = 2
			save(t, s, b)
			d, err := s.DB()
			if err != nil {
				t.Fatal(err)
			}
			rec, _, err := d.RecordGet(s.owner, "webshop")
			if err != nil {
				t.Fatal(err)
			}
			change.do(t, s, d, rec.ID, path)
			if err := s.WithLock(func(tx *Tx) error {
				files, err := s.roundFilesOfDir("webshop", 1)
				tx.removeSaved(d, rec.ID, "webshop", files)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			want, err := os.ReadFile(path)
			if gone := errors.Is(err, fs.ErrNotExist); gone != change.gone {
				t.Fatalf("working copy gone = %v, %v; want %v", gone, err, change.gone)
			}

			// Whatever it was, the next seal saves what is there and takes the copy.
			sealRoundOf(t, s, 1)
			if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("the working copy stays after its seal: %v", err)
			}
			if !change.gone {
				wantSaved(t, s, "001-report.md", string(want))
			}
		})
	}
}

// TestAnUnsettledFileIsSavedByTheArchive pins that a file nobody ever
// settled is not lost with the directory.
func TestAnUnsettledFileIsSavedByTheArchive(t *testing.T) {
	s := newStore(t)
	b := newBinding("webshop", "/repo")
	b.Round, b.Builder.StreamRound = 2, 1
	save(t, s, b)
	write(t, s.RunnerStreamPath("webshop", 1), "killed in the mid")
	if _, err := s.Archive("webshop"); err != nil {
		t.Fatal(err)
	}
	archived, err := s.ListArchived()
	if err != nil || len(archived) != 1 {
		t.Fatalf("ListArchived = %d, %v", len(archived), err)
	}
	body, ok, err := s.ArchivedFile(archived[0].RecordID, "001-runner.jsonl")
	if err != nil || !ok || string(body) != "killed in the mid" {
		t.Errorf("ArchivedFile = %q, %v, %v", body, ok, err)
	}
}

// TestADrainedStreamIsSavedAtTheClose is the stream's own rule at the close: it carries its exit
// trailer and the cursor has read it.
func TestADrainedStreamIsSavedAtTheClose(t *testing.T) {
	s := newStore(t)
	b := save(t, s, newBinding("webshop", "/repo"))
	stream := "{}\n" + trail.ExitTrailer + "0\n"
	write(t, s.RunnerStreamPath("webshop", 1), stream)
	b.Round, b.Builder.StreamRound, b.Builder.StreamOffset = 2, 1, int64(len(stream))
	save(t, s, b)
	wantSaved(t, s, "001-runner.jsonl", stream)
}

// TestSavedFilesThatCannotBeReadAreNotMissing pins the answer for a row whose file is
// damaged, gone or closed to us: an error, and not the one that means there never was such a file.
func TestSavedFilesThatCannotBeReadAreNotMissing(t *testing.T) {
	for name, spoil := range map[string]struct {
		do   func(path string) error
		want error
	}{
		"gone":    {os.Remove, filestore.ErrMissing},
		"damaged": {func(path string) error { return os.WriteFile(path, []byte("other"), 0o600) }, filestore.ErrDamaged},
		"closed":  {func(path string) error { return os.Chmod(path, 0) }, fs.ErrPermission},
	} {
		t.Run(name, func(t *testing.T) {
			if name == "closed" && os.Geteuid() == 0 {
				t.Skip("root opens every file")
			}
			s := newStore(t)
			b := save(t, s, newBinding("webshop", "/repo"))
			path := s.ReportPath("webshop", 1)
			write(t, path, "the report\n")
			b.Round = 3
			save(t, s, b)
			sealRoundOf(t, s, 1)
			if body, err := s.ReadFile(path); err != nil || !bytes.Equal(body, []byte("the report\n")) {
				t.Fatalf("ReadFile = %q, %v", body, err)
			}
			stored := storedFiles(t, s)
			if len(stored) != 1 {
				t.Fatalf("stored files = %v, want one", stored)
			}
			if err := spoil.do(stored[0]); err != nil {
				t.Fatal(err)
			}
			if _, err := s.ReadFile(path); !errors.Is(err, spoil.want) || errors.Is(err, fs.ErrNotExist) || errors.Is(err, ErrUnreadableOutput) {
				t.Errorf("ReadFile = %v, want %v", err, spoil.want)
			}
			if _, err := s.Archive("webshop"); err != nil {
				t.Fatal(err)
			}
			archived, err := s.ListArchived()
			if err != nil || len(archived) != 1 {
				t.Fatalf("ListArchived = %d, %v", len(archived), err)
			}
			if _, ok, err := s.ArchivedFile(archived[0].RecordID, "001-report.md"); ok || !errors.Is(err, spoil.want) {
				t.Errorf("ArchivedFile = %v, %v; want %v", ok, err, spoil.want)
			}
		})
	}
}

func storedFiles(t *testing.T, s *Store) []string {
	t.Helper()
	stored, err := filepath.Glob(filepath.Join(db.FilesDir(s.StoresDir()), "??", "*"))
	if err != nil {
		t.Fatal(err)
	}
	return stored
}

// TestDeleteSavesNothing pins that a delete adds no file to the files folder, where
// nothing would name it.
func TestDeleteSavesNothing(t *testing.T) {
	s := newStore(t)
	b := save(t, s, newBinding("webshop", "/repo"))
	write(t, s.ReportPath("webshop", 1), "the report\n")
	b.Round = 2
	save(t, s, b)
	write(t, filepath.Join(s.Dir("webshop"), "002-prompt.md"), "never saved")
	before := storedFiles(t, s)
	if err := s.Delete("webshop"); err != nil {
		t.Fatal(err)
	}
	if after := storedFiles(t, s); len(before) != 1 || !slices.Equal(after, before) {
		t.Errorf("stored files = %v after the delete, %v before it; want the one", after, before)
	}
	if _, err := os.Stat(s.Dir("webshop")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the directory stays: %v", err)
	}
}

// TestADeleteThatCannotRemoveTheDirectoryCanBeRetried pins which of the two goes
// first: while round files are left, so is the record to delete them through.
func TestADeleteThatCannotRemoveTheDirectoryCanBeRetried(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root removes from any directory")
	}
	s := newStore(t)
	save(t, s, newBinding("webshop", "/repo"))
	write(t, filepath.Join(s.Dir("webshop"), "001-reviewer", "notes.md"), "notes")
	locked := filepath.Join(s.Dir("webshop"), "001-reviewer")
	if err := os.Chmod(locked, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, bindingDirMode) })
	if err := s.Delete("webshop"); err == nil {
		t.Error("a delete that left files behind says it is done")
	}
	if _, err := s.Load("webshop"); err != nil {
		t.Errorf("the record went without its files: %v", err)
	}
	if err := os.Chmod(locked, bindingDirMode); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete("webshop"); err != nil {
		t.Errorf("the second delete: %v", err)
	}
	if _, err := s.Load("webshop"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Load = %v, want ErrNotFound", err)
	}
}

// TestAFileThatCannotBeOpenedHoldsBackOnlyItself goes through every save of a round
// with such a file in it: the others are saved, its working copy stays, and it is
// neither tried on every pass nor dropped by an archive.
func TestAFileThatCannotBeOpenedHoldsBackOnlyItself(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root opens every file")
	}
	s := newStore(t)
	b := save(t, s, newBinding("webshop", "/repo"))
	report := filepath.Join(s.OutDir("webshop"), "001-report.md")
	write(t, report, "the report\n")
	key := filepath.Join(s.OutDir("webshop"), "001-reviewer", "x.key")
	write(t, key, "key")
	if err := os.Chmod(key, 0); err != nil {
		t.Fatal(err)
	}

	b.Round = 2
	b = save(t, s, b)
	wantSaved(t, s, "001-report.md", "the report\n")
	if n := saveSettled(t, s, b); n != 0 {
		t.Errorf("SaveSettled = %d rounds with nothing new to open, want 0", n)
	}
	write(t, filepath.Join(s.Dir("webshop"), "001-gate.log"), "ok\n")
	if n := saveSettled(t, s, b); n != 1 {
		t.Errorf("SaveSettled = %d rounds, want 1", n)
	}
	wantSaved(t, s, "001-gate.log", "ok\n")

	sealRoundOf(t, s, 1)
	if _, err := os.Stat(report); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the seal left the report's working copy: %v", err)
	}
	if _, err := s.Archive("webshop"); !errors.Is(err, fs.ErrPermission) {
		t.Errorf("Archive = %v, want the file it cannot save", err)
	}
	if _, err := os.Stat(key); err != nil {
		t.Fatalf("the only copy is gone: %v", err)
	}
	if body, ok := savedAs(t, s, "001-reviewer/x.key"); ok {
		t.Errorf("a file that cannot be opened is saved as %q", body)
	}

	if err := os.Chmod(key, bindingFileMode); err != nil {
		t.Fatal(err)
	}
	if n := saveSettled(t, s, b); n != 1 {
		t.Errorf("SaveSettled = %d rounds once the file opens, want 1", n)
	}
	wantSaved(t, s, "001-reviewer/x.key", "key")
}

// TestAFileStillWrittenToIsNotSavedOnEveryPass pins that a file that keeps growing in a
// closed round is stored once and again when it is quiet, and that the seal takes it as
// it is.
func TestAFileStillWrittenToIsNotSavedOnEveryPass(t *testing.T) {
	s := newStore(t)
	b := save(t, s, newBinding("webshop", "/repo"))
	log := filepath.Join(s.OutDir("webshop"), "001-reviewer", "server.log")
	body := "up\n"
	write(t, log, body)
	b.Round = 2
	b = save(t, s, b)
	for range 5 {
		body += "a request\n"
		write(t, log, body)
		if n := saveSettled(t, s, b); n != 0 {
			t.Errorf("SaveSettled = %d rounds while the file grows, want 0", n)
		}
	}
	if stored := storedFiles(t, s); len(stored) != 1 {
		t.Errorf("stored files = %v, want one", stored)
	}
	quiet := time.Now().Add(-2 * quietAfter)
	if err := os.Chtimes(log, quiet, quiet); err != nil {
		t.Fatal(err)
	}
	if n := saveSettled(t, s, b); n != 1 {
		t.Errorf("SaveSettled = %d rounds once the file is quiet, want 1", n)
	}
	wantSaved(t, s, "001-reviewer/server.log", body)

	write(t, log, body+"the last\n")
	sealRoundOf(t, s, 1)
	wantSaved(t, s, "001-reviewer/server.log", body+"the last\n")
}
