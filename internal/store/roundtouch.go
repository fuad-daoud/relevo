package store

import (
	"slices"

	"github.com/fuad-daoud/relevo/internal/db"
)

// roundChange is one save of a binding, as far as the rows of its rounds can tell.
// A round's row is computed from the log, so it has to be computed again when the
// log says more about it, and reading a long binding's whole log for every save
// would cost more the longer it runs. The change says which rounds to look at.
type roundChange struct {
	// was is the stored binding, nil when there is none.
	was   *Binding
	now   Binding
	added []LogEntry
	files []db.RoundFile
}

// rounds returns the rounds the change itself is about, ascending.
func (c roundChange) rounds() []int {
	var out []int
	for _, e := range c.added {
		out = append(out, e.Round)
	}
	for _, f := range c.files {
		out = append(out, f.Round)
	}
	// Whether a round stands still is said by the binding and not by its log, and
	// only of the round the binding is on: the one it leaves has to be told too.
	if c.was != nil && (c.was.State != c.now.State || c.was.Halt != c.now.Halt || c.was.Round != c.now.Round) {
		out = append(out, c.was.Round, c.now.Round)
	}
	return cleanRounds(out)
}

// movesBuilders reports whether rounds that the change does not name may have to say
// another builder now: each one that names none of its own takes it from a round
// before it, from the switch after it or from the binding.
func (c roundChange) movesBuilders() bool {
	if c.was != nil && (c.was.BuilderCandidate != c.now.BuilderCandidate ||
		c.was.WriterRole() != c.now.WriterRole() || c.was.Builder.Mode != c.now.Builder.Mode) {
		return true
	}
	return slices.ContainsFunc(c.added, namesBuilders)
}

// namesBuilders reports whether e is of a kind that tells a round's builder.
func namesBuilders(e LogEntry) bool { return e.Kind == KindPick || e.Kind == KindSwitch }

// inheriting returns which of stored, the rounds that have a row, take their builder
// from what the change moved. log holds every pick and switch, the added ones too.
func (c roundChange) inheriting(stored []int, log []LogEntry) []int {
	if !c.movesBuilders() {
		return nil
	}
	if c.was != nil && (c.was.WriterRole() != c.now.WriterRole() || c.was.Builder.Mode != c.now.Builder.Mode) {
		return cleanRounds(slices.Clone(stored))
	}
	// Rounds before the first one that names a builder look ahead or at the binding,
	// and rounds after an added entry look back.
	first := firstNamedRound(log, c.now.WriterRole())
	after := 0
	for _, e := range c.added {
		if namesBuilders(e) && e.Round > 0 && (after == 0 || e.Round < after) {
			after = e.Round
		}
	}
	var out []int
	for _, n := range stored {
		if first == 0 || n < first || (after > 0 && n > after) {
			out = append(out, n)
		}
	}
	return cleanRounds(out)
}

// firstNamedRound is the first round with an entry that names actor's builder, 0 when
// no round has one.
func firstNamedRound(log []LogEntry, actor string) int {
	first := 0
	for _, e := range log {
		if e.Round <= 0 || (first > 0 && e.Round >= first) {
			continue
		}
		if _, _, ok := lastBuilderEntry([]LogEntry{e}, actor, func(int) bool { return true }); ok {
			first = e.Round
		}
	}
	return first
}

// cleanRounds sorts rounds and leaves out repeats and what is no round: an entry of
// the binding itself is filed under round 0.
func cleanRounds(rounds []int) []int {
	slices.Sort(rounds)
	rounds = slices.Compact(rounds)
	return slices.DeleteFunc(rounds, func(n int) bool { return n < 1 })
}

// roundSource is what is stored of a binding already, as far as its rounds need it.
type roundSource interface {
	// entriesOf returns the entries of rounds, and every pick and switch besides.
	entriesOf(rounds []int) ([]LogEntry, error)
	// storedRounds returns the rounds that have a row.
	storedRounds() ([]int, error)
	// hasDone reports whether round has a done marker.
	hasDone(round int) (bool, error)
	// merged returns the row of a round that a server's copy was taken into, nil for any
	// other.
	merged(round int) (*db.Round, error)
}

// rows returns the row of every round whose row the change may move. They are what a
// computation over the whole log would give, so a save that names one round leaves
// the others as they are. Of a round that a server's copy was taken into, the log does not
// tell all: see mergedRow.
func (c roundChange) rows(from roundSource) ([]db.Round, error) {
	touched := c.rounds()
	if len(touched) == 0 && !c.movesBuilders() {
		return nil, nil
	}
	log, err := c.logOf(from, touched)
	if err != nil {
		return nil, err
	}
	var stored []int
	if c.movesBuilders() || slices.ContainsFunc(touched, func(n int) bool { return !c.names(log, n) }) {
		if stored, err = from.storedRounds(); err != nil {
			return nil, err
		}
	}
	if all := cleanRounds(append(c.inheriting(stored, log), touched...)); len(all) > len(touched) {
		touched = all
		if log, err = c.logOf(from, touched); err != nil {
			return nil, err
		}
	}
	var out []db.Round
	for _, n := range touched {
		// The binding is on a round before anything of that round exists.
		if !c.names(log, n) && !slices.Contains(stored, n) {
			continue
		}
		own := slices.DeleteFunc(slices.Clone(log), func(e LogEntry) bool { return e.Round != n })
		was, err := from.merged(n)
		if err != nil {
			return nil, err
		}
		if was != nil && len(own) == 0 {
			continue // all that is known of it came from the server
		}
		members, err := c.membersOf(from, log, n)
		if err != nil {
			return nil, err
		}
		row := RoundRow(c.now, log, n, members)
		if was != nil {
			row = c.mergedRow(*was, row, RoundRow(c.unnamed(), own, n, members))
		}
		out = append(out, row)
	}
	return out, nil
}

// unnamed is the binding without its builder.
func (c roundChange) unnamed() Binding {
	b := c.now
	b.BuilderCandidate = ""
	return b
}

// mergedRow is the row of a round that a server's copy was taken into. What this machine's
// entries of the round say, own, comes first. Then comes what the row was: a merge filled it,
// and no entry here may tell that. The builder that the binding or another round would give, as
// row has it, is the last guess.
func (c roundChange) mergedRow(was, row, own db.Round) db.Round {
	was.NeedsOwner = nil
	out := orElse(own, was)
	if out.Candidate == nil {
		out = orElse(out, row)
	}
	// The marker of a round that is over may be the server's.
	over := own.Number < c.now.Round || c.now.State == StateDone
	if over && own.Outcome != db.OutcomeReported && was.Outcome != db.OutcomeOpen {
		out.Outcome = was.Outcome
	}
	return out
}

// logOf leaves out what a server said of an old round: the row of one says that already where
// this machine had no word of its own.
func (c roundChange) logOf(from roundSource, rounds []int) ([]LogEntry, error) {
	log, err := from.entriesOf(rounds)
	if err != nil {
		return nil, err
	}
	return append(OwnLog(log), c.added...), nil
}

// names reports whether an entry or a saved file is of round n.
func (c roundChange) names(log []LogEntry, n int) bool {
	return slices.ContainsFunc(log, func(e LogEntry) bool { return e.Round == n }) ||
		slices.ContainsFunc(c.files, func(f db.RoundFile) bool { return f.Round == n })
}

// membersOf returns what RoundRow asks of round n's files. A report says more than a
// done marker does, so the marker is looked for only where there is none.
func (c roundChange) membersOf(from roundSource, log []LogEntry, n int) (map[string]bool, error) {
	if slices.ContainsFunc(log, func(e LogEntry) bool { return e.Round == n && e.Kind == KindReport }) {
		return nil, nil
	}
	name := doneName(n)
	if slices.ContainsFunc(c.files, func(f db.RoundFile) bool { return f.Name == name }) {
		return map[string]bool{name: true}, nil
	}
	done, err := from.hasDone(n)
	if err != nil || !done {
		return nil, err
	}
	return map[string]bool{name: true}, nil
}
