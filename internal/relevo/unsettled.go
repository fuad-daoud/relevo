package relevo

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/fuad-daoud/relevo/internal/refusal"
	"github.com/fuad-daoud/relevo/internal/remote"
	"github.com/fuad-daoud/relevo/internal/remote/client"
	"github.com/fuad-daoud/relevo/internal/store"
)

// ErrStartUnsettled reports that an earlier relevo died while it started a process of
// this binding, and that nobody can tell whether the process runs.
var ErrStartUnsettled = refusal.Sentinel("relevo cannot tell whether an earlier start still runs")

// unsettledFact says what a human has to look for. The start's token stays out of it.
func unsettledFact(r store.Runner) string {
	what := "the runner"
	switch {
	case r.Check != nil:
		return fmt.Sprintf(unsettledWords, fmt.Sprintf("check run %d (step %s)", r.Round, r.Check.Step))
	case r.Part == store.PartRound:
	case r.Part == store.PartGate, r.Part == store.PartCheck:
		what = "the " + r.Part
	default:
		what = "the verify consult"
	}
	return fmt.Sprintf(unsettledWords, fmt.Sprintf("%s of round %d of %s", what, r.Round, r.Name()))
}

const unsettledWords = "relevo died while it started %s, and cannot tell whether that process runs"

// unsettledText adds how a human ends it.
func unsettledText(r store.Runner) string {
	return fmt.Sprintf("%s; end it if it does, then relevo unbind %s", unsettledFact(r), r.Name())
}

// refuseUnsettled keeps a verb from reporting a round as stopped whose process may run,
// and from starting another one in the same tree.
func refuseUnsettled(tx *store.Tx, name string) error {
	r := tx.Unsettled(name)
	if r == nil {
		return nil
	}
	if c, ok := unsettledChain(tx, name); ok {
		return refusal.Classed(ErrChainUnsettled, chainUnsettledText(c, *r))
	}
	return refusal.Classed(ErrStartUnsettled, unsettledText(*r))
}

// IsUnsettled reports whether a verb was refused for a start that nobody can tell about.
func IsUnsettled(err error) bool {
	return errors.Is(err, ErrStartUnsettled) || errors.Is(err, ErrChainUnsettled)
}

// haltUnsettled puts a binding with such a start in front of a human. Nothing else of
// it advances: each step could start a second process beside the first. A member's chain
// speaks for it.
func haltUnsettled(ctx context.Context, rt Runtime, tx *store.Tx, b store.Binding, r store.Runner) error {
	if b.State == store.StateDone {
		return nil
	}
	if c, ok := unsettledChain(tx, b.Name); ok {
		if err := chainTellUnsettled(ctx, rt, tx, c); !errors.Is(err, ErrChainUnsettled) {
			return err
		}
		return nil
	}
	next, err := haltAndSettle(ctx, rt, tx, b, b.Name+": "+unsettledText(r))
	if err != nil {
		return err
	}
	_, err = tx.SaveWithOverlay(next)
	return err
}

// unsettledFromWire is class with a server's words, when that is what it refused, and
// otherwise nil.
func unsettledFromWire(err, class error) error {
	var httpErr *client.HTTPError
	if !remoteCode(err, http.StatusConflict, remote.CodeStartUnsettled) || !errors.As(err, &httpErr) {
		return nil
	}
	return refusal.Classed(class, httpErr.Body.Message)
}
