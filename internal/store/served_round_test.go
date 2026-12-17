package store

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/filestore"
)

// confirmServed confirms one round of a live binding for the one machine there is.
func confirmServed(t *testing.T, s *Store, name string, round int) {
	t.Helper()
	if err := s.WithLock(func(tx *Tx) error {
		return tx.ConfirmRound(bindingRow(t, s, name).ID, round, "hash", []string{"m1"}, 1, time.Now())
	}); err != nil {
		t.Fatalf("ConfirmRound: %v", err)
	}
}

// servedWebshop is a binding held for client c1 whose round 1 has closed.
func servedWebshop(t *testing.T) (*Store, Binding, string) {
	t.Helper()
	s := newStore(t)
	s.owner = "c1"
	b := newBinding("webshop", "/srv/tree")
	b.Owner, b.Serve = "c1", &ServeFacts{RepoID: "r", BareRepo: "/srv/r.git"}
	b = save(t, s, b)
	write(t, filepath.Join(s.Dir("webshop"), "001-prompt.md"), "do it")
	b.Round, b.Serve.ClosedRound = 2, 1
	b = save(t, s, b)
	return s, b, bindingRow(t, s, "webshop").ID
}

func settledRound(s *Store, id string, round int) (r SettledRound, err error) {
	err = s.WithLock(func(tx *Tx) error {
		r, err = tx.SettledRound(id, round)
		return err
	})
	return r, err
}

func fileNames(files []db.RoundFile) []string {
	var out []string
	for _, f := range files {
		out = append(out, f.Name)
	}
	return out
}

// TestARoundIsWholeOnlyWhenNothingWritesIt goes through everything that may still write
// to a closed round, whether it has left a file yet or not: the round is not given
// until that has ended, and then with what it wrote.
func TestARoundIsWholeOnlyWhenNothingWritesIt(t *testing.T) {
	for what, c := range map[string]struct {
		file       string
		begin, end func(*Binding)
	}{
		"its stream": {"001-runner.jsonl", func(b *Binding) { b.Builder.StreamRound = 1 }, func(b *Binding) { b.Builder.StreamRound = 2 }},
		"its gate":   {"001-gate.log", func(b *Binding) { b.GateRun = &GateRun{Round: 1} }, func(b *Binding) { b.GateRun = nil }},
		"a check": {"001-served-check.log", func(b *Binding) { b.CheckRun = &CheckRun{Round: 1} },
			func(b *Binding) { b.CheckRun = &CheckRun{Round: 1, Result: "green"} }},
		"a consult": {"001-aabbccdd-consult.jsonl",
			func(b *Binding) { b.Consults = []Consult{{ID: "aabbccdd", Round: 1, State: ConsultRunning}} },
			func(b *Binding) { b.Consults[0].State = ConsultDone }},
	} {
		t.Run(what, func(t *testing.T) {
			s, b, id := servedWebshop(t)
			c.begin(&b)
			b = save(t, s, b)
			path := filepath.Join(s.Dir("webshop"), c.file)
			if what != "its stream" { // a stream that is missing has nothing to write
				if _, err := settledRound(s, id, 1); !errors.Is(err, ErrRoundNotSettled) {
					t.Errorf("before %s wrote anything: %v, want ErrRoundNotSettled", what, err)
				}
			}
			write(t, path, "half")
			if _, err := settledRound(s, id, 1); !errors.Is(err, ErrRoundNotSettled) {
				t.Errorf("while %s writes: %v, want ErrRoundNotSettled", what, err)
			}
			c.end(&b)
			save(t, s, b)
			write(t, path, "half and half")
			// Nothing saved the file yet, and the round is complete with it all the same.
			got, err := settledRound(s, id, 1)
			if err != nil {
				t.Fatalf("SettledRound: %v", err)
			}
			if names := fileNames(got.Files); !slices.Contains(names, c.file) || !slices.Contains(names, "001-prompt.md") {
				t.Errorf("files = %q, want the prompt and %s", names, c.file)
			}
			wantSaved(t, s, c.file, "half and half")
		})
	}
}

// TestAKilledRunnersOutputIsWhole pins that a stream whose supervisor was killed too, and
// which therefore never says that it ended, holds its round back for a while only.
func TestAKilledRunnersOutputIsWhole(t *testing.T) {
	s, b, id := servedWebshop(t)
	b.Builder.StreamRound = 1
	b = save(t, s, b)
	path := s.StreamPath("webshop", 1)
	write(t, path, "no end")
	if _, err := settledRound(s, id, 1); !errors.Is(err, ErrRoundNotSettled) {
		t.Errorf("a stream written just now = %v, want ErrRoundNotSettled", err)
	}
	old := time.Now().Add(-2 * staleStreamAfter)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	if got, err := settledRound(s, id, 1); err != nil || !slices.Contains(fileNames(got.Files), "001-runner.jsonl") {
		t.Errorf("an old stream nobody writes = %q, %v, want it named", fileNames(got.Files), err)
	}
	b.Builder.PID = 7
	save(t, s, b)
	if _, err := settledRound(s, id, 1); !errors.Is(err, ErrRoundNotSettled) {
		t.Errorf("an old stream of a live process = %v, want ErrRoundNotSettled", err)
	}
}

// TestARunningChainCheckKeepsTheRoundOpen is the same for a check that only the chain's
// own row names, before its log exists.
func TestARunningChainCheckKeepsTheRoundOpen(t *testing.T) {
	s, _, id := servedWebshop(t)
	chain := testStoreChain("webshop")
	chain.Owner = "c1"
	if err := s.WithLock(func(tx *Tx) error { return tx.CreateChain(chain, nil) }); err != nil {
		t.Fatalf("CreateChain: %v", err)
	}
	row := db.ChainCheckRow{Run: 1, Step: "check", Command: "make check", PID: 7, Log: s.CheckLogPath("webshop", 1, 1)}
	put := func() {
		t.Helper()
		if err := s.WithLock(func(tx *Tx) error { return tx.ChainCheckPut("webshop", row) }); err != nil {
			t.Fatal(err)
		}
	}
	put()
	if _, err := settledRound(s, id, 1); !errors.Is(err, ErrRoundNotSettled) {
		t.Errorf("SettledRound while the chain's check runs = %v, want ErrRoundNotSettled", err)
	}
	row.Result = "green"
	put()
	if _, err := settledRound(s, id, 1); err != nil {
		t.Errorf("SettledRound after the check: %v", err)
	}
}

// TestTheRoundInProgressIsNeverSettled pins that a round which has not closed is given
// only once its binding is done, and then with the files nothing saved before.
func TestTheRoundInProgressIsNeverSettled(t *testing.T) {
	s, b, id := servedWebshop(t)
	write(t, filepath.Join(s.Dir("webshop"), "002-prompt.md"), "and that")
	if _, err := settledRound(s, id, 2); !errors.Is(err, ErrNotFound) {
		t.Errorf("a round nobody waits for = %v, want ErrNotFound", err)
	}
	if err := s.WithLock(func(tx *Tx) error {
		return tx.AppendLog("webshop", LogEntry{TS: time.Now(), Round: 2, Direction: DirToBuilder, Kind: KindPrompt})
	}); err != nil {
		t.Fatal(err)
	}
	b.State, b.Builder.PID = StateDone, 7
	b = save(t, s, b)
	if _, err := settledRound(s, id, 2); !errors.Is(err, ErrRoundNotSettled) {
		t.Errorf("a round whose runner may be alive = %v, want ErrRoundNotSettled", err)
	}
	b.Builder.PID = 0
	b = save(t, s, b)
	got, err := settledRound(s, id, 2)
	if err != nil || !slices.Equal(fileNames(got.Files), []string{"002-prompt.md"}) || len(got.Events) != 1 {
		t.Errorf("round 2 of a done binding = %+v, %v, want its prompt and its entry", got, err)
	}
	b.State = StateActive
	save(t, s, b)
	if _, err := settledRound(s, id, 2); !errors.Is(err, ErrRoundNotSettled) {
		t.Errorf("a round that goes on = %v, want ErrRoundNotSettled", err)
	}
}

// TestOnlyTheOwnersRoundsAreGiven pins that a record id alone opens nothing.
func TestOnlyTheOwnersRoundsAreGiven(t *testing.T) {
	s, _, id := servedWebshop(t)
	other := NewShared(s.root, "c2", testDB(t, s))
	if _, err := settledRound(other, id, 1); !errors.Is(err, ErrNotFound) {
		t.Errorf("another client's round = %v, want ErrNotFound", err)
	}
	if _, err := settledRound(s, "01NOBODY", 1); !errors.Is(err, ErrNotFound) {
		t.Errorf("no binding's round = %v, want ErrNotFound", err)
	}
}

// TestARemovedBindingsRoundsWaitAndThenGo pins the way of a binding off the live list:
// its rounds are still given whole under its id while another binding has its name, and
// it is purged only after the last of them is confirmed.
func TestARemovedBindingsRoundsWaitAndThenGo(t *testing.T) {
	s, b, id := servedWebshop(t)
	if _, err := s.Archive("webshop"); err != nil {
		t.Fatal(err)
	}
	b.Round, b.Serve.ClosedRound = 1, 0
	save(t, s, b)
	got, err := settledRound(s, id, 1)
	if err != nil || !slices.Equal(fileNames(got.Files), []string{"001-prompt.md"}) || got.Binding.Binding.Name != "webshop" {
		t.Fatalf("round 1 of the removed binding = %+v, %v", got, err)
	}
	waiting, err := s.WaitingRounds()
	if err != nil || len(waiting) != 1 || waiting[0].BindingID != id || !waiting[0].Removed {
		t.Errorf("WaitingRounds = %+v, %v, want the removed binding's round", waiting, err)
	}
	if removed, err := s.RemovedServed(); err != nil || len(removed) != 1 || removed[0].RecordID != id || removed[0].ArchivedAt.IsZero() {
		t.Errorf("RemovedServed = %+v, %v", removed, err)
	}
	purge := func() error { return s.WithLock(func(tx *Tx) error { return tx.Purge(id) }) }
	if err := purge(); !errors.Is(err, db.ErrNotPurgeable) {
		t.Errorf("purge before the confirmation = %v, want a refusal", err)
	}
	confirm := func(tx *Tx) error { return tx.ConfirmRound(id, 1, "h", []string{"m1"}, 1, time.Now()) }
	if err := s.WithLock(confirm); err != nil {
		t.Fatal(err)
	}
	if err := s.WithLock(func(tx *Tx) error { return tx.UnconfirmRound(id, 1) }); err != nil {
		t.Fatal(err)
	}
	if err := purge(); !errors.Is(err, db.ErrNotPurgeable) {
		t.Errorf("purge after the confirmation was taken back = %v, want a refusal", err)
	}
	if err := s.WithLock(confirm); err != nil {
		t.Fatal(err)
	}
	if err := purge(); err != nil {
		t.Errorf("purge of a confirmed binding: %v", err)
	}
	if rounds, err := s.ServedRounds(id); err != nil || len(rounds) != 0 {
		t.Errorf("ServedRounds after the purge = %+v, %v", rounds, err)
	}
}

// TestASavedFileOpensByItsHash pins the one way contents are read by hash, and that a
// damaged file is an error and never part of one.
func TestASavedFileOpensByItsHash(t *testing.T) {
	s, _, id := servedWebshop(t)
	files, err := s.SavedFiles(id)
	if err != nil || len(files) != 1 {
		t.Fatalf("SavedFiles = %+v, %v", files, err)
	}
	r, err := s.OpenSaved(files[0].Hash)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(r)
	_ = r.Close()
	if string(body) != "do it" {
		t.Errorf("contents = %q", body)
	}
	if _, err := s.OpenSaved(strings.Repeat("0", 64)); !errors.Is(err, filestore.ErrMissing) {
		t.Errorf("a hash nobody saved = %v, want ErrMissing", err)
	}
	stored, _ := filepath.Glob(filepath.Join(db.FilesDir(s.StoresDir()), files[0].Hash[:2], files[0].Hash+"*"))
	for _, path := range stored {
		if err := os.WriteFile(path, []byte("rubbish"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.OpenSaved(files[0].Hash); !errors.Is(err, filestore.ErrDamaged) {
		t.Errorf("a damaged file = %v, want ErrDamaged", err)
	}
	empty := New(t.TempDir())
	if _, err := empty.OpenSaved(files[0].Hash); !errors.Is(err, filestore.ErrMissing) {
		t.Errorf("a store without files = %v, want ErrMissing", err)
	}
}

// TestAFileThatIsWrittenAgainHoldsTheRoundBack pins a saved file that changes: the round
// is given with its new contents, and only once it has been left alone.
func TestAFileThatIsWrittenAgainHoldsTheRoundBack(t *testing.T) {
	s, _, id := servedWebshop(t)
	path := s.CheckLogPath("webshop", 1, 1)
	write(t, path, "first")
	if _, err := settledRound(s, id, 1); err != nil {
		t.Fatal(err)
	}
	write(t, path, "first and more")
	if _, err := settledRound(s, id, 1); !errors.Is(err, ErrRoundNotSettled) {
		t.Errorf("a file written just now = %v, want ErrRoundNotSettled", err)
	}
	old := time.Now().Add(-2 * quietAfter)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	if _, err := settledRound(s, id, 1); err != nil {
		t.Errorf("a quiet file: %v", err)
	}
	wantSaved(t, s, filepath.Base(path), "first and more")
}

// TestAFileThatCannotBeOpenedIsToldOf pins that a server names no round as whole while it
// cannot read one of its files, and that the same on the collecting machine, where
// nothing is deleted for it, keeps no round away.
func TestAFileThatCannotBeOpenedIsToldOf(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root opens any file")
	}
	s, _, id := servedWebshop(t)
	path := s.CheckLogPath("webshop", 1, 1)
	write(t, path, "shut")
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := settledRound(s, id, 1); err == nil || errors.Is(err, ErrRoundNotSettled) || !strings.Contains(err.Error(), filepath.Base(path)) {
		t.Errorf("SettledRound = %v, want an error that names the file", err)
	}
	if err := take(s, CollectedRound{RecordID: id, Round: 1, Manifest: []byte("{}")}); err != nil {
		t.Errorf("TakeRound beside an unreadable file of this machine: %v", err)
	}
}
