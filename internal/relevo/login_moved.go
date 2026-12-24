package relevo

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/fuad-daoud/relevo/internal/harness"
	"github.com/fuad-daoud/relevo/internal/resolve"
	"github.com/fuad-daoud/relevo/internal/store"
	"github.com/fuad-daoud/relevo/internal/usage"
)

// errLoginMoved refuses a resume under another login than the session's: a session
// exists only under the login that wrote it, so the start would be wasted and then
// counted against the candidate.
var errLoginMoved = fmt.Errorf("the session is under a login the round has left: %w", harness.ErrResumeUnsupported)

// startOnMovedLogin is startRound with prompt, under the login that took over from
// b's. The login of opencode is one row for the whole install, which still names the
// one the round has left, so it is moved first.
func startOnMovedLogin(ctx context.Context, rt Runtime, tx *store.Tx, b store.Binding, prompt string, entries ...store.LogEntry) (store.Binding, error) {
	if c, err := rt.Candidates.Resolve(b.BuilderCandidate); err == nil {
		if login := loginFor(rt, b, c); login != nil {
			ensureOpencodeActive(ctx, rt, *login, resolve.PickFor(ResolveDeps(rt)).Gates)
		}
	}
	return startRound(ctx, rt, tx, b, prompt, false, entries...)
}

// startOverOnLogin runs b's round again from its prompt, under the login that took
// over, after a resume was refused with errLoginMoved. The candidate did not fail,
// so nothing is counted, and it cannot repeat: the new login is recorded, and the
// next resume is under it. A start that fails returns b untouched, as the failed
// resume does, and the caller's exit path runs.
func startOverOnLogin(ctx context.Context, rt Runtime, tx *store.Tx, b store.Binding, why string, prior *usage.Usage, now time.Time) (store.Binding, bool, error) {
	text := roundPrompt(rt, tx, b, rt.Store.PromptPath(b.Name, b.Round), rt.Store.ReportPath(b.Name, b.Round), rt.Store.DonePath(b.Name, b.Round))
	login := b.BuilderAccount
	if c, err := rt.Candidates.Resolve(b.BuilderCandidate); err == nil {
		login = startLogin(rt, b, c)
	}
	// The note begins as a relaunch's does, which ingest does not count as a switch.
	note := fmt.Sprintf("relaunched builder (%s; its session stays with login %s, which the round has left for %s): picked %s for builder: same candidate, not counted",
		why, b.BuilderAccount, login, b.BuilderCandidate)
	open, entry := resumedRound(abandonSession(b), prior, note, now)
	// A fresh process reads the tree first, so it gets the full time before it
	// counts as exploring.
	open.Progress.ResumedAt = time.Time{}
	next, err := startOnMovedLogin(ctx, rt, tx, open, text, entry)
	if err != nil {
		slog.Warn("could not start the round again on its new login; falling through to the exit path",
			"binding", b.Name, "round", b.Round, "login", b.BuilderAccount, "err", err)
		return b, false, nil
	}
	return next, true, tx.SaveWithLog(next, entry)
}
