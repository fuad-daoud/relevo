package availability

import (
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/hlc"
)

// gateStampPrefix starts the write-stamp key of every gated subject, so a gate's
// stamp is never read as a config key's: both live in the one table, and no config
// section has this name.
const gateStampPrefix = "gates/"

// stampedSubjects claims an entry's own subject for a rate limit and nothing for a
// spawn failure: a spawn failure is this machine's observation of its own binaries
// failing to start, so it says nothing about another machine. A rate limit is the
// provider's quota, which every machine using the provider shares.
func stampedSubjects(e Entry) []string {
	if e.Kind != RateLimited {
		return nil
	}
	return []string{e.Subject}
}

// mutateLedgerLocked loads, prunes, applies fn and saves the ledger for a
// caller that already holds the state lock, so every ledger write serialises on
// the state lock the caller already holds. It does not take Store.WithLock
// itself: that lock is a plain mutex and is not reentrant, so a second Lock
// from the goroutine that already holds it blocks forever rather than erroring.
//
// subjects names the ledger subjects the write touched, and are what the write
// stamps: a stamp says this machine last wrote that subject's value, so it
// belongs to the subjects whose value moved and to no other. It is empty for a
// write that is not a person's edit of a gate -- a seed, a migration, a spawn
// failure -- which leaves the ledger changed and every stamp alone.
func mutateLedgerLocked(d Deps, subjects []string, fn func(Ledger) Ledger) error {
	if d.Gates == nil {
		return ErrNoGates
	}
	l, err := LoadLedger(d.Gates)
	if err != nil {
		return err
	}
	l = fn(l.Prune(d.Now()))
	return saveLedger(d, l, subjects)
}

// saveLedger writes the ledger, and for the subjects a person's edit touched
// records their write stamps in the same transaction, so a stamp is never spent on
// a ledger the machine did not keep.
//
// The stamps land only when the ledger is the machine-local file itself. A ledger
// bound to anything else -- the serve-wide ledger under its own prefix, a test
// double -- is not this machine's own, so there is no stamp to record for it.
func saveLedger(d Deps, l Ledger, subjects []string) error {
	if len(subjects) == 0 || d.Local == nil || db.KV(d.Local) != d.Gates {
		return SaveLedger(d.Gates, l)
	}
	return d.Local.Tx(func(tx *db.Tx) error {
		if err := SaveLedger(tx, l); err != nil {
			return err
		}
		for _, subject := range subjects {
			stamp, err := hlc.Next(tx.Clock(), d.Now())
			if err != nil {
				return err
			}
			if err := tx.ConfigWriteStampPut(gateStampPrefix+subject, stamp.String()); err != nil {
				return err
			}
		}
		return nil
	})
}
