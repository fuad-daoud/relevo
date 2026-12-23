package machinesync

import (
	"errors"
	"fmt"
	"slices"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/filestore"
)

// Want notes files that a row names and that are not here, or are damaged, so that the exchanges
// look for them. There is room for MaxWanted, and what was noted longest ago makes it: no machine
// may have those, and they must not keep the exchanges from the rest. A name that is no hash, which
// an entry of another version or of a broken machine can have, is none to look for: every exchange
// would fail at it.
func Want(p PeerStore, hashes ...string) error {
	hashes = slices.DeleteFunc(slices.Clone(hashes), func(hash string) bool { return !filestore.IsHash(hash) })
	if len(hashes) == 0 {
		return nil
	}
	return p.NoteSync(func(n *db.SyncNotes) {
		for _, hash := range hashes[max(0, len(hashes)-MaxWanted):] {
			n.Wanted = append(slices.DeleteFunc(n.Wanted, func(h string) bool { return h == hash }), hash)
		}
		n.Wanted = n.Wanted[max(0, len(n.Wanted)-MaxWanted):]
	})
}

// store puts a file that arrived whole into the store.
func (d Deps) store(p *filestore.Partial, hash string) error {
	if err := d.held(p.Finish); err != nil {
		return err
	}
	notes, err := d.Peers.SyncNotes()
	if err != nil || !slices.Contains(notes.Wanted, hash) {
		return err
	}
	return d.Peers.NoteSync(func(n *db.SyncNotes) {
		n.Wanted = slices.DeleteFunc(n.Wanted, func(h string) bool { return h == hash })
	})
}

// needs is a file to ask for, with where it goes on.
func (d Deps) needs(hashes []string) (out []need, err error) {
	for _, hash := range hashes {
		at, err := d.Files.Arrived(hash)
		if err != nil {
			return nil, err
		}
		out = append(out, need{Hash: hash, Offset: at})
	}
	return out, nil
}

// namedIn returns an entry that names a file and is in a list that is exchanged: no machine gets
// another file than one it is told of.
func (d Deps) namedIn(hash string, stopped []string) (at place, ok bool, err error) {
	all, err := d.DB.EntriesNaming(hash)
	if err != nil {
		return at, false, fmt.Errorf("who names %s: %w", hash, err)
	}
	for _, h := range all {
		if !slices.Contains(stopped, h.List) {
			return place{List: h.List, Number: h.Number}, true, nil
		}
	}
	return at, false, nil
}

// wrongContents makes a file that is not what it was sent as the fault of the sender.
func wrongContents(err error) error {
	if errors.Is(err, filestore.ErrWrongContents) {
		return errMalformed
	}
	return err
}
