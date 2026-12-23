package availability

import (
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/hlc"
)

// GateStore keeps what one scope's gates are computed from: its ledger, and as a
// db.KV the small documents beside it.
//
// The ledger is in two databases by whom an entry concerns. A rate limit is the
// provider's quota, which every machine using the provider shares, so it is in the
// shared one. Every other entry says only what this machine ran into, and is in the
// private one.
type GateStore interface {
	db.KV
	// Ledger reads every entry, the expired ones too.
	Ledger() (Ledger, error)
	// Record adds entries, each with its line in the history, in one transaction for
	// each of the two databases it touches.
	Record(entries ...Entry) error
	// Clear removes the rate limits on every subject match accepts that are live at
	// ev.At, and records ev with their number and the age of the oldest. With none to
	// remove it writes nothing.
	Clear(match func(subject string) bool, ev Event) (removed int, err error)
	// Hear takes in the limits that a server's answer named.
	Hear(now time.Time, heard []Heard) (recorded int, err error)
}

// errStaleEdit reports an edit that a newer one already replaced.
var errStaleEdit = errors.New("a newer edit of this limit is already stored")

// LoadLedger reads a scope's ledger. A nil store reads as an empty one. Expired
// entries are not pruned; callers prune against their own notion of time.
func LoadLedger(g GateStore) (Ledger, error) {
	if g == nil {
		return Ledger{}, nil
	}
	return g.Ledger()
}

type gateStore struct {
	db.KV
	d     *db.DB
	scope string
}

// MachineGates is the store of the gates on this machine's own rounds.
func MachineGates(d *db.DB) GateStore { return gateStore{KV: d, d: d} }

// ServeGates is the store of the gates a server keeps for its clients' rounds,
// beside the machine's own in the same databases.
func ServeGates(d *db.DB) GateStore {
	return gateStore{KV: db.PrefixKV{KV: d, Prefix: db.ServeScope + "."}, d: d, scope: db.ServeScope}
}

func (g gateStore) Ledger() (Ledger, error) {
	shared, err := g.d.Limits(g.scope)
	if err != nil {
		return Ledger{}, err
	}
	local, err := g.d.LocalLimits(g.scope)
	if err != nil {
		return Ledger{}, err
	}
	var out Ledger
	for _, row := range append(shared, local...) {
		l, err := decode(row.Subject, row.Value)
		if err != nil {
			return Ledger{}, err
		}
		out.Entries = append(out.Entries, l.Entries...)
		out.Other = append(out.Other, l.Other...)
	}
	// Rows come in the order of their last edit, which settles entries of one time.
	slices.SortStableFunc(out.Entries, func(a, b Entry) int { return a.At.Compare(b.At) })
	return out, nil
}

func (g gateStore) Record(entries ...Entry) error {
	var shared, local []Entry
	for _, e := range entries {
		if e.Kind == RateLimited {
			shared = append(shared, e)
		} else {
			local = append(local, e)
		}
	}
	if len(shared) > 0 {
		if err := g.d.Tx(func(tx *db.Tx) error { return each(shared, g.recordShared, tx) }); err != nil {
			return err
		}
	}
	if len(local) == 0 {
		return nil
	}
	return g.d.Private().Tx(func(tx *db.Tx) error { return each(local, g.recordLocal, tx) })
}

func each(entries []Entry, do func(*db.Tx, Entry) error, tx *db.Tx) error {
	for _, e := range entries {
		if err := do(tx, e); err != nil {
			return err
		}
	}
	return nil
}

// The subject's row is read in the transaction that writes it. Another process can
// gate the same subject meanwhile, and the callers do not all hold one lock: a
// server's owners each have their own.

func (g gateStore) recordShared(tx *db.Tx, e Entry) error {
	value, err := tx.LimitValue(g.scope, e.Subject)
	if err != nil {
		return err
	}
	l, err := decode(e.Subject, value)
	if err != nil {
		return err
	}
	if err := g.putShared(tx, e.Subject, l.Prune(e.At).Append(e), e.At); err != nil {
		return err
	}
	return tx.UsageLimitEventAdd(eventRow(FromEntry(e, ProviderOf)))
}

func (g gateStore) recordLocal(tx *db.Tx, e Entry) error {
	value, err := tx.LocalLimitValue(g.scope, e.Subject)
	if err != nil {
		return err
	}
	l, err := decode(e.Subject, value)
	if err != nil {
		return err
	}
	if value, err = encode(l.Prune(e.At).Append(e)); err != nil {
		return err
	}
	if err := tx.LocalLimitPut(g.scope, e.Subject, value); err != nil {
		return err
	}
	return tx.LocalLimitEventAdd(eventRow(FromEntry(e, ProviderOf)))
}

// putShared writes a subject's row with the stamp of an edit made at at.
func (g gateStore) putShared(tx *db.Tx, subject string, l Ledger, at time.Time) error {
	value, err := encode(l)
	if err != nil {
		return err
	}
	stamp, err := hlc.Next(tx.Clock(), at)
	if err != nil {
		return err
	}
	kept, err := tx.LimitPut(db.Limit{Scope: g.scope, Subject: subject, Value: value, Stamp: stamp, UpdatedAt: at})
	if err != nil {
		return err
	}
	if !kept {
		return fmt.Errorf("%s: %w", subject, errStaleEdit)
	}
	return nil
}

func (g gateStore) Clear(match func(subject string) bool, ev Event) (removed int, err error) {
	err = g.d.Tx(func(tx *db.Tx) error {
		rows, err := tx.Limits(g.scope)
		if err != nil {
			return err
		}
		for _, row := range rows {
			if !match(row.Subject) {
				continue
			}
			l, err := decode(row.Subject, row.Value)
			if err != nil {
				return err
			}
			l, n, oldest := clearLimits(l.Prune(ev.At), row.Subject)
			if n == 0 {
				continue
			}
			removed += n
			if ev.Since.IsZero() || oldest.Before(ev.Since) {
				ev.Since = oldest
			}
			if err := g.putShared(tx, row.Subject, l, ev.At); err != nil {
				return err
			}
		}
		if removed == 0 {
			return nil
		}
		ev.Note = fmt.Sprintf("cleared %d entries", removed)
		return tx.UsageLimitEventAdd(eventRow(ev))
	})
	if err != nil {
		return 0, err
	}
	return removed, nil
}

// clearLimits removes every rate limit on subject and returns the ledger without
// them, how many there were, and the At of the oldest: how long the gate was live.
func clearLimits(l Ledger, subject string) (rest Ledger, removed int, oldest time.Time) {
	for _, e := range l.Entries {
		if e.Kind != RateLimited || e.Subject != subject {
			continue
		}
		removed++
		if oldest.IsZero() || e.At.Before(oldest) {
			oldest = e.At
		}
	}
	return l.Clear(RateLimited, subject), removed, oldest
}
