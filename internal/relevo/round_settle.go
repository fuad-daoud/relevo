package relevo

import (
	"errors"
	"fmt"

	"github.com/fuad-daoud/relevo/internal/availability"
	"github.com/fuad-daoud/relevo/internal/harness"
	"github.com/fuad-daoud/relevo/internal/resolve"
	"github.com/fuad-daoud/relevo/internal/store"
)

// ErrActorChanged refuses a round that names another actor than the rounds the
// binding has already run: its tree, its files and its history are that
// actor's.
var ErrActorChanged = errors.New("a binding keeps the actor of its first round")

// RoundTerms is what came with a round besides its candidates: the actor, the
// tier and the writer's check.
type RoundTerms struct {
	Actor string
	Tier  harness.Tier
	// Candidate names the one candidate to run, gated or not; "" takes the first
	// that can run.
	Candidate string
	Check     string
	TimeoutMS int
	Repairs   int
	// Note is added to the pick's log entry; "" adds nothing.
	Note string
}

// SettleRound returns the SendOptions.Settle of a round that came with terms.
// rt must already be the round's own runtime. The candidates are tried in their
// order every round, so one whose limit has lifted is first again.
func SettleRound(rt Runtime, terms RoundTerms) func(store.Binding) (store.Binding, []store.LogEntry, error) {
	return func(b store.Binding) (store.Binding, []store.LogEntry, error) {
		reg := rt.RoleRegistry()
		role := resolve.NormRole(terms.Actor)
		shape, err := resolve.ActorShape(reg, role)
		if err != nil {
			return b, nil, err
		}
		was := b
		b.Role, b.Shape = role, shape
		// A binding has a candidate from its first round on. The builder's role
		// is spelled two ways in a record, so the names are compared.
		if was.BuilderCandidate != "" && (was.WriterRole() != b.WriterRole() || shapeOf(was) != shape) {
			return was, nil, fmt.Errorf("binding %q runs %s: %w", was.Name, was.WriterRole(), ErrActorChanged)
		}

		deps := ResolveDeps(rt)
		gates := resolve.WithSkillGates(deps, availability.Gates(AvailabilityDeps(rt)), b.CWD, nil)
		res, err := resolve.ResolveRole(reg, rt.Candidates, gates, terms.Candidate, b.WriterRole(), resolve.PickFor(deps))
		if err != nil {
			if terms.Candidate != "" {
				err = fmt.Errorf("%w %s: %w", ErrBadBuilder, terms.Candidate, err)
			}
			return b, nil, err
		}
		tier, err := RenderServedTier(rt, b.WriterRole(), res.Token(), res.Candidate.Harness, terms.Tier)
		if err != nil {
			return b, nil, err
		}

		b.Builder.Kind = res.Candidate.Harness
		b.BuilderCandidate = res.Token()
		b.BuilderAccount = res.Account
		// A candidate named for an earlier round stays named while rounds go on
		// with it, as a send on the sender's own machine leaves it.
		b.BuilderPinned = terms.Candidate != "" || (was.BuilderPinned && res.Token() == was.BuilderCandidate)
		b.Tier = string(tier)
		b.Gate, b.Regate, b.RoundTimeoutMS = terms.Check, terms.Repairs, terms.TimeoutMS

		entry := resolve.PickEntry(rt.Now().UTC(), b.Round, b.WriterRole(), res)
		if terms.Note != "" {
			entry.Note += "; " + terms.Note
		}
		return b, []store.LogEntry{entry}, nil
	}
}

// shapeOf is b's shape with the empty one, which older records hold, read as
// the writer it means.
func shapeOf(b store.Binding) string {
	if b.Shape == "" {
		return store.ShapeWriter
	}
	return b.Shape
}
