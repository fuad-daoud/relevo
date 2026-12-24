package entry

// Which changes make an entry. Everything else, such as the progress of a round, a poll
// or a report that was viewed, makes none: every entry is kept for ever and sent to every
// machine.

// BindingState is what of a binding decides whether it has news.
type BindingState struct {
	Project, ProjectURL, Feature, Ticket string
	Done, Removed                        bool
	// Round is the one the binding is on.
	Round int
	// Content is everything another machine shows of the binding, in any form that is
	// equal for equal bindings. It is only looked at in a binding that is over.
	Content string
}

// closed reports whether round n is over as far as the binding says. The round's own row
// cannot tell: a runner that was replaced in the middle of it leaves a time of closing
// there.
func (b BindingState) closed(n int) bool { return b.Done || b.Removed || n < b.Round }

// BindingDue reports whether a change of a binding makes an entry: it was made, got other
// labels, finished or left the live list. before is nil for a new one.
//
// Any change of one that is over makes one too. No later entry would tell of it, so the
// copies would differ for good.
func BindingDue(before *BindingState, after BindingState) bool {
	if before == nil {
		return true
	}
	labels := func(b BindingState) [4]string { return [4]string{b.Project, b.ProjectURL, b.Feature, b.Ticket} }
	over := func(b BindingState) bool { return b.Done || b.Removed }
	switch {
	case labels(*before) != labels(after):
		return true
	case after.Done && !before.Done, after.Removed && !before.Removed:
		return true
	}
	return over(*before) && over(after) && before.Content != after.Content
}

// RoundState is what of a round decides whether it has news. The zero value is a round
// that has no row.
type RoundState struct {
	Exists bool
	// Prompted is whether the round was sent: a row can be there before, with the choice
	// of its runner.
	Prompted bool
	// NeedsOwner is why it waits for its owner, empty when it does not.
	NeedsOwner string
	// Owes is whether news of it waits for its last file.
	Owes bool
}

// RoundChange is what one transaction did to a round. A nil binding is one that was not
// there.
type RoundChange struct {
	Number        int
	Before, After RoundState
	WasOf         *BindingState
	IsOf          BindingState
	// Changed is whether its row, its log or its files are others now.
	Changed bool
	// Unsettled is whether one of its files is still being written.
	Unsettled bool
}

// RoundDue returns the phase a round's entry is of, "" for a change that makes none, and
// whether the round owes one from now on.
//
// A round that finishes is told at once, with what is there by then. What settles after
// that, such as the runner's output and the log of a check, is told once, when the last
// of it is there.
func RoundDue(c RoundChange) (phase Phase, owes bool) {
	if !c.After.Exists {
		return "", false
	}
	if c.IsOf.closed(c.Number) {
		wasClosed := c.WasOf != nil && c.WasOf.closed(c.Number) && c.Before.Exists
		switch {
		case !wasClosed:
			return PhaseFinished, false
		case !c.Changed && !c.Before.Owes:
			return "", false
		case c.Unsettled && !c.IsOf.Removed:
			return "", true
		}
		return PhaseLater, false
	}
	switch {
	case c.After.NeedsOwner != "" && c.After.NeedsOwner != c.Before.NeedsOwner:
		return PhaseNeedsOwner, false
	case c.After.Prompted && !c.Before.Prompted:
		return PhaseStarted, false
	}
	return "", false
}

// ChainState is what of a chain decides whether it has news.
type ChainState struct {
	Status                   string
	Project, Feature, Ticket string
	// Over is whether the chain goes on by itself no more.
	Over, Removed bool
	// Content is as BindingState's. It is only looked at in a chain that is over.
	Content string
}

// ChainDue reports whether a change of a chain makes an entry: it started, stopped,
// halted, finished or went on, got other labels or left the live list. As with a binding,
// so does any change of one that is over.
func ChainDue(before *ChainState, after ChainState) bool {
	if before == nil {
		return true
	}
	labels := func(c ChainState) [3]string { return [3]string{c.Project, c.Feature, c.Ticket} }
	if before.Status != after.Status || labels(*before) != labels(after) || before.Removed != after.Removed {
		return true
	}
	return after.Over && before.Content != after.Content
}
