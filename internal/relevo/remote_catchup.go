package relevo

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/fuad-daoud/relevo/internal/capture"
	"github.com/fuad-daoud/relevo/internal/chain"
	"github.com/fuad-daoud/relevo/internal/pathscope"
	"github.com/fuad-daoud/relevo/internal/remote"
	"github.com/fuad-daoud/relevo/internal/store"
)

// closedRound is a close that applyCatchUpFiles installed, as its report entry needs it.
type closedRound struct {
	View       remote.BindingView // the closed round's facts
	HaveReport bool               // a report temp was renamed into place
	HaveDiff   bool               // the diff body was stored
	GatePath   string             // where the fetched acceptance check's log landed, "" if none arrived
	// Over is the halt of a reader round whose files are over the limit, "" for none.
	Over string
}

// applyCatchUpFiles renames the fetched report and gate log into place and stores the
// diff and the log under tx. What goes wrong leaves the binding for the next tick.
func applyCatchUpFiles(rt Runtime, tx *store.Tx, b store.Binding, view remote.BindingView, cf *catchUpFetch) error {
	n := view.ClosedRound
	name := b.Name
	// A reader has no report or diff: its downloaded artifacts are renamed
	// into place instead, the output at the path reportPathFor recorded.
	if b.Shape == store.ShapeReader {
		if err := applyCatchUpArtifacts(b, n, cf); err != nil {
			return err
		}
		return applyCatchUpLog(rt, tx, b, view, cf)
	}
	if cf.ReportTemp != "" {
		path := rt.Store.ReportPath(name, n)
		if err := os.Rename(cf.ReportTemp, path); err != nil {
			return bringHomeErr(b, n, filepath.Base(path), err)
		}
	}
	if cf.DiffTemp != "" {
		path := rt.Store.DiffPath(name, n)
		if err := putFetched(tx, name, n, path, cf.DiffTemp); err != nil {
			return bringHomeErr(b, n, filepath.Base(path), err)
		}
	}
	if err := applyCatchUpLog(rt, tx, b, view, cf); err != nil {
		return err
	}
	if cf.GateTemp != "" {
		if err := os.Rename(cf.GateTemp, cf.GatePath); err != nil {
			return bringHomeErr(b, n, filepath.Base(cf.GatePath), err)
		}
	}
	return nil
}

// putFetched saves a fetched temp file as the round's file at path.
func putFetched(tx *store.Tx, name string, round int, path, temp string) error {
	f, err := os.Open(temp)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }() // it was only read
	return tx.PutRoundFileFrom(name, round, path, f)
}

func applyCatchUpLog(rt Runtime, tx *store.Tx, b store.Binding, view remote.BindingView, cf *catchUpFetch) error {
	if cf.LogTemp == "" {
		return nil
	}
	path := rt.Store.BuilderLogPath(b.Name, view.ClosedRound)
	if err := putFetched(tx, b.Name, view.ClosedRound, path, cf.LogTemp); err != nil {
		return bringHomeErr(b, view.ClosedRound, filepath.Base(path), err)
	}
	// The live mirror file would shadow the row on every read, and the
	// seal pass would later store its partial copy over the whole log.
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		slog.Warn("remove log mirror failed", "path", path, "err", err)
	}
	return nil
}

// catchUpFailureBudget is how many consecutive failures of one catch-up stage
// a closed round may suffer before the binding asks for a human. Every stage
// means the same thing -- this closed round cannot be brought home -- so they
// share one number; there is no case for another.
const catchUpFailureBudget = 10

// bringHomeErr is the sentence a person reads of a closed round's file that did not come
// or could not be written here.
func bringHomeErr(b store.Binding, round int, file string, err error) error {
	return fmt.Errorf("cannot bring home %s of round %d from %s: %w", file, round, b.Builder.Server, err)
}

// countFileFailure counts a round's file that could not be brought home, whichever file
// it was, and halts at the shared budget with err as the reason. It only queues the
// halt: each caller has its own place to deliver.
func countFileFailure(ctx context.Context, rt Runtime, tx *store.Tx, b store.Binding, err error) (store.Binding, error) {
	if b.RemoteFileFailures == 0 {
		slog.Warn("round file not brought home", "binding", b.Name, "err", err)
	}
	if b.RemoteFileFailures < catchUpFailureBudget {
		b.RemoteFileFailures++
		if b.RemoteFileFailures == catchUpFailureBudget {
			// The close answered whatever this round halted for before, and one halt
			// that was told keeps the next of its round untold.
			b = ClearHaltFields(b)
		}
	}
	if b.RemoteFileFailures < catchUpFailureBudget {
		return b, nil
	}
	return haltBinding(ctx, rt, tx, b, b.Round, b.Name+": "+err.Error())
}

// clearFileHalt ends a run of countFileFailure once every file of the round came, and
// the halt with it: what else keeps the round away says so itself.
func clearFileHalt(b store.Binding) store.Binding {
	if b.RemoteFileFailures >= catchUpFailureBudget {
		b = ClearHaltFields(b)
		b.State = store.StateActive
	}
	b.RemoteFileFailures = 0
	return b
}

// applyCatchUpAbsorb records the fetch's bundle outcome in b under tx. stop
// reports whether it already decided the binding's fate: a checked-out branch
// and an absorb failure both wait for the next tick, and the tenth failure
// halts. A fatal ref error is returned to the caller.
//
// An absorb failure is not counted when the binding's branch already holds the
// round's result: the store has the round, so the failure is not evidence that
// the round is missing, and counting it would halt a binding that is already
// caught up.
func applyCatchUpAbsorb(ctx context.Context, rt Runtime, tx *store.Tx, b store.Binding, view remote.BindingView, cf *catchUpFetch) (next store.Binding, stop bool, err error) {
	switch {
	case cf.CheckedOut:
		return b, true, nil
	case cf.AbsorbErr != nil:
		if absorbHoldsRound(ctx, rt, b, view) {
			return clearAbsorbHalt(b), false, nil
		}
		b.RemoteAbsorbFailures++
		if b.RemoteAbsorbFailures >= catchUpFailureBudget {
			next, err = haltAndSettle(ctx, rt, tx, b, cf.AbsorbErr.Error())
			return next, true, err
		}
		return b, true, nil
	case cf.Fatal != nil:
		return b, true, cf.Fatal
	}
	return clearAbsorbHalt(b), false, nil
}

// applyCatchUpBundleFailure counts a round-bundle fetch that failed and halts
// at the shared budget. The fetch half runs without the state lock, so the
// count lands here. Unlike an absorb failure there is no verified-store gate: a
// bundle that never arrived left nothing to check the round against.
func applyCatchUpBundleFailure(ctx context.Context, rt Runtime, tx *store.Tx, b store.Binding, view remote.BindingView, cf *catchUpFetch) (store.Binding, error) {
	b.RemoteBundleFailures++
	if b.RemoteBundleFailures >= catchUpFailureBudget {
		return haltAndSettle(ctx, rt, tx, b, fmt.Sprintf("%s: cannot fetch round bundle %d from %s: %s", b.Name, view.ClosedRound, b.Builder.Server, cf.BundleErr))
	}
	return b, nil
}

// absorbHoldsRound reports whether the binding's local branch already sits at
// the closed round's result commit. A round-close fetch can fail on git's own
// maintenance racing it -- a repack rewrites refs while the fetch reads them,
// and the fetch then dies on a bad object -- while the objects the round needs
// are already in the store. Such a failure says nothing about whether the
// round arrived, so it must not count toward the halt.
func absorbHoldsRound(ctx context.Context, rt Runtime, b store.Binding, view remote.BindingView) bool {
	if rt.Git == nil || view.ResultCommit == "" {
		return false
	}
	branchRef := b.Branch
	if !strings.HasPrefix(branchRef, "refs/heads/") {
		branchRef = "refs/heads/" + branchRef
	}
	sha, ok, err := rt.Git.RefSHA(ctx, b.Repo, branchRef)
	if err != nil || !ok {
		return false
	}
	return sha == view.ResultCommit
}

// clearAbsorbHalt clears a catch-up halt once a later attempt succeeds. A
// round that got through after earlier failures proves those failures were
// transient, so the binding relays again without waiting for the round to
// close.
// Both counters admit a binding here: a bundle-fetch halt must clear the same
// way as an absorb one. The round itself is untouched: only the close advances
// it.
//
// A count below the budget asked for nobody, and one of the round's files that used up
// its own has taken the halt over: what the binding asks for then stays.
func clearAbsorbHalt(b store.Binding) store.Binding {
	if b.RemoteAbsorbFailures == 0 && b.RemoteBundleFailures == 0 {
		return b
	}
	halted := b.RemoteAbsorbFailures >= catchUpFailureBudget || b.RemoteBundleFailures >= catchUpFailureBudget
	b.RemoteAbsorbFailures = 0
	b.RemoteBundleFailures = 0
	if halted && b.RemoteFileFailures < catchUpFailureBudget {
		b = ClearHaltFields(b)
		b.State = store.StateActive
	}
	return b
}

// remoteGateRecord is the closed remote round's gate record for its report
// entry: the view's result with the log this client fetched, or nil when the
// server ran no check. The record carries no Command -- the chain's repair text
// names the member's own Gate -- because the server's command is not part of
// the view. A nil record reads as chain.GateNone: the round ran no check.
//
// The log path is the one the fetch installed its bytes at, and a fetch that
// brought no log names none. A gate result the server reported without sending
// its log still reaches the entry, because the result is the fact the mirror's
// chain maps red and green from; what it does not get is a path that reads as
// a log and opens nothing.
func remoteGateRecord(a *closedRound) *store.GateRecord {
	if a.View.GateResult == "" {
		return nil
	}
	return &store.GateRecord{
		Result:  a.View.GateResult,
		LogPath: a.GatePath,
	}
}

// applyCatchUpReport queues the round's report entry: the client's own diff
// entry from the server's facts first, then the payload, the stop entry and
// the idle status, matching the inline path's order.
func applyCatchUpReport(ctx context.Context, rt Runtime, tx *store.Tx, b store.Binding, a *closedRound) (store.Binding, error) {
	n := a.View.ClosedRound
	name := b.Name

	entries, err := tx.ReadLog(name)
	if err != nil {
		return b, err
	}
	// The server already recorded a diff entry at close; writing the client's
	// own from the view's facts makes queueReport skip its own capture.
	if a.View.DiffNote != "" && !HasEntry(entries, n, store.DirToMasterMind, store.KindDiff) {
		diffPath := ""
		if a.HaveDiff {
			diffPath = rt.Store.DiffPath(name, n)
		}
		diffEntry := store.LogEntry{
			TS: rt.Now().UTC(), Round: n, Direction: store.DirToMasterMind, Kind: store.KindDiff,
			Path: diffPath, Note: a.View.DiffNote, Commits: a.View.DiffCommits, Tree: a.View.DiffTree, Confirmed: true,
		}
		if err := tx.AppendLog(name, diffEntry); err != nil {
			return b, err
		}
		entries = append(entries, diffEntry)
	}

	payload, note := catchUpPayload(b, a.View, a.HaveReport, closeClause(rt, b, a.View.ClosedRound))
	u := a.View.Usage
	if u == nil {
		// A pre-usage server ships no figure: record honestly that the server
		// sent none rather than reading a record the client does not have.
		u = remoteNoUsage(rt, b, b.RoundStartedAt, rt.Now().UTC())
	}
	next, err := queueReport(ctx, rt, tx, b, entries, reportPathFor(rt, b), payload, note, remoteGateRecord(a), u, a.View.Rusage, a.View.PriorTokens, a.View.ReportOutcome, a.View.Stopped != "", a.View.DirtyCommit, pathscope.Verdict{})
	if err != nil {
		return b, err
	}
	// After queueReport, which names the switches in the payload from the view
	// itself: logged before it, each would be named a second time. The log is
	// where the history record reads the round's builders from.
	for _, sw := range a.View.Switches {
		if sw == "" || sw == nudgeNote {
			continue
		}
		if err := tx.AppendLog(name, store.LogEntry{
			TS: rt.Now().UTC(), Round: n, Direction: store.DirToMasterMind,
			Kind: store.KindSwitch, Note: sw, Confirmed: true,
		}); err != nil {
			return next, err
		}
	}
	if a.View.Stopped != "" {
		// After queueReport, so the entry is filed under the stopped round.
		if err := tx.AppendLog(name, store.LogEntry{
			TS: rt.Now().UTC(), Round: n, Direction: store.DirToMasterMind,
			Kind: store.KindStop, Note: "stopped/" + a.View.Stopped, Confirmed: true,
		}); err != nil {
			return next, err
		}
	}
	if a.Over != "" && next.Halt == "" {
		// Only the report was fetched, so the close could not count the files itself.
		next = closeHaltOrOwe(ctx, rt, tx, next, n, a.Over)
	}
	// The caller (reconcileRemote or SyncRemote) decides whether to deliver.
	next.Builder.RemoteStatus = "idle"
	next.Builder.RemoteQueue = nil
	next.Builder.RemoteLive = nil
	return next, nil
}

// catchUpPayload builds the mastermind payload and note for a collected round:
// the stopped form when the server stopped it, else the finished form naming
// the artifact, both carrying the diff's summary lines. clause is the artifact
// clause closeClause resolved for the binding; the caller resolves it, so this
// stays pure.
func catchUpPayload(b store.Binding, view remote.BindingView, haveReport bool, clause string) (payload, note string) {
	n := view.ClosedRound
	server, name := b.Builder.Server, b.Name
	if view.Stopped != "" {
		payload, note = stopPayload(view.Stopped, name, n, " on "+server, haveReport, clause, b.Shape)
	} else {
		payload = fmt.Sprintf("The runner finished round %d on %s. %s", n, server, clause)
		// The server's own report note is what says the round closed without
		// its completion marker, and this note is the only place the client's
		// log records that. Without it an unmarked close reads as marked, and
		// Wait certifies a report nothing confirmed.
		note = view.ReportNote
	}
	if line := capture.DiffLineFromNote(view.DiffNote, view.DiffCommits, view.DiffTree, b.Branch); line != "" {
		payload = payload + "\n" + line
	}
	if line := capture.PathsLineFromNote(view.DiffNote); line != "" {
		payload = payload + "\n" + line
	}
	// The switches the round took on the server, one line each, after the diff
	// and before the usage -- the same place and the same rendering a local
	// close puts them. The client logs a switch only when a poll happens to
	// observe a candidate delta, so these are the round's own history: every
	// rotation and every leg of an A-B-A, which that one line can never be.
	for _, s := range view.Switches {
		if line := switchLine(s); line != "" {
			payload = payload + "\n" + line
		}
	}
	// A round that left uncommitted work names it in the report the
	// mastermind receives, not only in the note: the work is elsewhere and
	// its only durable copies are the sealed diff above and the snapshot ref
	// this line names, so a lone round -- no chain to halt over it -- still
	// reads as one with something to recover before it is landed.
	if view.DirtyCommit != "" {
		ref := chain.SnapshotRef(b, n)
		note = joinNotes(note, fmt.Sprintf("uncommitted work at %s", ref))
		payload = payload + "\n" + fmt.Sprintf("Uncommitted work: the branch %s holds no round %d commit; recover by commit from %s -- the round diff above is sealed around the worktree, so it names what is uncommitted.", b.Branch, n, ref)
	}
	return payload, note
}
