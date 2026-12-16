package config

import (
	"encoding/json"
	"maps"
	"slices"

	"github.com/fuad-daoud/relevo/internal/db"
)

// A caller writes the document it read, which is the shared settings under this
// machine's overrides. What of it may go into the shared rows is worked out here:
// not the fields that name things on this machine, not a value that came out of an
// override, and not what another process changed since the caller read it.

// EditOf returns a copy of s whose writes are edits of base, the document the
// caller read. Only what the caller changed in it is written, so two processes that
// edit two items at once both keep their edit. Without it a written body replaces
// the whole section, which is what an import asks for.
func (s *Store) EditOf(base Doc) *Store {
	c := *s
	c.base = base
	if c.base == nil {
		c.base = Doc{}
	}
	return &c
}

// sharedHalf writes the machine fields each section of doc carries to the local
// layer and returns the prospective shared document: before with the rest of each
// named section in place of what it held, or without one that is to stay removed.
// The caller stores that in the same transaction: the stripped shared half and the
// override that resupplies it are not right alone.
func (s *Store) sharedHalf(t *db.Tx, before Doc, doc Doc) (Doc, error) {
	prospective := copyDoc(before)
	for _, sec := range Sections {
		body, ok := doc[sec]
		if !ok {
			continue
		}
		overrides, err := readLocalPatches(t, sec)
		if err != nil {
			return nil, err
		}
		stored, held := before[sec]
		if !held && s.base != nil && sameValue(s.base[sec], body) {
			// Removed since the caller read it, and the caller did not touch it.
			continue
		}
		var merged json.RawMessage
		if held {
			if merged, err = mergeLocal(sec, stored, overrides); err != nil {
				return nil, err
			}
		}
		if body, err = s.rebased(sec, merged, body); err != nil {
			return nil, invalidValueOf(err)
		}
		shared, taken, err := splitMachineFields(sec, body)
		if err != nil {
			return nil, invalidValueOf(err)
		}
		// Judged against the merged body: the shared one lacks the machine
		// fields already, so comparing against it would clear nothing.
		taken = clearedFields(sec, merged, body, overrides, taken)
		if held {
			if shared, err = withoutOverrides(sec, stored, shared, overrides); err != nil {
				return nil, invalidValueOf(err)
			}
		}
		if err := s.writeMachineFields(t, overrides, taken); err != nil {
			return nil, err
		}
		prospective[sec] = shared
	}
	return prospective, nil
}

// writeMachineFields lays taken over the overrides stored for the same keys. Every
// other field of an override stays, because the write that carries a machine field
// says nothing about it.
func (s *Store) writeMachineFields(t *db.Tx, overrides, taken map[string]json.RawMessage) error {
	next := overlaid(overrides, taken)
	for _, key := range slices.Sorted(maps.Keys(taken)) {
		if sameValue(overrides[key], next[key]) {
			continue
		}
		if err := t.SettingLocalPut(key, next[key], s.now().UTC()); err != nil {
			return err
		}
	}
	return nil
}

// overlaid returns overrides with the fields of taken laid over them.
func overlaid(overrides, taken map[string]json.RawMessage) map[string]json.RawMessage {
	out := make(map[string]json.RawMessage, len(overrides)+len(taken))
	maps.Copy(out, overrides)
	for key, patch := range taken {
		next := decodeObject(out[key])
		maps.Copy(next, decodeObject(patch))
		out[key] = mustJSON(next)
	}
	return out
}

// withoutOverrides takes out of a written body what this machine's overrides put
// into the document its writer read. An override is this machine's alone, and
// storing the body as it came would hand it to every other machine with the next
// edit of any other field. stored is the shared body before the write.
func withoutOverrides(sec Section, stored, body json.RawMessage, overrides map[string]json.RawMessage) (json.RawMessage, error) {
	if len(overrides) == 0 {
		return body, nil
	}
	items, err := splits(sec, body)
	if err != nil {
		return nil, err
	}
	was, err := splits(sec, stored)
	if err != nil {
		return nil, err
	}
	changed := false
	for i, it := range items {
		own := decodeObject(overrides[docKeyOf(sec, it.name)])
		takeFields(own, machineFields[sec])
		if len(own) == 0 || was.index(it.name) < 0 {
			continue
		}
		before := dropMachineFields(sec, was.get(it.name))
		read, err := mergePatch(before, mustJSON(own))
		if err != nil {
			return nil, err
		}
		items[i].value = carry(read, it.value, before)
		changed = true
	}
	if !changed {
		return body, nil
	}
	return joins(sec, items), nil
}

// rebased carries the caller's changes over to current, the merged body this
// section has now: what the caller left alone is as it is now, or as gone as it is
// now, and what it changed is the caller's.
func (s *Store) rebased(sec Section, current, body json.RawMessage) (json.RawMessage, error) {
	if s.base == nil || sameValue(s.base[sec], current) {
		return body, nil
	}
	var lists [3]itemList
	for i, part := range []json.RawMessage{s.base[sec], current, body} {
		if len(part) == 0 {
			part = emptyBody(sec)
		}
		var err error
		if lists[i], err = splits(sec, part); err != nil {
			return nil, err
		}
	}
	read, now, written := lists[0], lists[1], lists[2]
	carried := func(list itemList) itemList {
		var out itemList
		for _, it := range list {
			if value := carry(read.get(it.name), written.get(it.name), now.get(it.name)); value != nil {
				out = append(out, item{name: it.name, value: value})
			}
		}
		return out
	}
	// The order is the caller's only when the caller changed it: the order it read
	// may be one that another command has replaced since.
	if reordered(read, now, written) {
		return joins(sec, woven(carried(written), carried(now), read)), nil
	}
	return joins(sec, woven(carried(now), carried(written), read)), nil
}

// reordered reports whether the caller moved items it read that are still there.
func reordered(read, now, written itemList) bool {
	common := func(list itemList) []string {
		var names []string
		for _, it := range list {
			if read.index(it.name) >= 0 && now.index(it.name) >= 0 && written.index(it.name) >= 0 {
				names = append(names, it.name)
			}
		}
		return names
	}
	return !slices.Equal(common(read), common(written))
}

// woven returns list in its own order with the items only other has put in, each
// after the one it follows in other. An item that is new in list keeps its place
// before them, so that when two commands each add one last, the first stays as its
// command left it.
func woven(list, other, read itemList) itemList {
	at := 0
	for _, it := range other {
		if i := list.index(it.name); i >= 0 {
			at = i + 1
			continue
		}
		for at < len(list) && read.index(list[at].name) < 0 && other.index(list[at].name) < 0 {
			at++
		}
		list = slices.Insert(list, at, it)
		at++
	}
	return list
}

// carry returns current with the change from read to written made to it. A nil
// value is one that is not there. Two objects are taken apart, so that a change to
// one field leaves the others as they are now; of anything else the written value
// stands whole, because half a list is no list a person wrote.
func carry(read, written, current json.RawMessage) json.RawMessage {
	switch {
	case sameValue(read, written):
		return current
	case sameValue(read, current):
		return written
	}
	from, to := objectOf(written), objectOf(current)
	if from == nil || to == nil {
		return written
	}
	was, out := decodeObject(read), map[string]json.RawMessage{}
	for field := range from {
		to[field] = carry(was[field], from[field], to[field])
	}
	for field, value := range to {
		if _, kept := from[field]; !kept {
			value = carry(was[field], nil, value)
		}
		if value != nil {
			out[field] = value
		}
	}
	return mustJSON(out)
}

// objectOf is raw's fields, or nil when it is no object.
func objectOf(raw json.RawMessage) map[string]json.RawMessage {
	var obj map[string]json.RawMessage
	if json.Unmarshal(raw, &obj) != nil {
		return nil
	}
	return obj
}

// emptyBody is sec's body when it holds nothing.
func emptyBody(sec Section) json.RawMessage {
	if namedArraySection(sec) {
		return json.RawMessage("[]")
	}
	return json.RawMessage("{}")
}
