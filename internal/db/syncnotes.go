package db

import (
	"bytes"
	"encoding/json"
	"fmt"

	"github.com/fuad-daoud/relevo/internal/entry"
)

// syncNotesKey is the kv row with SyncNotes. It is private to this machine: a note about its
// own data must not travel, and must change nothing that does.
const syncNotesKey = "sync.notes"

// SyncNotes is what the exchanges with other machines have to remember on this one.
type SyncNotes struct {
	// OldCopy is an entry of this machine's own list that another machine has and this one has
	// not: this data is an old copy. It is nil for data that is none.
	OldCopy *entry.Head `json:"old_copy,omitempty"`
	// Stopped are the lists that are not exchanged with a machine, by its id, because the two
	// hold them in different versions. The owner was told of each.
	Stopped map[string][]string `json:"stopped,omitempty"`
	// Wanted are the hashes of files that a row names and that are not here, or not whole. Each
	// exchange asks for them.
	Wanted []string `json:"wanted,omitempty"`
}

// SyncNotes leaves out what was noted with a machine that was removed since: no exchange with it
// ever looks at that again.
func (d *DB) SyncNotes() (SyncNotes, error) {
	_, n, err := syncNotes(d)
	if err != nil {
		return n, err
	}
	for peer := range n.Stopped {
		if m, _, err := d.KnownMachine(peer); err != nil {
			return SyncNotes{}, err
		} else if m.Removed {
			delete(n.Stopped, peer)
		}
	}
	return n, nil
}

// OldCopy reports whether nothing of this machine's own is exchanged any more, for a reason that
// only a new machine mends: an exchange found its data to be an old copy, or its key is lost.
func (d *DB) OldCopy() (bool, error) {
	if n, err := d.SyncNotes(); err != nil || n.OldCopy != nil {
		return err == nil, err
	}
	return d.KeyLost()
}

func syncNotes(kv interface {
	KVGet(key string) ([]byte, bool, error)
}) (raw []byte, n SyncNotes, err error) {
	raw, ok, err := kv.KVGet(syncNotesKey)
	if err != nil {
		return nil, n, err
	}
	if !ok {
		return []byte("{}"), n, nil
	}
	if err := json.Unmarshal(raw, &n); err != nil {
		return nil, SyncNotes{}, fmt.Errorf("db: kv %s: %w", syncNotesKey, err)
	}
	return raw, n, nil
}

// NoteSync changes the notes in one transaction, as exchanges with several machines can run at
// once. A change that changes nothing writes nothing.
func (d *DB) NoteSync(change func(*SyncNotes)) error {
	return d.privateHalf().Tx(func(t *Tx) error {
		was, n, err := syncNotes(t)
		if err != nil {
			return err
		}
		change(&n)
		is, err := json.Marshal(n)
		if err != nil {
			return fmt.Errorf("db: kv %s: %w", syncNotesKey, err)
		}
		if bytes.Equal(was, is) {
			return nil
		}
		return t.KVPut(syncNotesKey, is)
	})
}
