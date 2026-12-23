package availability

import (
	"slices"
	"time"

	"github.com/fuad-daoud/relevo/internal/account"
	"github.com/fuad-daoud/relevo/internal/db"
)

// Heard is a rate limit that a server told this machine of.
type Heard struct {
	// ID names what happened there, the same however often it is told. It becomes the id
	// of the line in the history, which is kept for ever: so a limit that was told again
	// after a person cleared it, or after a restart, is known.
	ID string
	// Entry is in this machine's clock.
	Entry Entry
}

// sameReset is how far apart the ends of one limit can be read: a harness counts down to
// it in whole minutes.
const sameReset = time.Minute

// Hear takes in the limits of one answer and returns how many now gate something they did
// not before. Every one gets its line in the history once. One that is told again writes
// nothing, and one that changes nothing here does not touch the ledger.
func (g gateStore) Hear(now time.Time, heard []Heard) (recorded int, err error) {
	var fresh []Heard
	for _, h := range heard {
		known, err := g.d.UsageLimitEventKnown(h.ID)
		if err != nil {
			return 0, err
		}
		if !known {
			fresh = append(fresh, h)
		}
	}
	if len(fresh) == 0 {
		return 0, nil
	}
	// The order they were hit in, whatever the answer's: an older one counts for nothing
	// behind a newer.
	slices.SortStableFunc(fresh, func(a, b Heard) int { return a.Entry.At.Compare(b.Entry.At) })
	err = g.d.Tx(func(tx *db.Tx) error {
		for _, h := range fresh {
			did, err := g.hear(tx, now, h)
			if err != nil {
				return err
			}
			if did {
				recorded++
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return recorded, nil
}

func (g gateStore) hear(tx *db.Tx, now time.Time, h Heard) (bool, error) {
	// Another process may have heard the same answer meanwhile.
	if known, err := tx.UsageLimitEventKnown(h.ID); err != nil || known {
		return false, err
	}
	line := eventRow(FromEntry(h.Entry, ProviderOf))
	line.ID = h.ID
	if err := tx.UsageLimitEventAdd(line); err != nil {
		return false, err
	}
	own, all, lastWord, err := g.heldOn(tx, h.Entry.Subject)
	if err != nil {
		return false, err
	}
	// What this machine learned or cleared after the server hit it is the newer word, also
	// where the server's limit would last longer.
	if !h.Entry.At.After(lastWord) || covers(all, h.Entry, now) {
		return false, nil
	}
	return true, g.putShared(tx, h.Entry.Subject, own.Prune(now).Append(h.Entry), now)
}

// heldOn is what is stored on subject: the entries of its own row, those with the ones of
// its bare group, and when something was last learned of either. A row without entries was
// cleared, so that is when it was written.
func (g gateStore) heldOn(tx *db.Tx, subject string) (own, all Ledger, lastWord time.Time, err error) {
	rows, err := tx.Limits(g.scope)
	if err != nil {
		return own, all, lastWord, err
	}
	group, _, _ := account.ParseGateKey(subject)
	for _, row := range rows {
		if row.Subject != subject && row.Subject != group {
			continue
		}
		l, err := decode(row.Subject, row.Value)
		if err != nil {
			return own, all, lastWord, err
		}
		if row.Subject == subject {
			own = l
		}
		all.Entries = append(all.Entries, l.Entries...)
		word := row.UpdatedAt
		if len(l.Entries) > 0 {
			word = slices.MaxFunc(l.Entries, func(a, b Entry) int { return a.At.Compare(b.At) }).At
		}
		if word.After(lastWord) {
			lastWord = word
		}
	}
	return own, all, lastWord, nil
}

// covers reports whether l gates e's subject until e would end already.
func covers(l Ledger, e Entry, now time.Time) bool {
	until, gated := l.LimitedUntil(e.Subject, now)
	if !gated || until.IsZero() {
		return gated
	}
	return !e.Until.IsZero() && !e.Until.After(until.Add(sameReset))
}
