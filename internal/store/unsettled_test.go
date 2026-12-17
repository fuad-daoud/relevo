package store

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/db/dbtest"
	"github.com/fuad-daoud/relevo/internal/entry"
)

// toldRounds is each entry of a round in the list, by its phase.
func toldRounds(t *testing.T, s *Store) (phases []string) {
	t.Helper()
	for _, e := range dbtest.Entries(t, testDB(t, s)) {
		if e.Kind != entry.KindRound {
			continue
		}
		var v entry.Round
		if err := json.Unmarshal(e.Value, &v); err != nil {
			t.Fatal(err)
		}
		phases = append(phases, string(v.Phase))
	}
	return phases
}

func wantToldRounds(t *testing.T, s *Store, when string, want ...string) {
	t.Helper()
	if got := toldRounds(t, s); !slices.Equal(got, want) {
		t.Errorf("%s: the list tells %v of the round, want %v", when, got, want)
	}
}

// sentRound is a store with webshop on its first round, which has its prompt.
func sentRound(t *testing.T) (*Store, Binding) {
	t.Helper()
	s := newStore(t)
	prompt := LogEntry{Round: 1, Direction: DirToBuilder, Kind: KindPrompt}
	if err := s.WithLock(func(tx *Tx) error { return tx.SaveWithLog(newBinding("webshop", "/repo"), prompt) }); err != nil {
		t.Fatal(err)
	}
	b, err := s.Load("webshop")
	if err != nil {
		t.Fatal(err)
	}
	return s, b
}

// TestWhatComesAfterACloseIsToldByThePass: each thing that is added to a closed round waits
// for the daemon's pass, and the pass waits for the round's last writer.
func TestWhatComesAfterACloseIsToldByThePass(t *testing.T) {
	s, b := sentRound(t)
	b, err := closeRound(t, s, b, "done\n")
	if err != nil {
		t.Fatal(err)
	}
	wantToldRounds(t, s, "the close", "started", "finished")

	if err := s.AppendLog("webshop", LogEntry{Round: 1, Direction: DirToMasterMind, Kind: KindSwitch, Note: "nothing is open"}); err != nil {
		t.Fatal(err)
	}
	wantToldRounds(t, s, "a line of the log without a pass", "started", "finished")

	b.Consults = []Consult{{ID: "c1", Round: 1, State: ConsultRunning}}
	if err := s.Save(b); err != nil {
		t.Fatal(err)
	}
	for _, note := range []string{"one", "two"} {
		if err := s.AppendLog("webshop", LogEntry{Round: 1, Direction: DirToMasterMind, Kind: KindSwitch, Note: note}); err != nil {
			t.Fatal(err)
		}
	}
	saveSettled(t, s, b)
	wantToldRounds(t, s, "a pass while a consult runs", "started", "finished")
	if st, err := s.TickState("webshop"); err != nil || st.RoundsOwing != 1 {
		t.Errorf("TickState = %+v, %v, want one round that owes news", st, err)
	}

	b.Consults = nil
	if err := s.Save(b); err != nil {
		t.Fatal(err)
	}
	saveSettled(t, s, b)
	saveSettled(t, s, b)
	wantToldRounds(t, s, "the pass after it", "started", "finished", "later")
	if st, err := s.TickState("webshop"); err != nil || st.RoundsOwing != 0 {
		t.Errorf("TickState = %+v, %v, want nothing owed", st, err)
	}
}

// TestACloseSavesTheBodyThatAFileIsAboutToHave: the close saves what it is given for a
// file, and the working copy that says the same later is no news. A file it has no row
// for is left alone.
func TestACloseSavesTheBodyThatAFileIsAboutToHave(t *testing.T) {
	s, b := sentRound(t)
	report := s.ReportPath("webshop", 1)
	write(t, report, "done\nand more\n")
	b.Round = 2
	bodies := map[string][]byte{report: []byte("done\n"), s.DonePath("webshop", 1): []byte("no such file")}
	if err := s.WithLock(func(tx *Tx) error {
		saved, err := tx.SaveClose(b, bodies, LogEntry{Round: 1, Direction: DirToMasterMind, Kind: KindReport})
		if err != nil {
			return err
		}
		if changed, err := tx.SaveWithOverlay(saved); changed || err != nil {
			t.Errorf("a second save of what the close returned = %v, %v, want no change", changed, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	wantSaved(t, s, "001-report.md", "done\n")
	if _, ok := savedAs(t, s, "001-done"); ok {
		t.Error("a file that is not there has a row")
	}
	write(t, report, "done\n")
	saveSettled(t, s, b)
	wantSaved(t, s, "001-report.md", "done\n")
	wantToldRounds(t, s, "the copy that follows", "started", "finished")
}

// TestARoundThatNeedsItsOwnerSaysWhy: also where the binding gives no reason, because the
// round has no other sign of it.
func TestARoundThatNeedsItsOwnerSaysWhy(t *testing.T) {
	b := newBinding("webshop", "/repo")
	b.State = StateNeedsYou
	for halt, want := range map[string]string{"": "needs_you", "no candidate is left": "no candidate is left"} {
		b.Halt = halt
		if got := RoundRow(b, nil, 1, nil).NeedsOwner; got == nil || *got != want {
			t.Errorf("with the halt %q the round says %v, want %q", halt, got, want)
		}
	}
	if got := RoundRow(b, nil, 2, nil).NeedsOwner; got != nil {
		t.Errorf("another round says %q", *got)
	}
}

// TestChainEventsPutWritesAllOrNone pins one transaction for a whole trace, and none for
// an empty one.
func TestChainEventsPutWritesAllOrNone(t *testing.T) {
	s, c := seededChainStore(t)
	put := func(name string, rows ...db.ChainEventRow) (n int, err error) {
		lerr := s.WithLock(func(tx *Tx) error { n, err = tx.ChainEventsPut(name, rows); return nil })
		if lerr != nil {
			t.Fatal(lerr)
		}
		return n, err
	}
	if n, err := put("nobody"); n != 0 || err != nil {
		t.Errorf("no rows = %d, %v, want nothing done", n, err)
	}
	first, second := chainEventFor(c), chainEventFor(c)
	first.Seq, second.Seq = 1, 2
	if _, err := put("nobody", first); err == nil {
		t.Error("the trace of a chain that is not there was put")
	}
	if n, err := put(c.Name, first, second); n != 2 || err != nil {
		t.Errorf("two rows = %d, %v", n, err)
	}
	if n, err := put(c.Name, first, second); n != 0 || err != nil {
		t.Errorf("the same two again = %d, %v", n, err)
	}
	third, fourth := second, second
	third.Seq, fourth.Seq = 3, 4
	raw := dbtest.RawOpen(t, db.SharedPath(s.StoresDir()))
	if _, err := raw.Exec(`CREATE TRIGGER broken BEFORE INSERT ON chain_event WHEN NEW.seq = 4 BEGIN SELECT RAISE(ABORT, 'broken'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := put(c.Name, third, fourth); err == nil {
		t.Error("a trace with a row that is refused was put")
	}
	var left int
	if err := raw.QueryRow(`SELECT count(*) FROM chain_event`).Scan(&left); err != nil || left != 2 {
		t.Errorf("the chain has %d events, %v, want the two from before", left, err)
	}
}
