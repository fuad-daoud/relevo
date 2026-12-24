package relevo

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"

	"github.com/fuad-daoud/relevo/internal/chain"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/refusal"
	"github.com/fuad-daoud/relevo/internal/spawn"
	"github.com/fuad-daoud/relevo/internal/store"
	"github.com/fuad-daoud/relevo/internal/workflow"
)

// ErrChainUnsettled is ErrStartUnsettled for a process of a chain: a check, a cleanup or
// one of a member. It is one of its own because other verbs release it, as a chain that
// loses a member to `relevo unbind` cannot go on.
var ErrChainUnsettled = refusal.Sentinel("relevo cannot tell whether an earlier start of the chain still runs")

// chainUnsettled returns such a start, nil when the chain has none.
func chainUnsettled(tx *store.Tx, c db.ChainRow) (*store.Runner, error) {
	if r := tx.UnsettledCheck(c); r != nil {
		return r, nil
	}
	members, err := tx.ChainMembers(c.Name)
	if err != nil {
		return nil, err
	}
	for _, m := range members {
		if r := tx.Unsettled(m.Binding); r != nil {
			return r, nil
		}
	}
	return nil, nil
}

type memberReader interface {
	ChainByMember(name string) (db.ChainRow, error)
}

// unsettledChain returns the chain whose verbs release an unsettled start of the binding.
// A chain that is done has let go of its members.
func unsettledChain(r memberReader, name string) (db.ChainRow, bool) {
	c, err := r.ChainByMember(name)
	return c, err == nil && c.Status != string(workflow.StatusDone)
}

// UnsettledClass is the class of a refusal for an unsettled start of the binding.
func UnsettledClass(r memberReader, name string) error {
	if _, ok := unsettledChain(r, name); ok {
		return ErrChainUnsettled
	}
	return ErrStartUnsettled
}

// chainUnsettledText says what a human has to look for, and the verbs that take the
// human's word that it has ended. The start's token stays out of it.
func chainUnsettledText(c db.ChainRow, r store.Runner) string {
	return fmt.Sprintf("%s; end it if it does, then relevo chain --resume --name %s goes on, or relevo done %s closes the chain",
		unsettledFact(r), c.Name, c.Name)
}

// chainHaltUnsettled halts a running chain that has such a start: it can neither be settled
// nor made again, and another process in the same tree could run beside it. It reports
// whether there is one.
//
// The row is read again, as the caller may have listed it before it took the lock.
func chainHaltUnsettled(ctx context.Context, rt Runtime, tx *store.Tx, c db.ChainRow) (bool, error) {
	r, err := chainUnsettled(tx, c)
	if r == nil || err != nil {
		return false, err
	}
	cur, err := tx.Chain(c.Name)
	if err != nil || chainFlowTerminal(workflow.Status(cur.Status)) {
		return true, err
	}
	return true, chainHaltFor(ctx, rt, tx, cur, *r)
}

// chainHaltFor makes r the reason the chain is halted for. A start that takes the place of
// another in the round the chain awaits is marked, so that a resume waits for that round
// instead of ending it.
func chainHaltFor(ctx context.Context, rt Runtime, tx *store.Tx, c db.ChainRow, r store.Runner) error {
	st, err := chain.WorkflowState(c)
	if err != nil {
		return err
	}
	if st.Starting == nil && r.Check == nil && r.Round == st.Awaiting.Round && chain.FlowActorMatch(chainFlowActor(tx, c, r.Name()), st.Awaiting.Member) {
		st.Starting = &st.Awaiting
		if c, err = chainPutState(tx, c, st); err != nil {
			return err
		}
	}
	return chainSweepFlowHalt(ctx, rt, tx, c, chainUnsettledText(c, r))
}

// chainTellUnsettled refuses a verb until the chain's own reason names the start that
// nobody can tell about, and makes it the reason. The next verb is then from somebody who
// was told to look for the process.
func chainTellUnsettled(ctx context.Context, rt Runtime, tx *store.Tx, c db.ChainRow) error {
	r, err := chainUnsettled(tx, c)
	if r == nil || err != nil || c.Status == string(workflow.StatusDone) {
		return err
	}
	// A halt adds the end of the last red check's log to its reason.
	if c.Status == string(workflow.StatusHalted) && strings.HasPrefix(c.Reason, chainUnsettledText(c, *r)) {
		return nil
	}
	if err := chainHaltFor(ctx, rt, tx, c, *r); err != nil {
		return err
	}
	return refusal.Classed(ErrChainUnsettled, chainUnsettledText(c, *r))
}

// chainResumeUnsettled lets go of such a start, since the human who resumes was told of it.
func chainResumeUnsettled(ctx context.Context, rt Runtime, tx *store.Tx, c db.ChainRow) error {
	if r, err := chainUnsettled(tx, c); r == nil || err != nil {
		return err
	}
	err := chainReleaseUnsettled(ctx, rt, tx, c)
	if errors.Is(err, ErrChainUnsettled) {
		return stillHaltedf("chain %s is still halted: %s", c.Name, err)
	}
	return err
}

// chainReleaseUnsettled takes the word of a human who was told of such a start that its
// process does not run, and ends the checks in flight. The human is told first otherwise,
// and of a second start after the first.
func chainReleaseUnsettled(ctx context.Context, rt Runtime, tx *store.Tx, c db.ChainRow) error {
	if err := chainTellUnsettled(ctx, rt, tx, c); err != nil {
		return err
	}
	told, err := chainUnsettled(tx, c)
	if err != nil {
		return err
	}
	if err := chainKillRunningChecks(ctx, rt, tx, c); err != nil || told == nil {
		return err
	}
	if told.Check == nil {
		if err := releaseStart(tx, *told); err != nil {
			return err
		}
	}
	return chainTellUnsettled(ctx, rt, tx, c)
}

// releaseStart forgets a start, so that its round is started again. A round that has left
// its report or its marker did run, and is closed from them.
func releaseStart(tx *store.Tx, r store.Runner) error {
	slog.Warn("letting go of a start whose process may still run", "name", r.Name(), "part", r.Part, "round", r.Round)
	if r.Part == store.PartRound {
		report, done := tx.RoundEndPaths(r.Name(), r.Round)
		if fileExists(report) || fileExists(done) {
			if err := tx.RunnerAdopt(r, spawn.EndedPID, r.At.Unix()); !errors.Is(err, store.ErrStartOutdated) {
				return err
			}
		}
	}
	return tx.RunnerGone(r)
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
