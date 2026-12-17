package relevo

import (
	"fmt"

	"github.com/fuad-daoud/relevo/internal/availability"
	"github.com/fuad-daoud/relevo/internal/resolve"
	"github.com/fuad-daoud/relevo/internal/store"
)

// staleBuilder reports whether b's builder token names a candidate the configured set no longer holds:
// the candidate was edited or deleted after the binding picked it.
func staleBuilder(rt Runtime, b store.Binding) bool {
	if b.BuilderCandidate == "" || b.Builder.Remote() || rt.Candidates == nil {
		return false
	}
	_, ok := rt.Candidates.NameFor(b.BuilderCandidate)
	return !ok
}

// builderCannotRun says why this host cannot start b's builder now, "" when it can
// or when another host runs it. A login or an agent may go after the pick, and a
// process started without its login runs on the harness's default one.
func builderCannotRun(rt Runtime, b store.Binding) string {
	if b.BuilderCandidate == "" || b.Builder.Remote() || rt.Candidates == nil || rt.CannotRun == nil {
		return ""
	}
	c, err := rt.Candidates.Resolve(b.BuilderCandidate)
	if err != nil {
		return ""
	}
	return rt.CannotRun(c)
}

// builderGone is the reason to give b's open round to the next of its actor's
// list, "" when it keeps its builder. One a person named keeps it: its start is
// refused with the reason, and the round halts.
func builderGone(rt Runtime, b store.Binding) string {
	if staleBuilder(rt, b) {
		return "candidate " + b.BuilderCandidate + " is no longer configured"
	}
	if why := builderCannotRun(rt, b); why != "" && !b.BuilderPinned {
		return "candidate " + b.BuilderCandidate + " cannot run: " + why
	}
	return ""
}

func cannotRunRefusal(token, why string) error {
	return fmt.Errorf("builder %s: %s: %w", token, why, resolve.ErrCandidateCannotRun)
}

// Why a binding was re-picked before its round.
const (
	repickStaleToken = "stale"
	repickCannotRun  = "cannot run"
	repickWindow     = "window"
)

// windowConfigured reports whether any candidate serving b's role carries a
// window in config: the scope that keeps a host with no window from ever moving
// a binding between rounds.
func windowConfigured(rt Runtime, b store.Binding) bool {
	if rt.Candidates == nil {
		return false
	}
	for _, e := range resolve.RankedRole(rt.RoleRegistry(), rt.Candidates, b.WriterRole()) {
		if e.Candidate.Windows != nil {
			return true
		}
	}
	return false
}

// repickForRound picks b's builder again by its actor's order, with an empty
// token over availability.Gates(AvailabilityDeps(rt)) and the skill gates for
// b.CWD, then applyBuilder. It does so when b's token is stale, when this host can
// no longer run it, or, when the round names no candidate (named) and b is not
// pinned, when a window is configured and the pick now differs. A candidate a
// person named that cannot run is refused with the reason, never swapped. It
// returns b unchanged, a nil *resolve.Resolution and "" otherwise; the string is
// the reason, one of the repick constants. A window re-pick that cannot resolve
// leaves b where it is.
func repickForRound(rt Runtime, b store.Binding, named, allowYolo bool) (store.Binding, *resolve.Resolution, string, error) {
	old := b.BuilderCandidate
	why, gone := repickWindow, ""
	if staleBuilder(rt, b) {
		why, gone = repickStaleToken, "is no longer configured"
	} else if cannot := builderCannotRun(rt, b); cannot != "" {
		if named || b.BuilderPinned {
			return b, nil, "", cannotRunRefusal(old, cannot)
		}
		why, gone = repickCannotRun, "cannot run ("+cannot+")"
	}
	if gone == "" && (named || b.BuilderPinned || old == "" || b.Builder.Remote() || !windowConfigured(rt, b)) {
		return b, nil, "", nil
	}

	res, err := resolve.ResolveRole(rt.RoleRegistry(), rt.Candidates, resolve.WithSkillGates(ResolveDeps(rt), availability.Gates(AvailabilityDeps(rt)), b.CWD, nil), "", b.WriterRole(), resolve.PickFor(ResolveDeps(rt)))
	if err == nil && gone == "" && res.Token() == old {
		return b, nil, "", nil
	}
	next := b
	if err == nil {
		next, err = applyBuilder(b, res, rt.RoleRegistry(), rt.Policy, allowYolo)
	}
	if err != nil {
		if gone == "" {
			return b, nil, "", nil
		}
		return b, nil, "", fmt.Errorf("builder %s %s and no other candidate can take it: %w", old, gone, err)
	}
	return next, &res, why, nil
}

func repickLine(rt Runtime, from, why string, res resolve.Resolution) string {
	pick := resolve.PickText("builder", res, rt.Candidates)
	if why == repickStaleToken {
		return "note: builder " + from + " is no longer configured; " + pick
	}
	name := rt.Candidates.NameOf(from)
	if why == repickCannotRun {
		return "note: builder " + name + " cannot run; " + pick
	}
	for _, g := range availability.Gates(AvailabilityDeps(rt)) {
		if g.Token == from && g.Kind == availability.Scheduled && !g.Demote {
			return "note: builder " + name + " is " + g.Note + "; " + pick
		}
	}
	return "note: builder " + name + " yields to a window; " + pick
}
