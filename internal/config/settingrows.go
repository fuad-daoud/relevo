package config

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/hlc"
)

// How sections lie in the settings' rows: one row per item of a per-item section,
// and one row for the whole body of any other.

// emptySectionsKey is the store_meta row naming the per-item sections that are
// there but hold nothing, space separated. Such a section has no row to say so,
// and absent is another thing than empty: an empty actors section still hides the
// roles section.
const emptySectionsKey = "config.empty"

// metaReader is the part of a reader that the list of empty sections needs.
type metaReader interface {
	MetaGet(key string) (string, bool, error)
}

func emptySections(t metaReader) ([]string, error) {
	text, _, err := t.MetaGet(emptySectionsKey)
	return strings.Fields(text), err
}

// markEmpty records whether sec is there without holding anything.
func markEmpty(t *db.Tx, sec Section, empty bool) error {
	held, err := emptySections(t)
	if err != nil || slices.Contains(held, string(sec)) == empty {
		return err
	}
	if empty {
		held = append(held, string(sec))
	} else {
		held = slices.DeleteFunc(held, func(name string) bool { return name == string(sec) })
	}
	return t.MetaPut(emptySectionsKey, strings.Join(held, " "))
}

// rowKey is the section and item a settings row belongs to. ok is false for a row
// this build has no section for, which every read skips and no write touches.
func rowKey(key string) (sec Section, name string, ok bool) {
	head, name, split := strings.Cut(key, keySeparator)
	sec = Section(head)
	return sec, name, known(sec) && split == perItemSections[sec]
}

// readDoc joins the stored rows into the shared document. A removed item is no part
// of it; secrets never are.
func readDoc(t docReader) (Doc, error) {
	rows, err := t.Settings(false)
	if err != nil {
		return nil, err
	}
	empty, err := emptySections(t)
	if err != nil {
		return nil, err
	}
	items := map[Section]itemList{}
	for _, row := range rows {
		if sec, name, ok := rowKey(row.Key); ok {
			items[sec] = append(items[sec], item{name: name, value: row.Value})
		}
	}
	doc := Doc{}
	for _, sec := range Sections {
		if len(items[sec]) > 0 || slices.Contains(empty, string(sec)) {
			doc[sec] = joins(sec, items[sec])
		}
	}
	return doc, nil
}

// storeItems makes sec's rows hold items, writing only the rows that differ, and
// moves the version once. present is whether the section is there at all, which
// only a section of no items needs to be told.
//
// An item that changed or went away gets a stamp of its own, so that an old edit
// of one item can never ride on a later edit of another. An unchanged one keeps
// its row as it is, also when it is only moved in its list: the order of a list is a
// setting by itself.
func (s *Store) storeItems(t *db.Tx, sec Section, items itemList, present bool) error {
	rows, err := settingsByKey(t)
	if err != nil {
		return err
	}
	held := maps.Clone(rows)
	maps.DeleteFunc(held, func(key string, _ db.Setting) bool {
		of, _, ok := rowKey(key)
		return !ok || of != sec
	})
	var order []string
	if namedArraySection(sec) {
		if order, err = orderOf(sec, rows); err != nil {
			return invalidValueOf(fmt.Errorf("the order of %s: %w", sec, err))
		}
		if s.arrival != nil {
			items = items.arranged(order)
		}
	}
	if err := s.putItems(t, sec, items, held); err != nil {
		return err
	}
	if err := s.removeRows(t, held); err != nil {
		return err
	}
	if s.arrival == nil && namedArraySection(sec) {
		// An item that arrives says nothing about the order, which arrives by itself.
		if err := s.keepOrder(t, sec, order); err != nil {
			return err
		}
	}
	if perItemSections[sec] {
		if err := markEmpty(t, sec, present && len(items) == 0); err != nil {
			return err
		}
	}
	return t.ConfigVersionBump()
}

// putItems writes the items whose row in held differs, and takes every item out of held.
func (s *Store) putItems(t *db.Tx, sec Section, items itemList, held map[string]db.Setting) error {
	var last int64
	for _, it := range items {
		key := docKeyOf(sec, it.name)
		row, ok := held[key]
		delete(held, key)
		changed := !ok || row.Removed || !sameValue(row.Value, it.value)
		place := row.Position
		if namedArraySection(sec) {
			// An item keeps its place while it still stands after the one before it,
			// so that adding, editing or removing one leaves the others' rows alone.
			// A new one has no place yet, which is before every other.
			if place <= last {
				place = last + 1
			}
			last = place
		}
		if !changed && place == row.Position {
			continue
		}
		row.Key, row.Position = key, place
		if changed {
			row.Value, row.Removed = it.value, false
			if err := s.edited(t, &row); err != nil {
				return err
			}
		}
		if err := t.SettingPut(row); err != nil {
			return err
		}
	}
	return nil
}

// removeRows marks rows as removed. The row stays, because its stamp is what tells
// an older edit from another machine that this item is gone.
func (s *Store) removeRows(t *db.Tx, rows map[string]db.Setting) error {
	for _, key := range slices.Sorted(maps.Keys(rows)) {
		row := rows[key]
		if row.Removed {
			continue
		}
		row.Value, row.Removed = nil, true
		if err := s.edited(t, &row); err != nil {
			return err
		}
		if err := t.SettingPut(row); err != nil {
			return err
		}
	}
	return nil
}

// edited dates a row whose value changed: with a new stamp, or with the one it came with
// when another machine made the edit.
//
// What a machine is set up with is nobody's edit and has no stamp, so that it never
// outranks one. That goes for a new row alone: a row that had another value before may be
// on other machines with it, and two values of one stamp would stay different for good.
func (s *Store) edited(t *db.Tx, row *db.Setting) error {
	isNew := row.UpdatedAt.IsZero()
	row.UpdatedAt = s.now().UTC()
	if s.arrival != nil {
		row.Stamp, row.Machine = s.arrival.Stamp, s.arrival.Machine
		return nil
	}
	if s.seeding && isNew {
		return nil
	}
	stamp, err := hlc.Next(t.Clock(), s.now())
	if err != nil {
		return err
	}
	// The empty machine is the one this store belongs to.
	row.Stamp, row.Machine = stamp, ""
	return nil
}
