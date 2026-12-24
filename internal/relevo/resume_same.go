package relevo

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/fuad-daoud/relevo/internal/store"
)

// sameSessionNotePrefix marks the switch entry a same-session resume writes,
// followed by the session id, so the once-per-session cap can count it.
const sameSessionNotePrefix = "resumed same session"

// transportPromptFormat is sent into a session whose last turn a connection
// error cut off.
const transportPromptFormat = `Your previous turn was cut off by a connection error. Continue from the tree as it stands and do not redo finished work. ` + backgroundDiedSentence + ` Finish in the foreground: write the report to %s, then create %s.`

// stallPromptFormat is sent into a session whose model went silent and whose
// step relevo aborted.
const stallPromptFormat = `Your model went silent and relevo aborted the step. Continue from the tree as it stands and do not redo finished work. ` + backgroundDiedSentence + ` Finish in the foreground: write the report to %s, then create %s.`

const stallReaderNote = "Your model went silent and relevo aborted the step."

const transportReaderNote = "Your previous turn was cut off by a connection error."

func sameSessionResumes(entries []store.LogEntry, round int, sess string) int {
	prefix := sameSessionNotePrefix + " " + sess + " "
	var n int
	for _, e := range entries {
		if e.Round == round && e.Kind == store.KindSwitch && strings.HasPrefix(e.Note, prefix) {
			n++
		}
	}
	return n
}

// transportPrompt renders the message for a session a transport error cut off.
func transportPrompt(rt Runtime, b store.Binding) string {
	done := rt.Store.DonePath(b.Name, b.Round)
	if b.Shape == store.ShapeReader {
		return fmt.Sprintf(readerContinuationPromptFormat, done) + " " + transportReaderNote
	}
	return fmt.Sprintf(transportPromptFormat, rt.Store.ReportPath(b.Name, b.Round), done) + opencodeTimeoutNote
}

// stallPrompt renders the message for a session whose silent step was aborted.
func stallPrompt(rt Runtime, b store.Binding) string {
	done := rt.Store.DonePath(b.Name, b.Round)
	if b.Shape == store.ShapeReader {
		return fmt.Sprintf(readerContinuationPromptFormat, done) + " " + stallReaderNote
	}
	return fmt.Sprintf(stallPromptFormat, rt.Store.ReportPath(b.Name, b.Round), done) + opencodeTimeoutNote
}

// resumeSameSession resumes b's session once, on the same candidate and
// uncounted against max_switches. It refuses, returning b untouched, when no
// session is known, when this session has had its one resume, or when the
// resume cannot start; the caller's exit path then runs as it always did.
func resumeSameSession(ctx context.Context, rt Runtime, tx *store.Tx, b store.Binding, entries []store.LogEntry, cause, prompt string, now time.Time) (store.Binding, bool, error) {
	sess := b.Builder.StreamSessionID
	if sess == "" || sameSessionResumes(entries, b.Round, sess) >= 1 {
		return b, false, nil
	}
	src := roundSource(rt, b, b.RoundStartedAt, now)
	prior := recordUsage(ctx, rt, src)
	recordAllowance(rt, src)
	note := fmt.Sprintf("%s %s of %s after %s: same candidate, not counted",
		sameSessionNotePrefix, sess, b.BuilderCandidate, cause)
	open, entry := resumedRound(b, prior, note, now)
	next, err := resumeRound(ctx, rt, tx, open, sess, prompt, false, entry)
	if errors.Is(err, errLoginMoved) {
		return startOverOnLogin(ctx, rt, tx, b, cause, prior, now)
	}
	if err != nil {
		slog.Warn("same-session resume failed; falling through to the exit path",
			"binding", b.Name, "round", b.Round, "session", sess, "err", err)
		return b, false, nil
	}
	return next, true, tx.SaveWithLog(next, entry)
}
