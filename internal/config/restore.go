package config

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/fuad-daoud/relevo/internal/db"
)

// Restore makes one item what it was at a revision, as an edit of now: it is newer than
// whatever is in force on any machine, so it holds on all of them. Of an edit that lost to
// another machine's, the revision is the one that keeps it. An item that the revision does
// not have is removed. It returns ErrNoChange when the item is so already.
//
// An agent's files are written by RenderArrived, like those of one that arrived: they must be
// on disk before the disk is read as an edit of them.
func (s *Store) Restore(key string, rev int64) error {
	value, err := s.valueAt(key, rev)
	if err != nil {
		return err
	}
	s = s.As("config restore", fmt.Sprintf("%s of #%d", key, rev))
	if name, ok := strings.CutPrefix(key, orderPrefix); ok {
		return s.db.Tx(func(t *db.Tx) error { return s.restoreOrder(t, Section(name), value) })
	}
	sec, name, err := splitKey(key)
	if err != nil {
		return invalidValueOf(err)
	}
	if err := s.db.Tx(func(t *db.Tx) error { return s.restoreItem(t, sec, name, value) }); err != nil {
		return err
	}
	s.captureAfterWrite(sec)
	return nil
}

// valueAt is what an item was at a revision, nil when it was not there.
func (s *Store) valueAt(key string, rev int64) (json.RawMessage, error) {
	row, err := s.Revision(rev)
	if err != nil {
		return nil, err
	}
	if strings.HasPrefix(row.Source, supersededSourcePrefix) {
		var lost []Change
		if err := json.Unmarshal(row.Changes, &lost); err != nil {
			return nil, fmt.Errorf("revision #%d: %w", rev, err)
		}
		if len(lost) == 1 && lost[0].Path == key {
			return lost[0].After, nil
		}
	}
	doc, err := decodeSnapshot(row.Snapshot)
	if err != nil {
		return nil, err
	}
	if name, ok := strings.CutPrefix(key, orderPrefix); ok {
		items, err := sectionItems(doc, Section(name))
		if err != nil || !namedArraySection(Section(name)) {
			return nil, err
		}
		names := make([]string, len(items))
		for i, it := range items {
			names[i] = it.name
		}
		return mustJSON(names), nil
	}
	sec, name, err := splitKey(key)
	if err != nil {
		return nil, invalidValueOf(err)
	}
	items, err := sectionItems(doc, sec)
	return items.get(name), err
}

// sectionItems is a section of a document as its items, none when it is not there.
func sectionItems(doc Doc, sec Section) (itemList, error) {
	body, ok := doc[sec]
	if !ok {
		return nil, nil
	}
	items, err := splits(sec, body)
	return items, invalidValueOf(err)
}

func (s *Store) restoreItem(t *db.Tx, sec Section, name string, value json.RawMessage) error {
	before, err := readSnapshot(t)
	if err != nil {
		return err
	}
	items, err := sectionItems(before.doc, sec)
	if err != nil {
		return err
	}
	// The fields of this machine stay as they are: a revision can be from before they had a
	// place of their own.
	value = dropMachineFields(sec, value)
	is := items.get(name)
	if (is == nil) == (value == nil) && (is == nil || sameValue(is, value)) {
		return ErrNoChange
	}
	if value == nil {
		items = items.without(name)
	} else {
		items = items.with(name, value)
	}
	next := copyDoc(before.doc)
	if next[sec] = joins(sec, items); next[sec] == nil {
		delete(next, sec)
	}
	left := passedOver(t, before.doc)
	merged, err := mergedDoc(t, next)
	if err != nil {
		return invalidValueOf(err)
	}
	// An account of another machine can be brought back here too, where nobody uses it.
	merged, _ = withoutLoginless(judged(merged, left))
	if err := validateProspective(merged); err != nil {
		return err
	}
	if sec == Agents && value != nil {
		if err := noteArrivedAgent(t, name); err != nil {
			return err
		}
	}
	if next[sec] == nil {
		return s.deleteRecord(t, before, sec)
	}
	return s.writeRecord(t, before, sec, next[sec])
}

func (s *Store) restoreOrder(t *db.Tx, sec Section, value json.RawMessage) error {
	if !isOrder(sec, value) {
		return invalidValueOf(fmt.Errorf("%s is not the order of a list", orderKey(sec)))
	}
	row, _, err := t.Setting(orderKey(sec))
	if err != nil {
		return err
	}
	if sameValue(row.Value, value) {
		return ErrNoChange
	}
	return s.writeOrder(t, sec, value)
}
