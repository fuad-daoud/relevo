package relevo

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"time"

	"github.com/fuad-daoud/relevo/internal/chain"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/housekeep"
	"github.com/fuad-daoud/relevo/internal/pathscope"
	"github.com/fuad-daoud/relevo/internal/remote"
	"github.com/fuad-daoud/relevo/internal/remote/client"
	"github.com/fuad-daoud/relevo/internal/spawn"
	"github.com/fuad-daoud/relevo/internal/store"
	"github.com/fuad-daoud/relevo/internal/text"
	"github.com/fuad-daoud/relevo/internal/view"
)

// ErrNothingToStop reports a stop on a binding with no round in flight. The
// CLI turns it into a message and exit 0: nothing to stop is an answer, not
// a failure.
var ErrNothingToStop = errors.New("no round is open; nothing to stop")

// DefaultStopGrace is the pane wrap-up grace. It survives because a stored
// binding may still carry StopGraceMS.
const DefaultStopGrace = 5 * time.Minute

// StopOptions is what a stop request may add. Empty: a headless round is
// killed at once, with no wrap-up to tune.
type StopOptions struct{}

// StopResult is what Stop did.
type StopResult struct {
	Round  int
	Action string        // "killed" | "reaped" | "gone" | "dequeued" | "stopping" | "cancelled" | "nothing"
	Grace  time.Duration // always zero; there is no wrap-up to wait out
	// Shape is the stopped binding's shape, so StopText can word the close
	// without a second store read.
	Shape string
}

// StopActionCancelled is the StopResult.Action of a stop that came before the repair round
// a failed check bought: no round was open, and that one is not sent.
const StopActionCancelled = "cancelled"

type stopAction int

const (
	stopKill    stopAction = iota // a round is open: kill the headless process
	stopDequeue                   // a queued round has no process: drop it from the queue
	stopNothing                   // no round is open
)

// stopDecision says whether a binding has an open round to stop. Pure. An
// open round is killed at once: there is no pane wrap-up, grace or
// abandonment. A queued round is checked first, since it has a zero
// RoundStartedAt: it is dropped from the queue rather than killed. The log
// decides whether a round is open, not the timestamps, and store.RoundOpen is
// the shared definition all three readers use, so they agree by construction.
func stopDecision(b store.Binding, entries []store.LogEntry, now time.Time) stopAction {
	if !store.RoundOpen(entries, b.Round) {
		return stopNothing
	}
	if !b.QueuedAt.IsZero() {
		return stopDequeue
	}
	return stopKill
}

// Stop ends an open round on purpose, so the work in it is not lost: a
// headless builder has no stdin to type into, so it is killed now and its
// round is closed without a report (`noreport stopped`). A stop is not a
// failure, so this path never switches builders. It runs entirely under the
// state lock, with refusals first so a refusal changes nothing.
func Stop(ctx context.Context, rt Runtime, name string, opts StopOptions) (StopResult, error) {
	var out StopResult
	err := rt.Store.WithLock(func(tx *store.Tx) error {
		b, err := tx.Load(name)
		if err != nil {
			return err
		}

		// Refusals first: nothing has changed yet.
		if b.State == store.StateDone {
			return fmt.Errorf("binding %q is done; nothing to stop", name)
		}
		if b.State == store.StatePaused {
			return fmt.Errorf("binding %q is paused; nothing to stop", name)
		}
		if b.Builder.Remote() {
			return stopRemote(ctx, rt, tx, b, name, &out)
		}
		if err := refuseUnsettled(tx, name); err != nil {
			return err
		}

		out.Round = b.Round
		out.Shape = b.Shape

		entries, err := tx.ReadLog(name)
		if err != nil {
			return err
		}

		how := ""
		switch stopDecision(b, entries, rt.Now().UTC()) {
		case stopNothing:
			return stopOwedRepair(tx, b, &out)
		case stopKill:
			// A stop is not a failure: signal the round's live process, then
			// end the scope a straggler may still hold, and report what
			// actually happened. Ordered so a failed stop leaves the round
			// open and nothing recorded, exactly as `done` does.
			killed, reaped, err := stopOpenRound(ctx, rt, b)
			if err != nil {
				return err
			}
			b.Builder = b.Builder.WithoutProcess()
			b = abandonSession(b)
			switch {
			case killed:
				how = "killed"
			case reaped:
				how = "reaped"
			default:
				how = "gone"
			}
		case stopDequeue:
			// Nothing to kill: the server's queue is derived from QueuedAt, so
			// clearing it drops the round.
			b.QueuedAt = time.Time{}
			how = "dequeued"
		}

		b, err = closeStopped(ctx, rt, tx, b, how)
		if err != nil {
			return err
		}
		if b.Owner != "" && rt.CloseServedRound != nil {
			// Same order as markerClose: queueReport first, then the served
			// close, so the closed round's facts are recorded.
			b = rt.CloseServedRound(ctx, rt, b)
		}
		b.StalledSince = time.Time{}
		out.Action = how
		return tx.Save(b)
	})
	afterStop(ctx, rt, name, out, err)
	return out, err
}

// stopOwedRepair is a stop between the close of a round whose gate failed and the start of
// the repair round it bought: the repair is not sent. Anything else is nothing to stop,
// also the halt owed for a check that the machine failed: that one asks a person for help,
// and stays owed.
func stopOwedRepair(tx *store.Tx, b store.Binding, out *StopResult) error {
	if b.OwedRepair == 0 {
		return ErrNothingToStop
	}
	rec, err := chain.RoundGate(tx, b.Name, b.OwedRepair)
	if err != nil {
		return err
	}
	if rec != nil && housekeep.IsEnvironmentNote(rec.Note) {
		return ErrNothingToStop
	}
	b.OwedRepair = 0
	out.Action = StopActionCancelled
	return tx.Save(b)
}

// afterStop runs Stop's post-lock side effect: the abandoned-scope delete
// after a kill. It runs outside the lock, and never changes what Stop did.
func afterStop(ctx context.Context, rt Runtime, name string, out StopResult, err error) {
	if err != nil {
		return
	}
	if out.Action == "killed" {
		// The delete's failure only logs: it never changes what Stop did.
		reapAbandoned(ctx, rt, name)
	}
}

// stopRemote stops a remote round on its server: refusals first, then the
// stop, then the close collected now instead of waiting for the next sync.
// The server has already stopped the round, so a catch-up that cannot finish
// is not an error: the next sync, pull or wait collects it. A server-chain
// member is the exception: its round stops on the server, and the chain pull
// is what collects it here.
func stopRemote(ctx context.Context, rt Runtime, tx *store.Tx, b store.Binding, name string, out *StopResult) error {
	server := b.Builder.Server
	if rt.Remote == nil {
		return ErrRemoteUnavailable
	}
	who, err := rt.Remote.WhoAmI(ctx, server)
	if err != nil {
		return fmt.Errorf("%s: %w", server, err)
	}
	if !slices.Contains(who.Features, remote.FeatureStop) {
		return fmt.Errorf("server %s predates remote stop (no %q feature); relevo unbind %s to stop the round and drop the binding",
			server, remote.FeatureStop, name)
	}
	view, err := rt.Remote.Stop(ctx, server, name)
	if err != nil {
		if refused := unsettledFromWire(err, UnsettledClass(tx, name)); refused != nil {
			return refused
		}
		var httpErr *client.HTTPError
		if errors.As(err, &httpErr) {
			switch {
			case httpErr.Status == 409 && httpErr.Body.Code == remote.CodeNothingToStop:
				return ErrNothingToStop
			case httpErr.Status == 409 && httpErr.Body.Code == remote.CodeRoundHalted:
				return fmt.Errorf("%s: round %d is halted there: %s", server, b.Round, httpErr.Body.Message)
			case httpErr.Status == 404:
				return fmt.Errorf("%s no longer has binding %q; relevo unbind %s to drop it here", server, name, name)
			}
		}
		if errors.Is(err, client.ErrUnreachable) {
			return fmt.Errorf("%s unreachable: %w", server, err)
		}
		return fmt.Errorf("%s: %w", server, err)
	}

	out.Round = b.Round
	out.Shape = b.Shape
	if view.Stopped == StopActionCancelled {
		// Nothing closed by this stop, so there is nothing of it to collect. The server
		// names the round that is not sent: this machine may still be on the one before it.
		out.Round, out.Action = view.Round, view.Stopped
		return nil
	}
	if view.RoundState == remote.RoundQueued || view.RoundState == remote.RoundRunning {
		// The server took the stop but the round is still open: a head that
		// fans the stop out to a burst node answers this way and closes on
		// a later tick. Report the request, not a close.
		out.Action = "stopping"
	} else {
		out.Action = view.Stopped
		if out.Action == "" {
			out.Action = "killed"
		}
	}

	if chain.ServerMember(tx, b.Name) {
		return nil
	}
	next, _, oerr := observeRemote(ctx, rt, tx, b)
	if oerr != nil {
		return oerr
	}
	// The observation is saved whatever the verdict: live fields go to
	// the overlay, and only a moved synced field rewrites the row.
	// The stop's caller reads the outcome from out, not from the
	// shared-row flag.
	if _, err := tx.SaveWithOverlay(next); err != nil {
		return err
	}
	return nil
}

// stopOpenRound stops what an open headless round still has running: its
// recorded process when alive, then its still-loaded scope, where a straggler
// the runner abandoned holds on. It reports what it did -- killed for a live
// process signalled, reaped for a scope ended -- so the close says what
// happened instead of claiming a kill that never was. An error means the round
// may still have something running and the caller leaves the round open.
func stopOpenRound(ctx context.Context, rt Runtime, b store.Binding) (killed, reaped bool, err error) {
	if b.Builder.PID != 0 {
		if rt.Runner == nil {
			return false, false, spawn.ErrRunnerUnavailable
		}
		alive, err := rt.Runner.Alive(ctx, handleOf(b.Builder))
		if err != nil {
			return false, false, fmt.Errorf("binding %q: check previous process %d: %w", b.Name, b.Builder.PID, err)
		}
		if alive {
			if _, err := stopProcess(ctx, rt, b, "stop"); err != nil {
				return false, false, err
			}
			killed = true
		}
	}
	reaped, err = endScope(ctx, rt, scopeUnitName(b))
	if err != nil {
		return killed, false, err
	}
	return killed, reaped, nil
}

// stopPayload is the report payload and note a stopped close writes, local or
// remote, where "" names a local stop and " on <server>" a remote one. Pure.
func stopPayload(how, name string, round int, where string, haveReport bool, clause, shape string) (payload, note string) {
	if haveReport {
		return fmt.Sprintf("The runner was stopped (%s) for round %d%s. %s", how, round, where, clause), "stopped"
	}
	return fmt.Sprintf("The runner was stopped (%s) for round %d%s; no %s was written.", how, round, where, text.OutputWord(shape == store.ShapeReader)), "noreport stopped"
}

// closeStopped closes an open round whose builder was stopped: the report is
// queued if one is on disk, and the round closes without the switch a
// builder's own exit-without-report would trigger -- a stop is not a failure.
// queueReport does the round advance, clears the stop bookkeeping and saves the
// stop's entry, filed under the round that was stopped, with the close.
func closeStopped(ctx context.Context, rt Runtime, tx *store.Tx, b store.Binding, how string) (store.Binding, error) {
	stoppedRound := b.Round
	reportPath, fellBack, serr := writeReaderSummary(rt, b)
	if serr != nil {
		slog.Warn("reader output not written", "binding", b.Name, "round", stoppedRound, "err", serr)
	}

	entries, err := tx.ReadLog(b.Name)
	if err != nil {
		return b, err
	}

	haveReport := false
	if _, err := os.Stat(reportPath); err == nil {
		haveReport = true
	}
	payload, note := stopPayload(how, b.Name, stoppedRound, "", haveReport, closeClause(rt, b, stoppedRound), b.Shape)
	if fellBack {
		note = joinNotes(note, view.ReaderFallbackNote)
	}

	next, err := queueReportWith(ctx, rt, tx, b, entries, reportPath, payload, note, nil, nil, nil, nil, "", true, "", pathscope.Verdict{}, closeExtra{log: []store.LogEntry{{
		TS: rt.Now().UTC(), Round: stoppedRound, Direction: store.DirToMasterMind,
		Kind: store.KindStop, Note: "stopped/" + how, Confirmed: true,
	}}})
	if err != nil {
		return b, err
	}
	return next, nil
}

// closeDeadMemberRound closes the round of the member a halted chain awaits
// when resumeMayCloseRound admits it. A halted member's round is the human's
// to end and a resume is that human asking, so the same close a stop writes
// is performed here -- Stop kills a live process on the way -- and the
// resume's send can then open the next round. A member the predicate leaves,
// or whose close already exists, is left to the resume's own refusal.
func closeDeadMemberRound(ctx context.Context, rt Runtime, c db.ChainRow) error {
	member, _, ok := chain.Awaited(rt.Store, c)
	if !ok {
		return nil
	}
	b, err := rt.Store.Load(member)
	if err != nil {
		return nil // a missing member is left to the resume's own failure
	}
	// A round whose start a relevo died in is not ended: the resume takes it.
	if marked, open := chainMarkedMember(rt.Store, c); open && marked == member {
		return nil
	}
	if !resumeMayCloseRound(ctx, rt, b) {
		return nil
	}
	entries, err := rt.Store.ReadLog(member)
	if err != nil || !roundOpenIn(entries, b.Round) {
		return nil
	}
	// A start that nobody can tell about is told of by the resume itself.
	if _, err := Stop(ctx, rt, member, StopOptions{}); err != nil && !IsUnsettled(err) {
		return err
	}
	return nil
}

// resumeMayCloseRound reports whether a resume may close b's open round. A
// halted member's round is the human's to end and a resume is that human
// asking, so NEEDS YOU is closed whatever pid it kept and whether its process
// is still running. Past that, a pid is the only evidence either way: a pid
// that answers dead is gone whatever state the member is in, while a round
// with no pid at all is never evidence. A live process, a probe error, or a
// state Stop refuses is left to the resume's own refusal.
func resumeMayCloseRound(ctx context.Context, rt Runtime, b store.Binding) bool {
	if b.State == store.StateDone || b.State == store.StatePaused {
		return false
	}
	if !b.QueuedAt.IsZero() {
		return false
	}
	if b.Builder.Remote() {
		return b.State == store.StateNeedsYou && b.Builder.PID == 0
	}
	if b.State == store.StateNeedsYou {
		return true
	}
	if b.Builder.PID == 0 {
		return false
	}
	if rt.Runner == nil {
		return false
	}
	alive, err := rt.Runner.Alive(ctx, handleOf(b.Builder))
	return err == nil && !alive
}
