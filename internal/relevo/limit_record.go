package relevo

import (
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/fuad-daoud/relevo/internal/account"
	"github.com/fuad-daoud/relevo/internal/availability"
	"github.com/fuad-daoud/relevo/internal/store"
)

// limitEntry is the ledger entry of a limit or an outage b's own output shows.
func limitEntry(d availability.Deps, b store.Binding, now time.Time, m availability.LimitMatch) availability.Entry {
	return availability.Entry{
		Kind:    availability.RateLimited,
		Subject: limitSubject(b),
		At:      now,
		Until:   m.Until,
		Note:    availability.LimitLineNote(d, m.Whole),
		Source:  "relevo",
		Binding: b.Name,
		Owner:   b.Owner,
		Unsent:  b.Owner != "" && b.BuilderAccount != "" && (d.LoginSent == nil || !d.LoginSent(b.BuilderCandidate, b.BuilderAccount)),
	}
}

// limitSubject is what a limit of b is against: the login that hit it, so another login
// of the same provider stays usable. A binding with no account names the bare group.
func limitSubject(b store.Binding) string {
	subject := availability.ProviderOf(b.BuilderCandidate)
	if b.BuilderAccount != "" && subject != "" {
		subject = account.GateKey(subject, b.BuilderAccount)
	}
	return subject
}

// limitSentence is what the report of a round that closed on a limit says of it. The
// gate it names is the stored one: an earlier tick may have recorded it with another
// end, and a person may have lifted it since. A ledger that cannot be read names none.
func limitSentence(rt Runtime, b store.Binding, m availability.LimitMatch) string {
	if m.Line == "" {
		return ""
	}
	out := " Provider rate-limited: " + m.Line
	if l, err := availability.LoadLedger(rt.Gates); err == nil {
		if until, gated := l.LimitedUntil(limitSubject(b), rt.Now()); gated {
			return out + "; gated " + availability.GateUntilText(until) + "."
		}
	}
	return strings.TrimSuffix(out, ".") + "."
}

// recordLimit writes e to the ledger, once for each process of a round. The same output
// is read again by a later tick, by the exit and by the timeout, and a gate that a
// person lifted or that ran out meanwhile must not come back from it. A history that
// cannot be read is no evidence that the limit was recorded, and a ledger write that
// fails is reported and nothing more: neither stops what the round does next.
func recordLimit(tx *store.Tx, d availability.Deps, b store.Binding, e availability.Entry, what string, m availability.LimitMatch) {
	if recorded, err := availability.LimitRecorded(d, e, builderSince(tx, b)); err == nil && recorded {
		return
	}
	until := "cleared"
	if !e.Until.IsZero() {
		until = e.Until.Format(time.RFC3339)
	}
	slog.Warn(what,
		"binding", b.Name, "round", b.Round, "provider", e.Subject,
		"until", until, "parsed", m.Parsed, "line", m.Line)
	if err := availability.AppendEntryLocked(d, e); err != nil {
		fmt.Fprintf(os.Stderr, "relevo: could not record the gate (%s): %v\n", what, err)
	}
}

// builderSince is when b's current process began: the last switch entry of the round,
// because a nudge and a restart resume keep RoundStartedAt. The two notes about a
// process that runs on are switch entries too, and mark no start. A log that cannot be
// read leaves the start of the round.
func builderSince(tx *store.Tx, b store.Binding) time.Time {
	since := b.RoundStartedAt
	entries, _ := tx.ReadLog(b.Name)
	for _, e := range entries {
		if e.Round == b.Round && e.Kind == store.KindSwitch && e.TS.After(since) &&
			!strings.HasPrefix(e.Note, providerStallNotePrefix) && !strings.HasPrefix(e.Note, resumedIdleNotePrefix) {
			since = e.TS
		}
	}
	return since
}
