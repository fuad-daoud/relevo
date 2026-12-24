package store

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"

	"github.com/fuad-daoud/relevo/internal/db"
)

// TickState is one live binding as the daemon's tick must see it before
// skipping that binding's pass: a digest, and the two states that
// settle or retry without ever moving the digest.
type TickState struct {
	// Rev is a cheap digest of what a pass reads: the binding's row, the extent of its
	// log and of its saved files, and the binding directory's own mtime for its flat
	// round files. Equal digests mean that nothing of that changed.
	Rev string
	// AdmitsOpen is the count of mastermind entries a push route admitted
	// and has not confirmed. The settle of an admitted entry is the done
	// binding's own tick, its read-back polls outside state, and its expiry a
	// clock, so while one stands the pass cannot be skipped -- and neither
	// the admit nor the confirm moves Rev: both change the entry in place.
	AdmitsOpen int
	// RoundsOnDisk is how many rounds still have files in the binding
	// directory. Their seal can wait on the stream going quiet, which is a
	// clock and no store write, so while one stands the directory may change
	// without anything else moving, and the pass that retries the seal must run.
	RoundsOnDisk int
	// RoundsOwing is how many rounds have news that waited for a file. Only a pass tells
	// of them once it is there.
	RoundsOwing int
}

// TickState reads one row and walks the binding directory, so it is far cheaper than
// the pass it guards; a missing binding is ErrNotFound, which the caller treats as
// nothing to guard.
func (s *Store) TickState(name string) (TickState, error) {
	d, err := s.dbForRead()
	if err != nil {
		return TickState{}, err
	}
	if d == nil {
		return TickState{}, ErrNotFound
	}
	r, ok, err := d.BindingRevision(s.owner, name)
	if err != nil {
		return TickState{}, err
	}
	if !ok {
		return TickState{}, ErrNotFound
	}
	rounds, err := s.RoundsOnDisk(name)
	if err != nil {
		return TickState{}, err
	}
	return TickState{Rev: s.digest(name, r), AdmitsOpen: r.AdmitsOpen, RoundsOnDisk: len(rounds), RoundsOwing: r.RoundsOwing}, nil
}

func (s *Store) digest(name string, r db.BindingRevision) string {
	sum := sha256.New()
	_, _ = fmt.Fprintf(sum, "%s\x00%s\x00served %d/%d\x00log %d/%d files %d/%s\x00", r.Doc, r.LocalDoc,
		r.ServedClosed, r.ServedConfirmed, r.EventCount, r.EventMaxSeq, r.FileCount, r.FileMaxName)
	if fi, err := os.Stat(s.Dir(name)); err == nil {
		_, _ = fmt.Fprintf(sum, "\x00dir %d/%d", fi.Size(), fi.ModTime().UnixNano())
	}
	return hex.EncodeToString(sum.Sum(nil))
}
