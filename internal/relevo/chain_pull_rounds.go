package relevo

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"time"

	"github.com/fuad-daoud/relevo/internal/chain"
	"github.com/fuad-daoud/relevo/internal/remote"
	"github.com/fuad-daoud/relevo/internal/store"
)

// chainRoundView is round r's closed-round facts as the catch-up reads them:
// the binding view with ClosedRound set to r and every other closed-round fact
// from the view's Round r. That makes older rounds installable by the same
// code a single closed round uses.
func chainRoundView(mv remote.ChainMemberView, r int) remote.BindingView {
	v := mv.View
	v.ClosedRound = r
	cr, ok := chainRoundEntry(mv, r)
	if !ok {
		return v
	}
	return withRoundFacts(v, cr)
}

// withRoundFacts is v as it would be had it closed cr's round last. The commit its
// branch is at stays the newest one, which is the only one the server ships a bundle of.
func withRoundFacts(v remote.BindingView, cr remote.ClosedRoundView) remote.BindingView {
	v.ClosedRound = cr.Round
	v.ReportOutcome = cr.ReportOutcome
	v.GateResult = cr.GateResult
	v.Stopped = cr.Stopped
	v.ReportNote = cr.ReportNote
	v.Switches = cr.Switches
	v.DiffNote = cr.DiffNote
	v.DiffCommits = cr.DiffCommits
	v.DiffTree = cr.DiffTree
	v.DirtyCommit = cr.DirtyCommit
	v.Usage = cr.Usage
	v.Rusage = cr.Rusage
	v.PriorTokens = cr.PriorTokens
	v.RoundStartedAt = cr.RoundStartedAt
	return v
}

// chainRoundEntry is round r's own entry from the member view, completed by
// chainRoundFacts, and whether the view lists that round at all. An unlisted
// round reports false rather than an empty entry, so "no entry" reads apart
// from an entry carrying none.
func chainRoundEntry(mv remote.ChainMemberView, r int) (remote.ClosedRoundView, bool) {
	for _, cr := range mv.Rounds {
		if cr.Round == r {
			return remote.ChainRoundFacts(cr, mv.View), true
		}
	}
	return remote.ClosedRoundView{}, false
}

// chainPullInstallRound installs one fetched round of the member cur and returns the
// member advanced past it. notLanded is why its files are not in place, and nothing else
// was written then.
func chainPullInstallRound(ctx context.Context, rt Runtime, tx *store.Tx, mv remote.ChainMemberView, cur store.Binding, f chainPulledRound) (next store.Binding, notLanded, err error) {
	cur.Round = f.round
	// The mirror's binding carries the server's start for the round it
	// installs, so a reader asking the binding sees the round's real
	// start too.
	cur.RoundStartedAt = chainPullStart(rt, f.view.RoundStartedAt)
	if notLanded = applyCatchUpFiles(rt, tx, cur, f.view, f.cf); notLanded != nil {
		return cur, notLanded, nil
	}
	cur = clearFileHalt(cur)
	if err := chainPullPromptEntry(rt, tx, cur, f.round, f.prompt, f.view.RoundStartedAt); err != nil {
		return cur, nil, err
	}
	if entry, listed := chainRoundEntry(mv, f.round); listed {
		if err := chainPullQueueEntry(rt, tx, cur, f.round, entry); err != nil {
			return cur, nil, err
		}
	}
	next, err = applyCatchUpReport(ctx, rt, tx, cur, f.cf.closed())
	return next, nil, err
}

// chainPullBranch records in cur what became of the builder's branch. One that did not
// come is counted, and what cur knows of it stays, so that the next pull asks again.
//
// A nil bcf is a branch that is here already, and one that is checked out did come. Both
// end a run of failures: a count that is left keeps the mirror of a finished chain open,
// and no later pull of such a branch would take it away.
//
// With a round's file missing too, only the file is counted: the pull tells of one
// reason at a time, and the file holds the round back on its own.
func chainPullBranch(ctx context.Context, rt Runtime, tx *store.Tx, cur store.Binding, view remote.BindingView, bcf *catchUpFetch, fileFailed bool) (store.Binding, error) {
	if bcf == nil || bcf.CheckedOut {
		return clearAbsorbHalt(cur), nil
	}
	if bcf.Fatal != nil {
		return cur, bcf.Fatal
	}
	missed := bcf.Abort || bcf.AbsorbErr != nil
	if missed && fileFailed {
		return cur, nil
	}
	var stop bool
	var err error
	if bcf.Abort {
		stop = true
		cur, err = applyCatchUpBundleFailure(ctx, rt, tx, cur, view, bcf)
	} else {
		cur, stop, err = applyCatchUpAbsorb(ctx, rt, tx, cur, view, bcf)
	}
	if err != nil {
		// The rounds are in the log already, so they and the count are saved whatever
		// comes of telling this.
		slog.Warn("halt entry owed to the next pull", "binding", cur.Name, "err", err)
	}
	if !stop {
		cur.Builder.LastKnown = view.ResultCommit
		cur.RoundClosedTree = view.ResultCommit
	}
	return cur, nil
}

// chainPullPrompt fetches one round's prompt: the staged prompt the server
// serves as the round's plan file.
func chainPullPrompt(ctx context.Context, rt Runtime, b store.Binding, r int) ([]byte, error) {
	file := filepath.Base(rt.Store.PromptPath(b.Name, r))
	rc, err := rt.Remote.RoundFile(ctx, b.Builder.Server, b.Name, r, "plan")
	if err != nil {
		return nil, bringHomeErr(b, r, file, err)
	}
	defer warnClose(rc, "chain prompt close failed", "server", b.Builder.Server, "name", b.Name, "round", r)
	body, err := io.ReadAll(io.LimitReader(rc, chainPullMaxPlanBytes+1))
	if err == nil && len(body) > chainPullMaxPlanBytes {
		err = fmt.Errorf("it is larger than %d bytes", chainPullMaxPlanBytes)
	}
	if err != nil {
		return nil, bringHomeErr(b, r, file, err)
	}
	return body, nil
}

// chainPullPromptEntry writes the round's prompt file and records the entry
// saying the member was handed it. An existing entry is left alone, so a
// re-run of an interrupted install never doubles it.
//
// The entry carries the server's own start, so a mirror's duration is the
// round's real one rather than the pull-to-close gap. A server sending no
// start falls back to the clock: the time the mirror took the round.
func chainPullPromptEntry(rt Runtime, tx *store.Tx, b store.Binding, r int, body []byte, startedAt time.Time) error {
	entries, err := tx.ReadLog(b.Name)
	if err != nil {
		return err
	}
	if HasPromptEntry(entries, r) {
		return nil
	}
	path := rt.Store.PromptPath(b.Name, r)
	if err := StagePlan(path, body); err != nil {
		return fmt.Errorf("%s: stage prompt at %s: %w", b.Name, path, err)
	}
	return tx.AppendLog(b.Name, store.LogEntry{
		TS: chainPullStart(rt, startedAt), Round: r, Direction: store.DirToBuilder,
		Kind: store.KindPrompt, Path: path, Confirmed: true,
		Note: chain.StepNote(tx, b.Name),
	})
}

// chainPullStart is the stamp a pulled round carries: the server's own start,
// or this machine's clock when it sent none.
func chainPullStart(rt Runtime, startedAt time.Time) time.Time {
	if startedAt.IsZero() {
		return rt.Now().UTC()
	}
	return startedAt.UTC()
}
