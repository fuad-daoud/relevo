package machinesync

import (
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/fuad-daoud/relevo/internal/changes"
	"github.com/fuad-daoud/relevo/internal/db"
)

// ErrOldCopy reports a machine whose data was put back to an old copy, or is one of two copies
// that both live: another machine has entries of its own list that it has not. Two lives of one
// machine are never put together, so nothing is exchanged with it and nothing changes.
var ErrOldCopy = errors.New("its data is an old copy")

// Compare is what an exchange with Peer begins with, before anything is fetched or applied.
// theirs is the head of every list that the peer has, and theirsAt asks it for the hash of one
// entry, ok false when it does not have that. Each hash is made over the one before it, so where
// one is equal so is everything up to it.
//
// ErrOldCopy means that nothing may be exchanged, whichever of the two has the old copy: each of
// them finds it alone. This machine remembers it of itself, and refuses every other one too,
// until it has the entry that it missed.
//
// stopped are the lists of further machines that the two hold in different versions. Those are
// left out, and all others go on. news has a sentence for the owner for each that was not told of
// before.
func Compare(d Deps, theirs []changes.Head, theirsAt func(list string, n int64) (hash [32]byte, ok bool, err error)) (stopped, news []string, err error) {
	if err := d.ownListIsWhole(theirs); err != nil {
		return nil, nil, err
	}
	mine, err := changes.Heads(d.DB)
	if err != nil {
		return nil, nil, err
	}
	for _, m := range mine {
		if m.Machine == d.DB.Machine() || slices.Contains(theirs, m) {
			continue
		}
		if m.Machine == d.Peer {
			// It may have made this entry since it said where its list ends, and another machine
			// have brought it here meanwhile. So it is asked, and has to have it.
			if hash, ok, err := theirsAt(m.List, m.Number); err != nil {
				return nil, nil, err
			} else if !ok || hash != m.Hash {
				// The peer finds the same and remembers it, so nothing is noted here.
				return nil, nil, d.oldCopyOf(d.Peer)
			}
			continue
		}
		other, err := d.otherVersion(m, theirs, theirsAt)
		if err != nil {
			return nil, nil, err
		}
		stopped = append(stopped, other...)
	}
	slices.Sort(stopped)
	news, err = d.noteStopped(mine, stopped)
	return stopped, news, err
}

// ownListIsWhole returns ErrOldCopy when the peer has an entry of this machine that is not here,
// or one did before, and notes which. A machine that lost its key is in the same place: nobody
// takes a change of its own any more.
func (d Deps) ownListIsWhole(theirs []changes.Head) error {
	if lost, err := d.DB.KeyLost(); err != nil {
		return err
	} else if lost {
		return d.oldCopyOf(d.DB.Machine())
	}
	notes, err := d.Peers.SyncNotes()
	if err != nil {
		return err
	}
	var seen []changes.Head
	if notes.OldCopy != nil {
		seen = append(seen, *notes.OldCopy)
	}
	for _, h := range theirs {
		if h.Machine == d.DB.Machine() {
			seen = append(seen, h)
		}
	}
	for _, h := range seen {
		hash, ok, err := d.DB.EntryHash(h.List, h.Number)
		if err != nil {
			return err
		}
		if !ok || hash != h.Hash {
			return errors.Join(d.oldCopyOf(d.DB.Machine()), d.Peers.NoteSync(func(n *db.SyncNotes) { n.OldCopy = &h }))
		}
	}
	if notes.OldCopy == nil {
		return nil
	}
	return d.Peers.NoteSync(func(n *db.SyncNotes) { n.OldCopy = nil })
}

func (d Deps) oldCopyOf(machine string) error {
	names, err := d.DB.MachineNames()
	if err != nil {
		return err
	}
	return fmt.Errorf("the machine %s: %w", called(names, machine), ErrOldCopy)
}

// otherVersion compares a list with the one that the peer has, at the last number that both
// have, and returns the lists to stop where they differ. A machine that began again without its
// data has a second one, and then it is that too.
func (d Deps) otherVersion(mine changes.Head, theirs []changes.Head, theirsAt func(string, int64) ([32]byte, bool, error)) (stopped []string, err error) {
	i := slices.IndexFunc(theirs, func(h changes.Head) bool { return h.Machine == mine.Machine })
	if i < 0 {
		return nil, nil
	}
	t := theirs[i]
	if t.List != mine.List {
		return []string{mine.List, t.List}, nil
	}
	here, there := mine.Hash, t.Hash
	if t.Number <= mine.Number {
		here, _, err = d.DB.EntryHash(mine.List, t.Number)
	} else {
		there, _, err = theirsAt(mine.List, mine.Number)
	}
	if err != nil || here == there {
		return nil, err
	}
	return []string{mine.List}, nil
}

// noteStopped remembers which lists stop between this machine and the peer, and returns a
// sentence for each that it did not know of.
func (d Deps) noteStopped(mine []changes.Head, stopped []string) (news []string, err error) {
	notes, err := d.Peers.SyncNotes()
	if err != nil || slices.Equal(notes.Stopped[d.Peer], stopped) {
		return nil, err
	}
	names, err := d.DB.MachineNames()
	if err != nil {
		return nil, err
	}
	for _, h := range mine {
		if slices.Contains(stopped, h.List) && !slices.Contains(notes.Stopped[d.Peer], h.List) {
			news = append(news, differ(names, d.Peer, h.Machine))
		}
	}
	return news, d.Peers.NoteSync(func(n *db.SyncNotes) {
		delete(n.Stopped, d.Peer)
		if len(stopped) == 0 {
			return
		}
		if n.Stopped == nil {
			n.Stopped = map[string][]string{}
		}
		n.Stopped[d.Peer] = stopped
	})
}

func differ(names map[string]string, peer, machine string) string {
	return fmt.Sprintf("%s has other changes of %s than this machine; the two do not exchange them, and each keeps what it has",
		called(names, peer), called(names, machine))
}

// Stopped returns the sentence of every list that is not exchanged with some machine: who began
// the exchange that found one may have ended before it told of it.
func Stopped(d *db.DB) (out []string, err error) {
	notes, err := d.SyncNotes()
	if err != nil || len(notes.Stopped) == 0 {
		return nil, err
	}
	names, err := d.MachineNames()
	if err != nil {
		return nil, err
	}
	heads, err := d.ListHeads()
	if err != nil {
		return nil, err
	}
	for _, peer := range slices.Sorted(maps.Keys(notes.Stopped)) {
		for _, h := range heads {
			if slices.Contains(notes.Stopped[peer], h.List) {
				out = append(out, differ(names, peer, h.Machine))
			}
		}
	}
	return out, nil
}
