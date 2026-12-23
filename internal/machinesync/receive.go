// Package machinesync keeps the lists of changes of the owner's machines the same: it exchanges
// them with a paired machine and applies what came to this machine's store, so that all of them
// end with the same rows.
//
// It gets a handle from db.DB.SharedOnly, which cannot read this machine's secrets. Who the
// other machine is, the keys and TLS are internal/pairing's.
package machinesync

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/fuad-daoud/relevo/internal/changes"
	"github.com/fuad-daoud/relevo/internal/config"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/entry"
	"github.com/fuad-daoud/relevo/internal/filestore"
	"github.com/fuad-daoud/relevo/internal/hlc"
)

// PeerStore is what the exchanges with other machines left to remember. None of it is in the
// shared database.
type PeerStore interface {
	SyncNotes() (db.SyncNotes, error)
	NoteSync(change func(*db.SyncNotes)) error
	Peers() ([]db.Peer, error)
	PeerSynced(machine string, s db.PeerSync, heads []changes.Head) error
}

// Deps is what an exchange needs. Config must be over DB, and none of it may be left out.
type Deps struct {
	DB    *db.DB
	Peers PeerStore
	// Peer is the id of the machine that the exchange is with.
	Peer   string
	Files  *filestore.Store
	Config *config.Store
	Now    func() time.Time
}

// State is what became of an entry.
type State string

const (
	// Applied is an entry that is stored, with what it says done. A Reason says why less was
	// done than it asks for.
	Applied State = "applied"
	// Had is one that was here already.
	Had State = "had"
	// Gap is one whose predecessor is not here. Its list waits for it, and no other does.
	Gap State = "gap"
	// NeedsFiles is one that names contents that are not here. Nothing is stored until the
	// caller has put them and asks again, so no row names what nobody fetched.
	NeedsFiles State = "needs files"
	// Refused is one that is not stored: nobody here trusts who made it, or it is not what
	// its machine signed.
	Refused State = "refused"
	// Kept is one that is stored and passed on, and that this version can do nothing with.
	Kept State = "kept"
)

type Outcome struct {
	State State
	// Files are the missing contents of NeedsFiles.
	Files []string
	// Reason is why, in words for the owner.
	Reason string
}

// ErrForked reports another entry under a number that is here: somebody has another version of
// that machine's list. Nobody here can say which is right, so both keep theirs, and Compare
// finds it before the next exchange.
var ErrForked = errors.New("this list has another entry under that number")

// farAhead is how much a stamp may be ahead of the clock here. One further ahead would make
// this machine stamp from there on, and one at the very end leave it none to give.
const farAhead = 24 * time.Hour

// errUndone rolls a transaction back whose outcome is known.
var errUndone = errors.New("nothing of it is stored")

// Receive stores one entry of any list with its effect, in one transaction: so how far a list
// is here is always read off the list itself.
func Receive(d Deps, e changes.Entry) (Outcome, error) { return ReceiveWithout(d, e, nil) }

// ReceiveWithout is Receive for an entry of which some files are nowhere to be had any more.
// Its rows name them and say that they are not here.
func ReceiveWithout(d Deps, e changes.Entry, gone []string) (out Outcome, err error) {
	err = d.held(func() error {
		r := receiver{Deps: d, e: e, gone: gone}
		out, err = r.receive()
		return err
	})
	if err != nil {
		return Outcome{}, fmt.Errorf("entry %s/%d: %w", e.List, e.Number, err)
	}
	return out, nil
}

// held runs fn with the files that are found here held: they must still be here when the row
// that names them is committed. The hold comes before the transaction, as it does for
// everybody.
func (d Deps) held(fn func() error) error {
	release, err := d.Files.Hold()
	if err != nil {
		return err
	}
	defer release()
	return fn()
}

// receiver is one entry on its way in.
type receiver struct {
	Deps
	e    entry.Entry
	gone []string
	// broken is why the entry names files that no machine can have.
	broken error
	// machine is the one whose list the entry is in, and key what that list is signed with.
	machine, key string
	// later is what its list says of the same key after it and is done here already. A list comes
	// in order, so only an entry that waited has any.
	later []entry.Entry
}

func (r *receiver) receive() (out Outcome, err error) {
	err = r.DB.Tx(func(t *db.Tx) error {
		t.Arriving()
		l, known, err := t.ListOf(r.e.List)
		if err != nil {
			return err
		}
		if out, err = r.check(t, l, known); err != nil {
			return err
		}
		if out.State != "" {
			return errUndone
		}
		if !known {
			if err := t.ListPut(r.e.List, r.machine, r.key); err != nil {
				return err
			}
		}
		out, err = r.store(t)
		return err
	})
	if errors.Is(err, errUndone) {
		err = nil
	}
	if errors.Is(err, db.ErrInvalid) {
		// The entry itself cannot be kept, so nothing after it can be either.
		return Outcome{State: Refused, Reason: err.Error()}, nil
	}
	return out, err
}

// store stores an entry that was checked, and does what it says. One that says what no row
// can hold is stored without rows: it must not be lost, and it must not stop the ones after
// it.
func (r *receiver) store(t *db.Tx) (out Outcome, err error) {
	if err := t.EntryPut(r.e, true); err != nil {
		return Outcome{}, err
	}
	err = t.Try(func() (err error) {
		if r.broken != nil {
			return r.broken
		}
		out, err = r.effect(t)
		return err
	})
	if errors.Is(err, db.ErrInvalid) {
		out, err = Outcome{State: Kept, Reason: err.Error()}, nil
	}
	if err != nil || out.State == Applied {
		return out, err
	}
	return out, t.EntryApplied(r.e.List, r.e.Number, false)
}

// check is everything that comes before an entry is believed: its place in its list, who
// made it, that it is what they signed, and its files. An outcome without a state is an
// entry to store. One of this machine's own lists never is: this machine writes those itself.
func (r *receiver) check(t *db.Tx, l changes.Head, known bool) (Outcome, error) {
	own := known && l.Machine == r.DB.Machine()
	if own || (known && r.e.Number <= l.Number) {
		hash, ok, err := t.EntryHash(r.e.List, r.e.Number)
		switch {
		case err != nil:
			return Outcome{}, err
		case ok && hash == r.e.Hash:
			return Outcome{State: Had}, nil
		case own:
			return Outcome{}, ErrOldCopy
		}
		return Outcome{}, ErrForked
	}
	if r.e.Number != l.Number+1 {
		return Outcome{State: Gap}, nil
	}
	r.machine, r.key = l.Machine, l.PublicKey
	if !known {
		why, err := r.opens(t)
		if err != nil || why != "" {
			return Outcome{State: Refused, Reason: why}, err
		}
	}
	why, err := r.follows(t, l.Hash)
	if err != nil || why != "" {
		return Outcome{State: Refused, Reason: why}, err
	}
	if r.machine == r.DB.Machine() {
		return Outcome{}, ErrOldCopy // it began a list that is not here, before its shared database was lost
	}
	missing, err := r.missing()
	if err != nil || len(missing) > 0 {
		return Outcome{State: NeedsFiles, Files: missing}, err
	}
	return Outcome{}, nil
}

// opens reads whose list begins with this entry. Only a machine's own word opens one, and
// only with the key that this machine, or one that it trusts, was introduced to it by. why is
// empty for one that may.
func (r *receiver) opens(t *db.Tx) (why string, err error) {
	var v entry.Machine
	if r.e.Kind != entry.KindMachine || json.Unmarshal(r.e.Value, &v) != nil || v.PublicKey == "" {
		return "the list does not begin with its machine", nil
	}
	r.machine, r.key = r.e.Key, v.PublicKey
	known, _, err := t.Machine(r.machine)
	if err != nil || known.PublicKey == v.PublicKey {
		return "", err
	}
	if err := t.MayKnow(r.machine, v.PublicKey); errors.Is(err, db.ErrInvalid) {
		return err.Error(), nil
	} else if err != nil {
		return "", err
	}
	return fmt.Sprintf("no machine here knows %s by that key", r.machine), nil
}

// follows reports why an entry may not come after the one with the hash prev in its list.
func (r *receiver) follows(t *db.Tx, prev [32]byte) (why string, err error) {
	removed, through, err := t.MachineRemoval(r.machine)
	if err != nil {
		return "", err
	}
	if removed && r.e.Number > through[r.e.List] {
		name, err := r.name(t)
		return fmt.Sprintf("the machine %s was removed; it has to become a new machine, with `relevo machine renew` there", name), err
	}
	if err := changes.Verify(r.key, prev, r.e); err != nil {
		return err.Error(), nil
	}
	return "", nil
}

// missing returns the files of the entry that are not here.
func (r *receiver) missing() (out []string, err error) {
	for _, hash := range r.e.Files {
		has, err := r.Files.Has(hash)
		if errors.Is(err, filestore.ErrBadHash) {
			r.broken = fmt.Errorf("the file %q: %w: %w", hash, err, db.ErrInvalid)
			continue
		}
		if err != nil {
			return nil, err
		}
		if !has && !slices.Contains(r.gone, hash) {
			out = append(out, hash)
		}
	}
	return out, nil
}

// name is what the owner calls the machine of the entry.
func (r *receiver) name(t *db.Tx) (string, error) {
	m, ok, err := t.Machine(r.machine)
	if err != nil || !ok || m.Name == "" {
		return r.machine, err
	}
	return m.Name, nil
}

// ahead reports why a value with this stamp is not taken, and otherwise makes every stamp
// given here from now on a later one. A value that is not taken waits until the time it
// names is near, and Settle takes it then: its own machine has it in force, and so will every
// one that gets it that late.
func (r *receiver) ahead(t *db.Tx, stamp hlc.Stamp) (why string, err error) {
	if stamp > hlc.At(r.Now().Add(farAhead)) {
		name, err := r.name(t)
		return fmt.Sprintf("the clock of %s is ahead", name), err
	}
	return "", hlc.Observe(t.Clock(), stamp)
}
