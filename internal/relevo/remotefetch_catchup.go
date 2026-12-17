package relevo

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/fuad-daoud/relevo/internal/remote"
	"github.com/fuad-daoud/relevo/internal/store"
)

// catchUpFetch is the round-close download a fetch made without the lock: the
// report, diff and log files -- a reader's artifacts in place of the report and
// diff -- and the bundle's outcome. The apply half installs it under the lock.
//
// What the report does not need is not fetched here, the harness's raw output above
// all: collectRound brings it home after the report was delivered.
type catchUpFetch struct {
	View          remote.BindingView // the closed round's facts
	Abort         bool               // something did not come: the apply installs nothing, counts it, and the next tick tries again
	FileErr       error              // set with Abort when one of the round's files did not come
	BundleErr     error              // set with Abort when the bundle request itself failed, after every file came
	ReportMissing bool               // RoundFile(report), or the listing's output, was absent
	ReportTemp    string             // temp file holding the report or the reader's output, "" if none
	DiffTemp      string             // temp file holding the diff, "" if none
	Artifacts     []fetchedArtifact  // reader artifacts awaiting the apply's rename
	Over          string             // non-empty: the listing was over the limit; the apply halts after the report
	LogTemp       string             // temp file holding the log, "" if none
	GateTemp      string             // temp file holding the acceptance check's log, "" if none
	GatePath      string             // the path that log is installed at, "" if none was fetched
	CheckedOut    bool               // git refuses to move the branch (checked out somewhere): quiet retry
	AbsorbErr     error              // any other reset, absorb or UpdateRef failure: apply counts it (halt at 10)
	Fatal         error              // RefSHA failure after absorb: apply returns it as today
}

// release removes the fetch's temp files that no rename consumed. It is
// nil-safe and idempotent, so a caller can defer it before knowing whether a
// catch-up was fetched at all.
func (cf *catchUpFetch) release() {
	if cf == nil {
		return
	}
	for _, path := range []string{cf.ReportTemp, cf.DiffTemp, cf.LogTemp, cf.GateTemp} {
		if path != "" {
			_ = os.Remove(path)
		}
	}
	for _, a := range cf.Artifacts {
		if a.Temp != "" {
			_ = os.Remove(a.Temp)
		}
	}
}

// fileFailed drops the fetch, as the round's file did not come, and answers false.
func (cf *catchUpFetch) fileFailed(b store.Binding, file string, err error) bool {
	cf.Abort, cf.FileErr = true, bringHomeErr(b, cf.View.ClosedRound, file, err)
	cf.release()
	return false
}

// checkedOut reports whether err is git's refusal to touch a branch that is
// checked out somewhere, which the catch-up answers with a quiet retry. A
// branch held by any worktree counts: the reset's branch delete refuses it with
// git's own "used by worktree" wording, not "checked out".
func checkedOut(err error) bool {
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "checked out") || strings.Contains(msg, "used by worktree")
}

func warnCheckedOut(name, branch string) {
	if _, seen := checkedOutWarned.LoadOrStore(name, struct{}{}); !seen {
		slog.Info("checkout another branch, then relevo wait", "binding", name, "branch", branch)
	} else {
		slog.Debug("still checked out", "binding", name, "branch", branch)
	}
}

// fetchCatchUp runs the round-close catch-up's downloads and absorb without
// the state lock. It writes temp files or memory and changes no binding.
//
// The files are of the round this machine is at, which may not be the newest that
// closed. The branch always comes as it is after the newest.
func fetchCatchUp(ctx context.Context, rt Runtime, b store.Binding, view remote.BindingView) *catchUpFetch {
	cf := &catchUpFetch{View: roundView(view, b.Round)}
	if !fetchCatchUpFiles(ctx, rt, b, cf.View, cf) {
		return cf
	}
	fetchCatchUpBundle(ctx, rt, b, view, cf)
	return cf
}

// fetchCatchUpFiles downloads the round's report, diff, log and gate log -- a
// reader's artifacts instead of the report and diff. It reports whether the
// fetch should go on: false when one did not come (fileFailed) or when a missing
// report means the apply halts.
func fetchCatchUpFiles(ctx context.Context, rt Runtime, b store.Binding, view remote.BindingView, cf *catchUpFetch) bool {
	// A reader round has no report file and no diff: the round's output and
	// every other file come from the artifact routes instead.
	if b.Shape == store.ShapeReader {
		return fetchCatchUpArtifacts(ctx, rt, b, view, cf) && fetchCatchUpLog(ctx, rt, b, view, cf)
	}
	return fetchCatchUpReport(ctx, rt, b, view, cf) &&
		fetchCatchUpDiff(ctx, rt, b, view, cf) &&
		fetchCatchUpLog(ctx, rt, b, view, cf) &&
		fetchCatchUpGate(ctx, rt, b, view, cf)
}

// fetchCatchUpReport fetches the report into a temp file. A 404 on a stopped
// round continues without one (the apply writes the stopped payload); on any
// other close it stops the fetch so the apply can halt.
func fetchCatchUpReport(ctx context.Context, rt Runtime, b store.Binding, view remote.BindingView, cf *catchUpFetch) bool {
	name, n := b.Name, view.ClosedRound
	path := rt.Store.ReportPath(name, n)
	rc, err := rt.Remote.RoundFile(ctx, b.Builder.Server, name, n, "report")
	if remote.Is404(err) {
		cf.ReportMissing = true
		return view.Stopped != ""
	}
	if err == nil {
		cf.ReportTemp, err = downloadTemp(rt.Store.Dir(name), path, rc)
	}
	if err != nil {
		return cf.fileFailed(b, filepath.Base(path), err)
	}
	return true
}

func fetchCatchUpDiff(ctx context.Context, rt Runtime, b store.Binding, view remote.BindingView, cf *catchUpFetch) (ok bool) {
	cf.DiffTemp, ok = fetchRoundTemp(ctx, rt, b, view, "diff", rt.Store.DiffPath(b.Name, view.ClosedRound), cf)
	return ok
}

func fetchCatchUpLog(ctx context.Context, rt Runtime, b store.Binding, view remote.BindingView, cf *catchUpFetch) (ok bool) {
	cf.LogTemp, ok = fetchRoundTemp(ctx, rt, b, view, "log", rt.Store.BuilderLogPath(b.Name, view.ClosedRound), cf)
	return ok
}

// fetchRoundTemp downloads one of the round's files, of any size, into a temp file
// beside the path it will have. A round without that file leaves temp empty; any other
// failure drops the whole fetch and answers false.
func fetchRoundTemp(ctx context.Context, rt Runtime, b store.Binding, view remote.BindingView, kind, path string, cf *catchUpFetch) (temp string, ok bool) {
	name := b.Name
	rc, err := rt.Remote.RoundFile(ctx, b.Builder.Server, name, view.ClosedRound, kind)
	if remote.Is404(err) {
		return "", true
	}
	if err == nil {
		temp, err = downloadTemp(rt.Store.Dir(name), path, rc)
	}
	if err != nil {
		return "", cf.fileFailed(b, filepath.Base(path), err)
	}
	return temp, true
}

// fetchCatchUpGate fetches the closed round's acceptance-check log into a temp
// file, so the apply half can rename it into the gate log path the chain and
// the reviewer seed read. The path the log is installed at is recorded on the
// fetch, so the gate record names a file that arrived rather than one this client
// may not have written.
func fetchCatchUpGate(ctx context.Context, rt Runtime, b store.Binding, view remote.BindingView, cf *catchUpFetch) (ok bool) {
	path := rt.Store.GateLogPath(b.Name, view.ClosedRound)
	if cf.GateTemp, ok = fetchRoundTemp(ctx, rt, b, view, "gate", path, cf); cf.GateTemp != "" {
		cf.GatePath = path
	}
	return ok
}

// applyCatchUp installs a fetched catch-up under tx: what did not come, a missing
// report's halt, the downloaded files, the absorb outcome, then the report entry. The
// server is told nothing yet: it keeps the round until collectRound has all of it.
func applyCatchUp(ctx context.Context, rt Runtime, tx *store.Tx, b store.Binding, cf *catchUpFetch) (store.Binding, error) {
	view := cf.View
	if cf.FileErr != nil {
		return countFileFailure(ctx, rt, tx, b, cf.FileErr)
	}
	if cf.Abort {
		return applyCatchUpBundleFailure(ctx, rt, tx, clearFileHalt(b), view, cf)
	}
	if cf.ReportMissing && view.Stopped == "" {
		b = clearFileHalt(b)
		missing := "without a report file"
		if b.Shape == store.ShapeReader {
			missing = fmt.Sprintf("without its %s file", readerOutputLabel(rt, b))
		}
		return haltAndSettle(ctx, rt, tx, b, fmt.Sprintf("%s: %s closed round %d %s", b.Name, b.Builder.Server, view.ClosedRound, missing))
	}
	if err := applyCatchUpFiles(rt, tx, b, view, cf); err != nil {
		return countFileFailure(ctx, rt, tx, b, err)
	}
	// Before the absorb, which may fail on its own account for as long as it likes.
	b = clearFileHalt(b)
	next, stop, err := applyCatchUpAbsorb(ctx, rt, tx, b, view, cf)
	if stop {
		return next, err
	}
	b = next
	b.Builder.LastKnown = view.ResultCommit
	// The pulled result commit is the round's closed tree. It is the commit the
	// absorb just brought home, and the chain's cumulative plan diff reads it
	// where a local binding's close would carry its snapshot's tree.
	b.RoundClosedTree = view.ResultCommit
	b.RemoteAbsorbFailures = 0
	b.RemoteBundleFailures = 0
	return applyCatchUpReport(ctx, rt, tx, b, cf.closed())
}

// closed is what the report entry needs of an installed fetch.
func (cf *catchUpFetch) closed() *closedRound {
	return &closedRound{
		View:       cf.View,
		HaveReport: cf.ReportTemp != "",
		HaveDiff:   cf.DiffTemp != "",
		GatePath:   cf.GatePath,
		Over:       cf.Over,
	}
}
