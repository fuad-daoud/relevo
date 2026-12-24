package store

import (
	"errors"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/db/dbtest"
)

// startRunner records the start of a part of b, as a relevo that dies right after would.
func startRunner(t *testing.T, s *Store, r RunnerStart) {
	t.Helper()
	r.Token, r.At = "a-token", time.Now()
	if err := s.WithLock(func(tx *Tx) error { _, err := tx.RunnerStarting(r); return err }); err != nil {
		t.Fatalf("RunnerStarting: %v", err)
	}
}

// settling has every start of s settled by fn from here on.
func settling(s *Store, fn func(*Tx, Runner) error) {
	s.SetRunnerSettler(func(tx *Tx, open []Runner) (left []Runner) {
		for _, r := range open {
			if err := fn(tx, r); err != nil {
				left = append(left, r)
			}
		}
		return left
	})
}

func runnerRows(t *testing.T, s *Store, id string) []db.Runner {
	t.Helper()
	d, err := s.DB()
	if err != nil {
		t.Fatal(err)
	}
	rows, err := d.RunnersOf(id)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

func bindingID(t *testing.T, s *Store, name string) string {
	t.Helper()
	d, err := s.DB()
	if err != nil {
		t.Fatal(err)
	}
	id, err := s.liveID(d, name)
	if err != nil || id == "" {
		t.Fatalf("liveID = %q, %v", id, err)
	}
	return id
}

// TestEveryPartIsAdopted goes through the parts of a binding, as each names its process
// in a place of its own, and back: a record that names the process no more has no row.
func TestEveryPartIsAdopted(t *testing.T) {
	for part, at := range map[string]struct {
		open  func(*Binding)
		ended func(*Binding)
	}{
		PartRound: {func(*Binding) {}, func(b *Binding) { b.Builder.PID = 0 }},
		PartGate:  {func(b *Binding) { b.GateRun = &GateRun{Round: 1} }, func(b *Binding) { b.GateRun = nil }},
		PartCheck: {func(b *Binding) { b.CheckRun = &CheckRun{ID: "c1"} }, func(b *Binding) { b.CheckRun.Result = "pass" }},
		PartConsult("7f"): {
			func(b *Binding) { b.Consults = []Consult{{ID: "7e"}, {ID: "7f", Round: 1, State: ConsultRunning}} },
			func(b *Binding) { b.Consults[1].State = ConsultDone },
		},
	} {
		t.Run(part, func(t *testing.T) {
			s := newStore(t)
			b := save(t, s, newBinding("webshop", "/repo"))
			id := bindingID(t, s, "webshop")
			at.open(&b)
			startRunner(t, s, RunnerStart{Part: part, Binding: &b, Entries: []LogEntry{{Round: 1, Kind: KindGate}}})
			settling(s, func(tx *Tx, r Runner) error {
				if r.Name() != "webshop" || r.Round != 1 || r.Part != part {
					t.Errorf("open start = %s of round %d of %q", r.Part, r.Round, r.Name())
				}
				return tx.RunnerAdopt(r, 41, 42)
			})
			if err := s.SettleRunners(); err != nil {
				t.Fatal(err)
			}
			got, err := s.Load("webshop")
			if err != nil || processOf(got, part) != (processRef{PID: 41, StartedAt: 42}) {
				t.Errorf("the binding names %+v, %v", processOf(got, part), err)
			}
			if log, err := s.ReadLog("webshop"); err != nil || len(log) != 1 {
				t.Errorf("log = %d entries, %v, want 1", len(log), err)
			}
			if rows := runnerRows(t, s, id); len(rows) != 1 || rows[0].Intent != "" || rows[0].PID != 41 {
				t.Errorf("rows = %+v, want one that is settled", rows)
			}
			at.ended(&got)
			save(t, s, got)
			if rows := runnerRows(t, s, id); len(rows) != 0 {
				t.Errorf("rows after the end = %+v", rows)
			}
		})
	}
}

func TestAStartNeedsARecordToBelongTo(t *testing.T) {
	s := newStore(t)
	save(t, s, newBinding("webshop", "/repo"))
	ghost := newBinding("ghost", "/repo")
	if err := s.WithLock(func(tx *Tx) error {
		if _, err := tx.RunnerStarting(RunnerStart{Part: PartRound}); err == nil {
			t.Error("a start with nothing to save was recorded")
		}
		if _, err := tx.RunnerStarting(RunnerStart{Part: PartRound, Binding: &ghost}); !errors.Is(err, ErrNotFound) {
			t.Errorf("a start of a binding that is not saved = %v, want ErrNotFound", err)
		}
		if err := tx.RunnerForget("ghost", PartRound, 1); err != nil {
			t.Errorf("RunnerForget of a binding that is gone = %v", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// TestAPartTheIntentLacksIsNotAdopted: the row stays, so the process is not lost.
func TestAPartTheIntentLacksIsNotAdopted(t *testing.T) {
	s := newStore(t)
	b := save(t, s, newBinding("webshop", "/repo"))
	startRunner(t, s, RunnerStart{Part: PartConsult("7f"), Binding: &b})
	var got error
	settling(s, func(tx *Tx, r Runner) error {
		got = tx.RunnerAdopt(r, 41, 42)
		return got
	})
	if err := s.SettleRunners(); err != nil {
		t.Fatal(err)
	}
	if got == nil || len(runnerRows(t, s, bindingID(t, s, "webshop"))) != 1 {
		t.Errorf("RunnerAdopt = %v, want an error and the row kept", got)
	}
}

// TestARowNobodyCanReadStopsOnlyItsOwnPart covers a start whose intent is damaged. No
// command may fail for it, and the part must not be started beside it.
func TestARowNobodyCanReadStopsOnlyItsOwnPart(t *testing.T) {
	for _, intent := range []string{`{`, `{}`} {
		s := newStore(t)
		b := save(t, s, newBinding("webshop", "/repo"))
		startRunner(t, s, RunnerStart{Part: PartRound, Binding: &b})
		raw := dbtest.RawOpen(t, db.PrivatePath(s.StoresDir()))
		if _, err := raw.Exec(`UPDATE runner SET intent = ?`, intent); err != nil {
			t.Fatal(err)
		}
		settling(s, func(_ *Tx, r Runner) error {
			t.Errorf("the settler got %+v", r.Round)
			return nil
		})
		for range 2 {
			if err := s.WithLock(func(tx *Tx) error {
				if _, err := tx.RunnerStarting(RunnerStart{Part: PartRound, Binding: &b}); !errors.Is(err, db.ErrRunnerOpen) {
					t.Errorf("a second start = %v, want ErrRunnerOpen", err)
				}
				_, err := tx.RunnerStarting(RunnerStart{Part: PartGate, Binding: &b})
				if err != nil && !errors.Is(err, db.ErrRunnerOpen) {
					t.Errorf("another part = %v", err)
				}
				return tx.RunnerForget("webshop", PartGate, 1)
			}); err != nil {
				t.Fatal(err)
			}
		}
		// A save that names the process cannot compare it, and goes through.
		b.Builder.PID = 41
		save(t, s, b)
	}
}

func startedCheck(t *testing.T, s *Store) db.ChainRow {
	t.Helper()
	save(t, s, newBinding("shop", "/shop"))
	c := db.ChainRow{ID: db.NewID(), Name: "shop", Status: "running", Phase: "build", Step: "building", Plan: 1, Plans: 1, Builder: "shop", CreatedAt: time.Now(), UpdatedAt: time.Now()}
	row := db.ChainCheckRow{ChainID: c.ID, Run: 1, Step: "check", Command: "true", Result: ChainCheckStarting, CreatedAt: time.Now()}
	if err := s.WithLock(func(tx *Tx) error {
		return errors.Join(tx.ChainPut(c), tx.ChainCheckPut("shop", row))
	}); err != nil {
		t.Fatal(err)
	}
	row.Result = ""
	startRunner(t, s, RunnerStart{Part: PartCheck, Chain: "shop", Check: &row})
	return c
}

// savedCheck has the check on record name a process while its start is still open.
func savedCheck(pid int, startedAt int64) func(*testing.T, *Store) {
	return func(t *testing.T, s *Store) {
		t.Helper()
		d, err := s.DB()
		if err != nil {
			t.Fatal(err)
		}
		if err := d.Tx(func(tx *db.Tx) error {
			c, err := s.Chain("shop")
			return errors.Join(err, tx.ChainCheckPut(db.ChainCheckRow{ChainID: c.ID, Run: 1, Step: "check", PID: pid, StartedAt: startedAt, CreatedAt: time.Now()}))
		}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestAChainCheckIsAdopted(t *testing.T) {
	type outcome struct {
		err      error
		orphaned bool
		pid      int
		result   string
		open     int
	}
	put := func(t *testing.T, s *Store, change func(*db.ChainCheckRow)) {
		t.Helper()
		if err := s.WithLock(func(tx *Tx) error {
			row, err := tx.ChainCheck("shop", 1)
			if err != nil {
				return err
			}
			change(&row)
			return tx.ChainCheckPut("shop", row)
		}); err != nil {
			t.Fatal(err)
		}
	}
	for name, tc := range map[string]struct {
		before func(*testing.T, *Store)
		want   outcome
	}{
		"as the start left it": {func(*testing.T, *Store) {}, outcome{pid: 41}},
		"ended by a human": {func(t *testing.T, s *Store) {
			put(t, s, func(r *db.ChainCheckRow) { r.Result = "stopped" })
		}, outcome{err: ErrStartOutdated, orphaned: true, result: "stopped", open: 1}},
		"another process took its place": {func(t *testing.T, s *Store) {
			s2 := New(s.Root())
			defer func() { _ = s2.Close() }()
			d, err := s2.DB()
			if err != nil {
				t.Fatal(err)
			}
			// Past the store, which would settle the start with it.
			if err := d.Tx(func(tx *db.Tx) error {
				c, err := s2.Chain("shop")
				return errors.Join(err, tx.ChainCheckPut(db.ChainCheckRow{ChainID: c.ID, Run: 1, Step: "check", PID: 9, StartedAt: 9, CreatedAt: time.Now()}))
			}); err != nil {
				t.Fatal(err)
			}
		}, outcome{err: ErrStartOutdated, pid: 9, open: 1}},
		"saved, with the row left behind":                      {savedCheck(41, 42), outcome{pid: 41}},
		"saved, with a start time read a second later":         {savedCheck(41, 43), outcome{pid: 41}},
		"saved for another process that has the pid meanwhile": {savedCheck(41, 44), outcome{err: ErrStartOutdated, pid: 41, open: 1}},
	} {
		t.Run(name, func(t *testing.T) {
			s := newStore(t)
			c := startedCheck(t, s)
			tc.before(t, s)
			var got outcome
			settling(s, func(tx *Tx, r Runner) error {
				var err error
				if got.orphaned, err = tx.RunnerOrphaned(r); err != nil {
					t.Error(err)
				}
				got.err = tx.RunnerAdopt(r, 41, 42)
				return nil
			})
			if err := s.SettleRunners(); err != nil {
				t.Fatal(err)
			}
			row, err := s.ChainCheck("shop", 1)
			if err != nil {
				t.Fatal(err)
			}
			got.pid, got.result = row.PID, row.Result
			for _, r := range runnerRows(t, s, c.ID) {
				if r.Intent != "" {
					got.open++
				}
			}
			if got != tc.want {
				t.Errorf("got %+v, want %+v", got, tc.want)
			}
		})
	}
	t.Run("its chain is gone", func(t *testing.T) {
		s := newStore(t)
		startedCheck(t, s)
		if _, err := dbtest.RawOpen(t, db.SharedPath(s.StoresDir())).Exec(`DELETE FROM chain_check; DELETE FROM chain`); err != nil {
			t.Fatal(err)
		}
		asked := false
		settling(s, func(tx *Tx, r Runner) error {
			asked = true
			if gone, err := tx.RunnerOrphaned(r); err != nil || !gone {
				t.Errorf("RunnerOrphaned = %t, %v", gone, err)
			}
			return tx.RunnerGone(r)
		})
		if err := s.SettleRunners(); err != nil || !asked {
			t.Fatalf("asked %t, %v", asked, err)
		}
	})
}

// TestAnEndedCheckHasNoRunner: the check's row is all that is left of a run.
func TestAnEndedCheckHasNoRunner(t *testing.T) {
	s := newStore(t)
	c := startedCheck(t, s)
	for _, result := range []string{"", "pass"} {
		if err := s.WithLock(func(tx *Tx) error {
			return tx.ChainCheckPut("shop", db.ChainCheckRow{Run: 1, Step: "check", PID: 41, StartedAt: 42, Result: result, CreatedAt: time.Now()})
		}); err != nil {
			t.Fatal(err)
		}
		rows := runnerRows(t, s, c.ID)
		if (len(rows) == 1) != (result == "") || (len(rows) == 1 && rows[0].Intent != "") {
			t.Errorf("rows with result %q = %+v", result, rows)
		}
	}
}

// TestASaveStandsWithoutItsRunnerRow: the two files have no transaction in common, and a
// row that could not follow is settled at the next lock.
func TestASaveStandsWithoutItsRunnerRow(t *testing.T) {
	s := newStore(t)
	b := save(t, s, newBinding("webshop", "/repo"))
	startRunner(t, s, RunnerStart{Part: PartRound, Binding: &b})
	c := startedCheck(t, s)
	if _, err := dbtest.RawOpen(t, db.PrivatePath(s.StoresDir())).Exec(`ALTER TABLE runner RENAME TO away`); err != nil {
		t.Fatal(err)
	}
	b.Builder.PID, b.Builder.StartedAt = 41, 42
	save(t, s, b)
	if err := s.WithLock(func(tx *Tx) error {
		return tx.ChainCheckPut("shop", db.ChainCheckRow{Run: 1, Step: "check", PID: 43, StartedAt: 44, CreatedAt: time.Now()})
	}); err != nil {
		t.Errorf("ChainCheckPut = %v", err)
	}
	settling(s, func(tx *Tx, r Runner) error {
		return tx.RunnerAdopt(r, map[bool]int{true: 43, false: 41}[r.Check != nil], map[bool]int64{true: 44, false: 42}[r.Check != nil])
	})
	if err := s.WithLock(func(*Tx) error { return nil }); err == nil {
		t.Error("the lock was given without the starts being read")
	}
	if _, err := dbtest.RawOpen(t, db.PrivatePath(s.StoresDir())).Exec(`ALTER TABLE away RENAME TO runner`); err != nil {
		t.Fatal(err)
	}
	if err := s.SettleRunners(); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{bindingID(t, s, "webshop"), c.ID} {
		if rows := runnerRows(t, s, id); len(rows) != 1 || rows[0].Intent != "" {
			t.Errorf("rows = %+v, want one that is settled", rows)
		}
	}
}

// TestARootWithoutStoresStaysWithout: looking for starts must not set relevo up.
func TestARootWithoutStoresStaysWithout(t *testing.T) {
	s := New(t.TempDir())
	settling(s, func(*Tx, Runner) error { t.Error("a start in an empty root"); return nil })
	if err := errors.Join(s.SettleRunners(), s.WithLock(func(*Tx) error { return nil })); err != nil {
		t.Fatal(err)
	}
	if d, err := s.DBIfExists(); err != nil || d != nil {
		t.Errorf("the stores were made: %v, %v", d, err)
	}
}

// TestASavedProcessIsTheOneThatIsFound covers a binding that was saved while its private
// row could not follow. The start time of one process is not read alike every time, and an
// outdated start costs the process its life.
func TestASavedProcessIsTheOneThatIsFound(t *testing.T) {
	for found, want := range map[int64]error{41: nil, 42: nil, 43: nil, 40: ErrStartOutdated, 44: ErrStartOutdated} {
		s := newStore(t)
		b := save(t, s, newBinding("webshop", "/repo"))
		startRunner(t, s, RunnerStart{Part: PartRound, Binding: &b})
		rawRunner(t, s, `CREATE TRIGGER refuse BEFORE UPDATE ON runner BEGIN SELECT RAISE(ABORT, 'refused'); END`)
		b.Builder.PID, b.Builder.StartedAt = 7, 42
		save(t, s, b)
		rawRunner(t, s, `DROP TRIGGER refuse`)
		var got error
		settling(s, func(tx *Tx, r Runner) error {
			got = tx.RunnerAdopt(r, 7, found)
			return nil
		})
		if err := s.SettleRunners(); err != nil {
			t.Fatal(err)
		}
		if !errors.Is(got, want) {
			t.Errorf("found at %d: RunnerAdopt = %v, want %v", found, got, want)
		}
		if now, err := s.Load("webshop"); err != nil || now.Builder.StartedAt != 42 {
			t.Errorf("found at %d: the binding names a start at %d, %v", found, now.Builder.StartedAt, err)
		}
	}
}

func rawRunner(t *testing.T, s *Store, stmt string) {
	t.Helper()
	if _, err := dbtest.RawOpen(t, db.PrivatePath(s.StoresDir())).Exec(stmt); err != nil {
		t.Fatal(err)
	}
}

// TestAnAdoptedStartKeepsWhatAPersonChanged: the start may be settled days after it was
// made, and the binding is edited in between.
func TestAnAdoptedStartKeepsWhatAPersonChanged(t *testing.T) {
	s := newStore(t)
	b := newBinding("webshop", "/repo")
	b.Ticket, b.RoundCap, b.Tier = "#7", 9, "yolo"
	b = save(t, s, b)
	want := b
	want.Tier, want.RoundVerify = "edit", true
	startRunner(t, s, RunnerStart{Part: PartRound, Binding: &want})

	b.Feature, b.Gate, b.Regate, b.Ticket = "search", "make other", 3, ""
	b.MasterMindID = "mm-2"
	b.Tier = "harness"
	b.State, b.Halt, b.HaltAt, b.HaltNotifiedRound = StateNeedsYou, "cannot tell", time.Now(), 1
	b.OwedHalt, b.RemoteHaltKind = &OwedHalt{Round: 1, Text: "cannot tell"}, "kind"
	save(t, s, b)

	settling(s, func(tx *Tx, r Runner) error { return tx.RunnerAdopt(r, 41, 42) })
	if err := s.SettleRunners(); err != nil {
		t.Fatal(err)
	}
	got, err := s.Load("webshop")
	if err != nil {
		t.Fatal(err)
	}
	if got.Feature != "search" || got.Gate != "make other" || got.Regate != 3 || got.Ticket != "" || got.MasterMindID != "mm-2" {
		t.Errorf("feature %q, gate %q, regate %d, ticket %q, mastermind %q; want what a person set", got.Feature, got.Gate, got.Regate, got.Ticket, got.MasterMindID)
	}
	if got.Tier != "edit" || !got.RoundVerify || got.RoundCap != 9 || got.Builder.PID != 41 {
		t.Errorf("tier %q, verify %t, cap %d, pid %d; want what the start was made with", got.Tier, got.RoundVerify, got.RoundCap, got.Builder.PID)
	}
	if got.State != StateActive || got.Halt != "" || !got.HaltAt.IsZero() || got.HaltNotifiedRound != 0 || got.OwedHalt != nil || got.RemoteHaltKind != "" {
		t.Errorf("state %s, halt %q of round %d, owed %v; want the halt gone", got.State, got.Halt, got.HaltNotifiedRound, got.OwedHalt)
	}
}

// TestAStartOfAChainIsNotOneOfItsBuilder: a chain and its builder have one name.
func TestAStartOfAChainIsNotOneOfItsBuilder(t *testing.T) {
	s := newStore(t)
	c := startedCheck(t, s)
	b, err := s.Load("shop")
	if err != nil {
		t.Fatal(err)
	}
	settling(s, func(*Tx, Runner) error { return errors.New("nobody can tell") })
	look := func(binding, check bool) func(*Tx) error {
		return func(tx *Tx) error {
			if got := tx.Unsettled("shop") != nil; got != binding {
				t.Errorf("Unsettled = %t, want %t", got, binding)
			}
			if got := tx.UnsettledCheck(c) != nil; got != check {
				t.Errorf("UnsettledCheck = %t, want %t", got, check)
			}
			if other := tx.UnsettledCheck(db.ChainRow{ID: "other", Name: "shop"}); other != nil {
				t.Errorf("another chain waits for %+v", other.Round)
			}
			return nil
		}
	}
	if err := s.WithLock(look(false, true)); err != nil {
		t.Fatal(err)
	}
	startRunner(t, s, RunnerStart{Part: PartRound, Binding: &b})
	if err := s.WithLock(func(tx *Tx) error {
		r := tx.UnsettledCheck(c)
		err := errors.Join(look(true, true)(tx), tx.ChainCheckForget(c, 1), look(true, false)(tx))
		if r.Round != 1 {
			t.Errorf("the start in hand became %+v", r.Round)
		}
		return errors.Join(err, tx.RunnerForget("shop", PartRound, 1), look(false, false)(tx))
	}); err != nil {
		t.Fatal(err)
	}
}

// TestABindingThatGoesTakesItsRunnersAlong: nothing reads them afterwards, as its id never
// comes again. A start that is not settled stays, since its process may run.
func TestABindingThatGoesTakesItsRunnersAlong(t *testing.T) {
	for name, remove := range map[string]func(*Tx) error{
		"deleted":  func(tx *Tx) error { return tx.Delete("webshop") },
		"archived": func(tx *Tx) error { _, err := tx.Archive("webshop"); return err },
	} {
		s := newStore(t)
		b := save(t, s, newBinding("webshop", "/repo"))
		id := bindingID(t, s, "webshop")
		startRunner(t, s, RunnerStart{Part: PartRound, Binding: &b, Unit: "u", Log: "/log"})
		b.Builder.PID, b.Builder.StartedAt = 41, 42
		b = save(t, s, b)
		startRunner(t, s, RunnerStart{Part: PartGate, Binding: &b})
		if err := s.WithLock(func(tx *Tx) error {
			got, err := tx.RunnersRunning("webshop")
			if err != nil || len(got) != 1 || got[0].Part != PartRound || got[0].PID != 41 || got[0].StartedAt != 42 || got[0].Unit != "u" || got[0].Log != "/log" || got[0].Round != 1 {
				t.Errorf("RunnersRunning = %+v, %v, want the settled one", got, err)
			}
			if err := remove(tx); err != nil {
				return err
			}
			if got, err := tx.RunnersRunning("webshop"); err != nil || len(got) != 0 {
				t.Errorf("RunnersRunning of one that is gone = %+v, %v", got, err)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if rows := runnerRows(t, s, id); len(rows) != 1 || rows[0].Key.Part != PartGate {
			t.Errorf("%s: rows = %+v, want only the start that is not settled", name, rows)
		}
	}
}
