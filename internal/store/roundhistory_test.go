package store

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/db/dbtest"
)

// saveFixture saves the binding of testdata/binding-three-rounds the way it came about:
// its document first, then one entry at a time.
func saveFixture(t *testing.T) (*Store, string) {
	t.Helper()
	const dir = "testdata/binding-three-rounds"
	doc, err := os.ReadFile(filepath.Join(dir, "bind.json"))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "log.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	s := newStore(t)
	b := decodeJSON[Binding](t, string(doc))
	if err := s.Save(b); err != nil {
		t.Fatalf("Save: %v", err)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if err := s.AppendLog(b.Name, decodeJSON[LogEntry](t, line)); err != nil {
			t.Fatalf("AppendLog %s: %v", line, err)
		}
	}
	return s, bindingRow(t, s, b.Name).ID
}

// TestRoundRowsOfAWholeBinding pins what the history shows of three rounds: one that
// reported, one that switched its builder and halted, and one whose builder exited.
// Archiving the binding changes none of it.
func TestRoundRowsOfAWholeBinding(t *testing.T) {
	s, id := saveFixture(t)
	d := testDB(t, s)

	row := bindingRow(t, s, "fixture")
	if row.Feature != "auth" || row.Ticket != "o/r#607" || row.State != string(StateNeedsYou) || row.ProjectURL != "https://github.com/o/r" {
		t.Errorf("binding = %+v, want its labels, its state and its repository in columns", row)
	}
	rounds, err := d.Rounds(id)
	if err != nil || len(rounds) != 3 {
		t.Fatalf("Rounds = %+v, %v, want three", rounds, err)
	}
	for i, want := range []string{db.OutcomeReported, db.OutcomeReported, db.OutcomeExited} {
		if rounds[i].Number != i+1 || rounds[i].Outcome != want {
			t.Errorf("round %d = %d %s, want %s", i+1, rounds[i].Number, rounds[i].Outcome, want)
		}
	}
	checkPtr(t, "round 1 commits", rounds[0].Commits, 2)
	checkPtr(t, "round 1 gate", rounds[0].GateResult, "pass")
	checkPtr(t, "round 1 harness", rounds[0].Harness, "opencode")
	checkPtr(t, "round 2 report outcome", rounds[1].ReportOutcome, "halted")
	checkPtr(t, "round 3 needs its owner", rounds[2].NeedsOwner, "builder exited (code 1) without a report")
	checkPtr(t, "round 2 harness", rounds[1].Harness, "agy")
	checkPtr(t, "round 2 provider", rounds[1].Provider, "google")
	if rounds[1].Switches != 1 {
		t.Errorf("round 2 switches = %d, want 1", rounds[1].Switches)
	}
	for round, want := range map[int]int{0: 9, 1: 4, 2: 3, 3: 2} {
		if events, err := d.Events(id, round); err != nil || len(events) != want {
			t.Errorf("Events(%d) = %d, %v, want %d", round, len(events), err, want)
		}
	}

	events, err := d.Events(id, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Archive("fixture"); err != nil {
		t.Fatalf("Archive: %v", err)
	}
	if after, err := d.Rounds(id); err != nil || !reflect.DeepEqual(after, rounds) {
		t.Errorf("archiving changed the rounds (%v):\n%+v\nwant\n%+v", err, after, rounds)
	}
	if after, err := d.Events(id, 0); err != nil || !reflect.DeepEqual(after, events) {
		t.Errorf("archiving changed the log (%v): %d entries, want %d", err, len(after), len(events))
	}
}

// TestOnlyTheRoundThatWaitsNeedsItsOwner pins when a round's row gives the reason its
// binding waits for the owner: while it waits, and on the round it is on.
func TestOnlyTheRoundThatWaitsNeedsItsOwner(t *testing.T) {
	s, id := saveFixture(t)
	check := func(when string, want ...string) {
		t.Helper()
		rounds, err := testDB(t, s).Rounds(id)
		if err != nil || len(rounds) != len(want) {
			t.Fatalf("%s: Rounds = %+v, %v, want %d", when, rounds, err, len(want))
		}
		for i, r := range rounds {
			got := ""
			if r.NeedsOwner != nil {
				got = *r.NeedsOwner
			}
			if got != want[i] {
				t.Errorf("%s: round %d needs its owner for %q, want %q", when, i+1, got, want[i])
			}
		}
	}
	b, err := s.Load("fixture")
	if err != nil {
		t.Fatal(err)
	}
	const exited = "builder exited (code 1) without a report"
	check("halted", "", "", exited)

	b.Halt = "another reason"
	save(t, s, b)
	check("halted anew", "", "", b.Halt)

	b.State = StateActive
	save(t, s, b)
	check("a halt left behind", "", "", "")

	b.State, b.Round = StateNeedsYou, 4
	save(t, s, b)
	if err := s.AppendLog("fixture", LogEntry{Round: 4, Direction: DirToBuilder, Kind: KindPrompt}); err != nil {
		t.Fatalf("AppendLog: %v", err)
	}
	check("the next round halted", "", "", "", b.Halt)
}

// TestEachEntryUpdatesItsRound pins that an entry writes the row of its own round and
// no other, and that the row says what the log says after each one.
func TestEachEntryUpdatesItsRound(t *testing.T) {
	s, id := saveFixture(t)
	d := testDB(t, s)
	writes := dbtest.CountWrites(t, s.StoresDir())
	for i, step := range []struct {
		entry LogEntry
		want  string
	}{
		{LogEntry{Round: 4, Direction: DirToBuilder, Kind: KindPrompt}, db.OutcomeOpen},
		{LogEntry{Round: 4, Direction: DirToMasterMind, Kind: KindReport}, db.OutcomeReported},
	} {
		if err := s.AppendLog("fixture", step.entry); err != nil {
			t.Fatalf("AppendLog: %v", err)
		}
		rounds, err := d.Rounds(id)
		if err != nil || len(rounds) != 4 || rounds[3].Outcome != step.want {
			t.Errorf("after entry %d: rounds = %+v, %v, want round 4 %s", i, rounds, err, step.want)
		}
		if got := writes.Rows(t, "round"); len(got) != i+1 {
			t.Errorf("after entry %d: round rows written = %v, want one for each entry", i, got)
		}
	}
}

// TestASaveThatChangesNothingWritesNoRound pins the save of what is stored already.
func TestASaveThatChangesNothingWritesNoRound(t *testing.T) {
	s, _ := saveFixture(t)
	b, err := s.Load("fixture")
	if err != nil {
		t.Fatal(err)
	}
	writes := dbtest.CountWrites(t, s.StoresDir())
	if err := s.Save(b); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if got := writes.Rows(t); len(got) != 0 {
		t.Errorf("rows written = %v, want none", got)
	}
}

// TestTheBuilderOfEachRound pins whom a round's row names: the pick of the binding's
// own actor and the login it drew, for that round and for later ones that name nobody.
// It asks for each row twice: computed over the whole log, and as the database has it
// after the entries were saved one at a time, each of which reads back only a part.
func TestTheBuilderOfEachRound(t *testing.T) {
	const own, next = "claude/anthropic/sonnet", "agy/google/gemini-3.8-flash-high"
	note := func(round int, kind Kind, text string) LogEntry {
		return LogEntry{Round: round, Direction: DirToMasterMind, Kind: kind, Confirmed: true, Note: text}
	}
	type builder struct{ candidate, account, actor, mode string }
	for name, c := range map[string]struct {
		role string
		mode Mode
		log  []LogEntry
		want []builder
	}{
		"an actor of one's own": {"designer", ModeHeadless,
			[]LogEntry{note(1, KindPick, "picked "+own+" for designer: order #1")},
			[]builder{{own, "", "designer", "headless"}}},
		"the pick of a reader beside it is not the binding's": {"builder", ModeHeadless,
			[]LogEntry{note(1, KindPick, "picked "+own+" for reviewer: order #1; account cp9")},
			[]builder{{"opencode/fallback/model", "", "builder", "headless"}}},
		"a later switch leaves the rounds before it": {"builder", ModeHeadless,
			[]LogEntry{note(1, KindPick, "picked "+own+" for builder: order #1; account cp1"),
				note(2, KindSwitch, "switched builder (rate-limited): picked "+next+" for builder: order #2; account cp2")},
			[]builder{{own, "cp1", "builder", "headless"}, {next, "cp2", "builder", "headless"}}},
		"a pick lasts until another one": {"builder", ModeHeadless,
			[]LogEntry{note(1, KindPick, "picked "+own+" for builder: order #1; account cp1"), note(2, KindPrompt, "")},
			[]builder{{own, "cp1", "builder", "headless"}, {own, "cp1", "builder", "headless"}}},
		"a switch lasts until another one": {"builder", ModeHeadless,
			[]LogEntry{note(1, KindPick, "picked "+own+" for builder: order #1; account cp1"),
				note(1, KindSwitch, "switched builder (rate-limited): picked "+next+" for builder: order #2; account cp2"),
				note(2, KindPrompt, "")},
			[]builder{{next, "cp2", "builder", "headless"}, {next, "cp2", "builder", "headless"}}},
		"a binding from before the modes": {"builder", "",
			[]LogEntry{note(1, KindPick, "picked "+own+" for builder: order #1")},
			[]builder{{own, "", "builder", "pane"}}},
	} {
		t.Run(name, func(t *testing.T) {
			b := newBinding("api", "/repo")
			b.Role, b.Builder.Mode = c.role, c.mode
			b.BuilderCandidate, b.BuilderAccount = "opencode/fallback/model", "cp-today"
			s := newStore(t)
			if err := s.Save(b); err != nil {
				t.Fatalf("Save: %v", err)
			}
			for _, e := range c.log {
				if err := s.AppendLog("api", e); err != nil {
					t.Fatalf("AppendLog: %v", err)
				}
			}
			stored, err := testDB(t, s).Rounds(bindingRow(t, s, "api").ID)
			if err != nil || len(stored) != len(c.want) {
				t.Fatalf("Rounds = %+v, %v, want %d", stored, err, len(c.want))
			}
			for i, want := range c.want {
				for from, r := range map[string]db.Round{"computed": RoundRow(b, c.log, i+1, nil), "stored": stored[i]} {
					got := builder{actor: r.Actor}
					for p, v := range map[*string]*string{&got.candidate: r.Candidate, &got.account: r.Account, &got.mode: r.Mode} {
						if v != nil {
							*p = *v
						}
					}
					if got != want {
						t.Errorf("round %d, %s = %+v, want %+v", i+1, from, got, want)
					}
				}
			}
		})
	}
}

// TestAnAnswerIsWholeInItsEvent pins the text of an answer, which no file holds.
func TestAnAnswerIsWholeInItsEvent(t *testing.T) {
	s, name := seedBinding(t)
	const answer = "use the second one,\nnot the first"
	if err := s.AppendLog(name, LogEntry{Round: 1, Direction: DirToBuilder, Kind: KindAnswer, Payload: answer}); err != nil {
		t.Fatalf("AppendLog: %v", err)
	}
	var entry LogEntry
	if err := json.Unmarshal([]byte(bindingEvents(t, s, name)[0].Entry), &entry); err != nil || entry.Payload != answer {
		t.Errorf("entry = %+v, %v, want the whole answer", entry, err)
	}
}

// TestABindingIsFoundByTheSessionItIsIn pins a binding that still names a MasterMind
// that was forgotten and registered anew: its row has the id the session has now, and the
// session keeps its own row.
func TestABindingIsFoundByTheSessionItIsIn(t *testing.T) {
	s := newStore(t)
	d, err := s.DB()
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Tx(func(tx *db.Tx) error {
		return tx.SessionSeen(db.Session{ID: "mm_live", HarnessKind: "claude", SessionID: "sess", LastSeen: time.Now()})
	}); err != nil {
		t.Fatalf("SessionSeen: %v", err)
	}
	b := newBinding("api", "/repo")
	b.MasterMind.Kind, b.MasterMind.SessionID, b.MasterMindID = "claude", "sess", "mm_stale"
	if err := s.Save(b); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if row := bindingRow(t, s, "api"); row.MasterMindID != "mm_live" {
		t.Errorf("mastermind id = %q, want the one of the session", row.MasterMindID)
	}
	if got, ok, err := d.SessionBySession("claude", "sess"); err != nil || !ok || got.ID != "mm_live" {
		t.Errorf("session = %+v, %v, %v, want it as it was", got, ok, err)
	}
}

// TestAnArchivedBindingIsFoundByTheSessionItWasIn pins that taking a binding off the live
// list leaves its rounds with the session they were in, where the binding still names a
// MasterMind that was registered anew since.
func TestAnArchivedBindingIsFoundByTheSessionItWasIn(t *testing.T) {
	for name, takeOff := range map[string]func(*Store) error{
		"archived": func(s *Store) error { _, err := s.Archive("api"); return err },
		"deleted":  func(s *Store) error { return s.Delete("api") },
	} {
		t.Run(name, func(t *testing.T) {
			s := newStore(t)
			d := testDB(t, s)
			if err := d.Tx(func(tx *db.Tx) error {
				return tx.SessionSeen(db.Session{ID: "mm_live", HarnessKind: "claude", SessionID: "sess", LastSeen: time.Now()})
			}); err != nil {
				t.Fatalf("SessionSeen: %v", err)
			}
			b := newBinding("api", "/repo")
			b.MasterMind.Kind, b.MasterMind.SessionID, b.MasterMindID = "claude", "sess", "mm_stale"
			if err := s.Save(b); err != nil {
				t.Fatalf("Save: %v", err)
			}
			if err := s.AppendLog("api", LogEntry{TS: time.Now(), Round: 1, Direction: DirToBuilder, Kind: KindPrompt}); err != nil {
				t.Fatalf("AppendLog: %v", err)
			}
			id := bindingRow(t, s, "api").ID

			if err := takeOff(s); err != nil {
				t.Fatalf("take off: %v", err)
			}
			rows, err := d.Query(db.Filter{MasterMind: "sess"})
			if err != nil || len(rows) != 1 {
				t.Errorf("rounds of the session = %+v, %v, want the one it had", rows, err)
			}
			if row, _, err := d.BindingByID(id); err != nil || row.MasterMindID != "mm_live" {
				t.Errorf("mastermind id = %q (%v), want the one of the session", row.MasterMindID, err)
			}
		})
	}
}
