package machinesync

import (
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"time"

	"github.com/fuad-daoud/relevo/internal/config"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/entry"
)

// Two edits of one item conflict when neither of their authors knew of the other. The newer
// one is in force on every machine, and the other one is told of and can be brought back.
//
// Applying an entry does not look for that: whether an edit was known to a later one can only
// be said when both are here. So the keys that arrive are noted, and looked at when an
// exchange has nothing left to fetch.

// touchedKey is the store_meta row with the items of the settings that arrived since the last
// look for conflicts. It is written with the entry, so a kill between the two loses no look.
const touchedKey = "sync.touched"

func touched(t interface {
	MetaGet(key string) (string, bool, error)
}) (keys []string, err error) {
	text, ok, err := t.MetaGet(touchedKey)
	if err != nil || !ok {
		return nil, err
	}
	err = json.Unmarshal([]byte(text), &keys)
	return keys, err
}

func touch(t *db.Tx, key string) error {
	keys, err := touched(t)
	if err != nil || slices.Contains(keys, key) {
		return err
	}
	return putTouched(t, append(keys, key))
}

func untouch(t *db.Tx, key string) error {
	keys, err := touched(t)
	if err != nil || !slices.Contains(keys, key) {
		return err
	}
	return putTouched(t, slices.DeleteFunc(keys, func(k string) bool { return k == key }))
}

func putTouched(t *db.Tx, keys []string) error {
	text, err := json.Marshal(keys)
	if err != nil {
		return err
	}
	return t.MetaPut(touchedKey, string(text))
}

// Settle ends an exchange that has nothing left to fetch. It applies what can be by now of the
// entries that wait, and looks for conflicts in the settings that arrived since the last time.
func Settle(d Deps) error {
	if err := Resume(d); err != nil {
		return err
	}
	keys, err := touched(d.DB)
	if err != nil {
		return err
	}
	return Conflicts(d, keys)
}

// Conflicts records the edits of these items that lost to one whose author did not know of
// them. An edit is recorded once, and only on the machines that had a part in it, so that a
// new machine is not told of everything that ever was.
func Conflicts(d Deps, keys []string) error {
	doc := d.Config.Doc()
	names, err := d.DB.MachineNames()
	if err != nil {
		return err
	}
	notes, err := d.Peers.SyncNotes()
	if err != nil {
		return err
	}
	stopped := slices.Concat(slices.Collect(maps.Values(notes.Stopped))...)
	for _, key := range keys {
		if err := d.DB.Tx(func(t *db.Tx) error {
			t.Arriving()
			h, err := historyOf(t, key, d.DB.Machine())
			if err != nil {
				return err
			}
			if waits, err := h.waits(t, stopped); err != nil || waits {
				return err // the note stays, and the next exchange looks again
			}
			for _, lost := range h.losers() {
				if err := h.record(t, doc, names, lost); err != nil {
					return err
				}
			}
			return untouch(t, key)
		}); err != nil {
			return fmt.Errorf("conflicts of %s: %w", key, err)
		}
	}
	return nil
}

// edit is one edit of an item, as an entry tells of it.
type edit struct {
	id    entry.Edit
	value entry.Text
	over  *entry.Edit
}

// history is the edits of one item. Each names the one it was made over, so they are a tree.
type history struct {
	key   string
	edits map[entry.Edit]edit
	// kept is the edit in force, the zero value when the item is none of these.
	kept entry.Edit
	// me is this machine.
	me string
}

func historyOf(t *db.Tx, key, me string) (history, error) {
	h := history{key: key, edits: map[entry.Edit]edit{}, me: me}
	row, ok, err := t.Setting(key)
	if err != nil || !ok {
		return h, err
	}
	kept := entry.Edit{Stamp: row.Stamp, Machine: row.Machine}
	made, err := t.EntriesOf(entry.KindSetting, key)
	if err != nil {
		return h, err
	}
	for _, m := range made {
		var v entry.Setting
		if json.Unmarshal(m.Value, &v) != nil {
			continue // it is kept for a version that can read it
		}
		id := entry.Edit{Stamp: v.Stamp, Machine: m.Machine}
		if id.Newer(kept) {
			continue // it was not taken here, for a reason that was told when it came
		}
		h.edits[id] = edit{id: id, value: v.Value, over: v.Replaced}
	}
	if _, ok := h.edits[kept]; ok {
		h.kept = kept
	}
	return h, nil
}

// line is an edit and those it was made over, the latest first. missing is the one before
// them that no entry here tells of, nil when the line begins with a new item.
func (h history) line(id entry.Edit) (line []edit, missing *edit) {
	seen := map[entry.Edit]bool{}
	for {
		e, ok := h.edits[id]
		if !ok || seen[id] {
			return line, &line[len(line)-1]
		}
		seen[id] = true
		line = append(line, e)
		if e.over == nil {
			return line, nil
		}
		id = *e.over
	}
}

// waits reports whether an edit that the one in force was made over is still on its way. It
// could show that its author knew of one that looks lost. An edit from before the list of its own
// machine began is in no list, and is not waited for. One of the same moment is: the command that
// begins a list often goes on to edit.
func (h history) waits(t *db.Tx, stopped []string) (bool, error) {
	if h.kept == (entry.Edit{}) {
		return false, nil
	}
	_, first := h.line(h.kept)
	if first == nil {
		return false, nil
	}
	began, err := t.ListBegan(first.over.Machine)
	if err != nil || first.over.Stamp.Time().Before(began) {
		return false, err
	}
	return mayFollow(t, first.over.Machine, stopped)
}

// mayFollow reports whether entries of a machine can still come here. None do of one that nobody
// introduced here, of one whose list is stopped, nor of one that was removed once its list is here
// up to where it was: waiting for them, nothing would ever be told of this item again.
func mayFollow(t *db.Tx, machine string, stopped []string) (bool, error) {
	for _, list := range stopped {
		if l, _, err := t.ListOf(list); err != nil || l.Machine == machine {
			return false, err
		}
	}
	if m, _, err := t.Machine(machine); err != nil || m.PublicKey == "" {
		return false, err
	}
	removed, through, err := t.MachineRemoval(machine)
	if err != nil || !removed {
		return true, err
	}
	for list, last := range through {
		if l, _, err := t.ListOf(list); err != nil || l.Number < last {
			return true, err
		}
	}
	return false, nil
}

// losers returns the edits that no other was made over and that are not in force, the oldest
// first. One whose value was in force after the two parted is lost to nobody, also when it was
// changed since: whoever did that knew what it said.
func (h history) losers() (out []entry.Edit) {
	if h.kept == (entry.Edit{}) {
		return nil
	}
	over := map[entry.Edit]bool{h.kept: true}
	for _, e := range h.edits {
		if e.over != nil {
			over[*e.over] = true
		}
	}
	for id, e := range h.edits {
		if over[id] {
			continue
		}
		kept, _ := h.parted(id)
		if !slices.ContainsFunc(kept, func(k edit) bool { return sameValue(e.value, k.value) }) {
			out = append(out, id)
		}
	}
	slices.SortFunc(out, func(a, b entry.Edit) int {
		if a.Newer(b) {
			return 1
		}
		return -1
	})
	return out
}

// parted returns the edits that led to the one in force and to a lost one since the last that
// both were made over, each the latest first and never empty.
func (h history) parted(lost entry.Edit) (kept, gone []edit) {
	kept, _ = h.line(h.kept)
	gone, _ = h.line(lost)
	for i, e := range gone {
		at := slices.IndexFunc(kept, func(k edit) bool { return k.id == e.id })
		if at >= 0 {
			// The one in force is itself the last in common when a clock went back and the lost
			// one was made over it.
			return kept[:max(at, 1)], gone[:max(i, 1)]
		}
	}
	return kept, gone
}

// sameValue reports whether two values say the same, however they are written.
func sameValue(a, b entry.Text) bool {
	if a == b {
		return true
	}
	var x, y any
	return json.Unmarshal([]byte(a), &x) == nil && json.Unmarshal([]byte(b), &y) == nil && reflect.DeepEqual(x, y)
}

// mine reports whether this machine had a part in a conflict: it made one of the edits that
// are lost, or the one that began what is in force beside them.
func (h history) mine(lost entry.Edit) bool {
	kept, gone := h.parted(lost)
	return kept[len(kept)-1].id.Machine == h.me || slices.ContainsFunc(gone, func(e edit) bool { return e.id.Machine == h.me })
}

func (h history) record(t *db.Tx, doc *config.SharedDoc, names map[string]string, lost entry.Edit) error {
	if !h.mine(lost) {
		return nil
	}
	if known, err := t.ConflictKnown(h.key, lost); err != nil || known {
		return err
	}
	var value json.RawMessage
	if v := h.edits[lost].value; v != "" {
		value = json.RawMessage(v)
	}
	rev, err := doc.LoseIn(t, h.key, value, called(names, lost.Machine),
		fmt.Sprintf("the edit made on %s at %s is newer", called(names, h.kept.Machine), h.kept.Stamp.Time().UTC().Format(time.RFC3339)))
	if err != nil {
		return err
	}
	return t.ConflictAdd(db.Conflict{Key: h.key, Kept: h.kept, Lost: lost, LostRev: rev, At: time.Now()})
}

func called(names map[string]string, machine string) string {
	if name := names[machine]; name != "" {
		return name
	}
	return machine
}
