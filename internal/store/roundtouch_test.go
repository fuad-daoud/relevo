package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/usage"
)

// roundsOf returns every round that log or a file of the binding names, ascending.
func roundsOf(log []LogEntry, members map[string]bool) []int {
	var out []int
	for _, e := range log {
		out = append(out, e.Round)
	}
	for name := range members {
		if n, ok := roundOfFile(name); ok {
			out = append(out, n)
		}
	}
	return cleanRounds(out)
}

// fakeRounds is a binding's stored log, files and rows in memory. It answers with no
// more than a roundSource promises.
type fakeRounds struct {
	log  []LogEntry
	done map[int]bool
	rows map[int]db.Round
	// server says that every row had a server's copy merged into it.
	server bool
	fail   string
}

var errFake = errors.New("cannot read")

func (f *fakeRounds) entriesOf(rounds []int) ([]LogEntry, error) {
	if f.fail == "entries" {
		return nil, errFake
	}
	var out []LogEntry
	for _, e := range f.log {
		if slices.Contains(rounds, e.Round) || namesBuilders(e) {
			out = append(out, e)
		}
	}
	return out, nil
}

func (f *fakeRounds) storedRounds() ([]int, error) {
	if f.fail == "rounds" {
		return nil, errFake
	}
	var out []int
	for n := range f.rows {
		out = append(out, n)
	}
	slices.Sort(out)
	return out, nil
}

func (f *fakeRounds) hasDone(n int) (bool, error) {
	if f.fail == "done" {
		return false, errFake
	}
	return f.done[n], nil
}

func (f *fakeRounds) merged(n int) (*db.Round, error) {
	if f.fail == "merged" {
		return nil, errFake
	}
	if row, ok := f.rows[n]; ok && f.server {
		return &row, nil
	}
	return nil, nil
}

// wholeRows computes every row of b from everything there is.
func (f *fakeRounds) wholeRows(b Binding) map[int]db.Round {
	members := map[string]bool{}
	for n := range f.done {
		members[doneName(n)] = true
	}
	out := map[int]db.Round{}
	for _, n := range roundsOf(f.log, members) {
		out[n] = RoundRow(b, f.log, n, members)
	}
	return out
}

// randomEntry is one entry a binding on round could log. It may be about an earlier
// round, as a late report is.
func randomEntry(r *rand.Rand, round int, at time.Time) LogEntry {
	cands := []string{"claude/anthropic/opus", "codex/openai/gpt:high", "agy/google/gemini"}
	c := func() string { return cands[r.IntN(len(cands))] }
	e := LogEntry{TS: at, Round: max(round-r.IntN(3)/2, 0), Direction: DirToBuilder}
	switch r.IntN(12) {
	case 0:
		e.Kind, e.Tier = KindPrompt, []string{"", "auto"}[r.IntN(2)]
	case 1:
		e.Kind, e.Note = KindPick, "picked "+c()+" for builder: order #1; account work"
	case 2:
		e.Kind, e.Note = KindPick, "picked "+c()+" for reviewer: asked"
	case 3:
		e.Kind, e.Note = KindSwitch, "switched builder: picked "+c()+": x; account home"+SwitchReplacedClause+c()
	case 4:
		e.Kind, e.Note = KindSwitch, "switched "+c()+" -> "+c()
	case 5:
		e.Kind, e.Note = KindSwitch, "relaunched "+c()
	case 6:
		e.Kind, e.Direction, e.Outcome = KindReport, DirToMasterMind, "done"
		e.Usage = &usage.Usage{Tokens: usage.Tokens{In: r.Int64N(99), Out: 7}}
		e.Rusage = &Rusage{CPUMS: r.Int64N(99)}
	case 7:
		e.Kind, e.Commits, e.Tree = KindDiff, r.IntN(4), "t"
	case 8:
		e.Kind = KindExit
	case 9:
		e.Kind = KindStop
	case 10:
		e.Kind, e.Note = KindQueue, []string{queueAcceptPrefix + "1)", queueAdmitPrefix + "3s"}[r.IntN(2)]
	case 11:
		e.Kind, e.Note = KindSwitch, PollSwitchNotePrefix+"zen: "+c()+" -> "+c()
	}
	return e
}

// step moves b and what is stored by one random save, and returns the new binding
// and the rows the change gave.
func (f *fakeRounds) step(t *testing.T, r *rand.Rand, b Binding, at time.Time) (Binding, []db.Round) {
	t.Helper()
	c := roundChange{was: &b, now: b}
	if r.IntN(3) == 0 {
		c.now.State = []State{StateActive, StateNeedsYou, StateBroken, StateDone}[r.IntN(4)]
		c.now.Halt = []string{"", "stuck"}[r.IntN(2)]
	}
	if r.IntN(4) == 0 {
		c.now.Round++
	}
	if r.IntN(6) == 0 {
		c.now.BuilderCandidate = fmt.Sprintf("claude/anthropic/m%d", r.IntN(3))
	}
	if r.IntN(40) == 0 {
		c.now.Role, c.now.Builder.Mode = "reviewer", ModeRemote
	}
	for range r.IntN(3) {
		c.added = append(c.added, randomEntry(r, c.now.Round, at))
	}
	// A marker is on the disk before a save knows of it, or it comes as a saved file.
	if r.IntN(5) == 0 {
		n := max(c.now.Round-r.IntN(2), 1)
		c.files = append(c.files, db.RoundFile{Name: doneName(n), Round: n})
		f.done[n] = true
	}
	rows, err := c.rows(f)
	if err != nil {
		t.Fatalf("rows: %v", err)
	}
	f.log = append(f.log, c.added...)
	for _, row := range rows {
		f.rows[row.Number] = row
	}
	return c.now, rows
}

// TestRowsOfAChangeEqualAWholeComputation saves random bindings step by step, and
// after each step compares the rows kept so far with rows computed from the whole
// log. The source gives a change no entry it did not ask for, so a row that needs
// another one shows here.
func TestRowsOfAChangeEqualAWholeComputation(t *testing.T) {
	for seed := range uint64(300) {
		r := rand.New(rand.NewPCG(seed, 9))
		f := &fakeRounds{done: map[int]bool{}, rows: map[int]db.Round{}}
		b := Binding{Name: "api", Round: 1, State: StateActive, Role: "builder",
			BuilderCandidate: "claude/anthropic/m0", Builder: Endpoint{Mode: ModeHeadless}}
		for i := range 40 {
			b, _ = f.step(t, r, b, at0.Add(time.Duration(i)*time.Minute))
			if want := f.wholeRows(b); !reflect.DeepEqual(f.rows, want) {
				g, _ := json.MarshalIndent(f.rows, "", " ")
				w, _ := json.MarshalIndent(want, "", " ")
				t.Fatalf("seed %d, step %d: kept rows differ\n got %s\nwant %s", seed, i, g, w)
			}
		}
	}
}

var at0 = time.Date(2026, 5, 1, 8, 0, 0, 0, time.UTC)

// TestABindingOnANewRoundMakesNoRow pins that a round is there once something is of
// it, and not because the binding counts it.
func TestABindingOnANewRoundMakesNoRow(t *testing.T) {
	was := Binding{Round: 1, State: StateActive}
	now := was
	now.Round = 2
	f := &fakeRounds{log: []LogEntry{{Round: 1, Kind: KindPrompt, TS: at0}}, rows: map[int]db.Round{1: {Number: 1}}}
	rows, err := roundChange{was: &was, now: now}.rows(f)
	if err != nil || len(rows) != 1 || rows[0].Number != 1 {
		t.Errorf("rows = %+v, %v, want round 1 alone", rows, err)
	}
}

// TestAChangeThatMovesNoRoundReadsNothing pins that most saves do not look at the log.
func TestAChangeThatMovesNoRoundReadsNothing(t *testing.T) {
	was := Binding{Round: 3, State: StateActive, BuilderCandidate: "a/b/c"}
	now := was
	now.RepairCount, now.Feature = 2, "billing"
	rows, err := roundChange{was: &was, now: now}.rows(&fakeRounds{fail: "entries"})
	if err != nil || rows != nil {
		t.Errorf("rows = %+v, %v, want none and no read", rows, err)
	}
}

// TestAMergedRoundWithoutABuilderTakesTheBindings pins that a round whose builder neither side
// named takes the binding's once that has one, as any other round does.
func TestAMergedRoundWithoutABuilderTakesTheBindings(t *testing.T) {
	was := Binding{Round: 2, State: StateActive}
	now := was
	now.BuilderCandidate = "claude/anthropic/opus"
	f := &fakeRounds{server: true, log: []LogEntry{{Round: 1, Kind: KindPrompt, TS: at0}}, rows: map[int]db.Round{1: {Number: 1, Outcome: db.OutcomeOpen}}}
	rows, err := roundChange{was: &was, now: now}.rows(f)
	if err != nil || len(rows) != 1 || rows[0].Candidate == nil || *rows[0].Candidate != now.BuilderCandidate || *rows[0].Harness != "claude" {
		t.Errorf("rows = %+v, %v, want round 1 with the binding's builder", rows, err)
	}
}

func TestRowsReturnAFailedRead(t *testing.T) {
	was := Binding{Round: 1, State: StateActive}
	for _, read := range []string{"entries", "rounds", "done", "merged"} {
		c := roundChange{was: &was, now: was, added: []LogEntry{{Round: 1, Kind: KindPick, Note: "picked a/b/c: x"}}}
		if _, err := c.rows(&fakeRounds{fail: read}); !errors.Is(err, errFake) {
			t.Errorf("with the %s unreadable: %v, want that error", read, err)
		}
	}
}

func TestDoneNameIsTheMarkersName(t *testing.T) {
	if got, want := doneName(7), filepath.Base(New("/").DonePath("x", 7)); got != want {
		t.Errorf("doneName = %q, DonePath ends in %q", got, want)
	}
}
