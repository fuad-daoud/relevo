package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/fuad-daoud/relevo/internal/account"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/hlc"
)

// What an item that another machine edited does to the settings here.
//
// The newest edit of an item is stored as it came, also when the settings as a whole do not
// fit together with it: an actor can arrive before its agent does, and whether one edit fits
// to another must not depend on which came first, or two machines end with different rows.
// The reader leaves out what does not fit (see usable.go). Only an item that no machine of
// this version could have written is refused.

// syncedSourcePrefix labels the revision an applied item lands in, followed
// by the writing installation's label.
const syncedSourcePrefix = "sync:"

// supersededSourcePrefix labels the revision that keeps an edit which is not in force: it
// lost to another, or this machine cannot take it.
const supersededSourcePrefix = "sync-superseded:"

// Arrival is the edit an arriving item is of: its stamp, the machine it was made on and
// the name of that machine.
type Arrival struct {
	Stamp   hlc.Stamp
	Machine string
	Label   string
}

// ApplyIn writes one key's value, or removes the key when value is nil, in the caller's
// transaction. The caller has found it to be the newest edit. The row keeps the value, the
// stamp and the machine it came with, also where nothing else changes, because the next
// edit is weighed against them. The version moves, so a running reader reloads without a
// restart; the revision it leaves reads sync:<label>.
//
// Only the shared layer is written, without the fields naming things on this machine, so
// an arriving item can neither redirect a directory or serve policy nor carry a peer's into
// the shared body. Where this machine's own fields do not fit the item any more they are
// dropped, and the revision says so.
//
// refusal is non-nil when the item cannot land: a key this document has no shape for, or a
// value this version cannot read. Nothing was written then, and the caller records it with
// LoseIn. err is a store that failed. It says nothing about the item, so the caller rolls
// back and tries again, and never records the item as lost.
//
// The files of an agent are not written here: RenderArrived does that once the caller has
// committed.
func (d *SharedDoc) ApplyIn(t *db.Tx, key string, value json.RawMessage, from Arrival) (refusal error, err error) {
	s := d.store.As(syncedSourcePrefix+from.Label, "")
	s.arrival = &from
	if name, ok := strings.CutPrefix(key, orderPrefix); ok {
		return s.applyOrderIn(t, Section(name), value)
	}
	sec, name, err := splitKey(key)
	if err != nil {
		return invalidValueOf(err), nil
	}
	if err := validateArrivingItem(sec, name, value); err != nil {
		return err, nil
	}
	return nil, s.applyKeyIn(t, sec, name, dropMachineFields(sec, value))
}

func (s *Store) applyKeyIn(t *db.Tx, sec Section, name string, value json.RawMessage) error {
	before, err := readSnapshot(t)
	if err != nil {
		return err
	}
	if s, err = s.dropUnfitting(t, sec, name, value); err != nil {
		return err
	}
	if err := s.wholeRow(t, docKeyOf(sec, name), value); err != nil {
		return err
	}
	if err := s.arrangeRows(t, sec); err != nil {
		return err
	}
	if perItemSections[sec] {
		rows, err := settingsByKey(t)
		if err != nil {
			return err
		}
		// A section stays when its last item goes, as it does where that was edited.
		if err := markEmpty(t, sec, len(standing(sec, rows)) == 0); err != nil {
			return err
		}
	}
	if sec == Agents && value != nil {
		if err := noteArrivedAgent(t, name); err != nil {
			return err
		}
	}
	if err := t.ConfigVersionBump(); err != nil {
		return err
	}
	return s.record(t, before, nil)
}

// applyOrderIn puts a list in the order another machine gave it.
func (s *Store) applyOrderIn(t *db.Tx, sec Section, value json.RawMessage) (refusal error, err error) {
	if !isOrder(sec, value) {
		return invalidValueOf(fmt.Errorf("%s is not the order of a list", orderKey(sec))), nil
	}
	return nil, s.writeOrder(t, sec, value)
}

func isOrder(sec Section, value json.RawMessage) bool {
	var names []string
	return json.Unmarshal(value, &names) == nil && namedArraySection(sec)
}

// writeOrder stores the order of a list and puts its items in it.
func (s *Store) writeOrder(t *db.Tx, sec Section, value json.RawMessage) error {
	before, err := readSnapshot(t)
	if err != nil {
		return err
	}
	if err := s.wholeRow(t, orderKey(sec), value); err != nil {
		return err
	}
	if err := s.arrangeRows(t, sec); err != nil {
		return err
	}
	if err := t.ConfigVersionBump(); err != nil {
		return err
	}
	return s.record(t, before, nil)
}

// wholeRow stores one item as it is given, also where it says what the row has already: the
// edit it is of is another one.
func (s *Store) wholeRow(t *db.Tx, key string, value json.RawMessage) error {
	rows, err := settingsByKey(t)
	if err != nil {
		return err
	}
	row := rows[key]
	row.Key, row.Value, row.Removed = key, value, value == nil
	if err := s.edited(t, &row); err != nil {
		return err
	}
	return t.SettingPut(row)
}

// arrangeRows gives the items of a list the places that its order puts them in on every
// machine.
func (s *Store) arrangeRows(t *db.Tx, sec Section) error {
	if !namedArraySection(sec) {
		return nil
	}
	rows, err := settingsByKey(t)
	if err != nil {
		return err
	}
	order, err := orderOf(sec, rows)
	if err != nil {
		// An order that cannot be read is nobody's who could have sent this item.
		return fmt.Errorf("the order of %s: %w", sec, err)
	}
	var last int64
	for _, name := range arranged(order, standing(sec, rows)) {
		row := rows[itemKey(sec, name)]
		last = max(last+1, row.Position)
		if row.Position == last {
			continue
		}
		row.Position = last
		if err := t.SettingPut(row); err != nil {
			return err
		}
	}
	return nil
}

// dropUnfitting takes out of this machine's layer what makes an arriving item invalid: the
// directory of an account that is another harness's now, or a label set with --local. The
// item is sound, and the machines would end with different settings if one refused it for
// something only that one knows. It returns the store whose revision says what went.
func (s *Store) dropUnfitting(t *db.Tx, sec Section, name string, value json.RawMessage) (*Store, error) {
	key := docKeyOf(sec, name)
	patch, ok, err := t.SettingLocalGet(key)
	if err != nil || !ok || value == nil {
		return s, err
	}
	fields := decodeObject(patch)
	fits := func(fields map[string]json.RawMessage) bool {
		merged, err := mergePatch(value, mustJSON(fields))
		return err == nil && validItem(sec, name, merged) == nil
	}
	if fits(fields) {
		return s, nil
	}
	dropped := slices.Sorted(maps.Keys(fields))
	for _, field := range dropped {
		without := maps.Clone(fields)
		delete(without, field)
		if fits(without) {
			dropped = []string{field}
			break
		}
	}
	for _, field := range dropped {
		delete(fields, field)
	}
	if len(fields) == 0 {
		err = t.SettingLocalDelete(key)
	} else {
		err = t.SettingLocalPut(key, mustJSON(fields), s.now().UTC())
	}
	if err != nil {
		return nil, err
	}
	c := *s
	c.message = fmt.Sprintf("this machine's own %s of %s does not fit it any more and was dropped", strings.Join(dropped, ", "), key)
	return &c, nil
}

// validItem reports what is wrong with one item by itself. A directory that is not known
// here is nothing wrong with it.
func validItem(sec Section, name string, value json.RawMessage) error {
	_, err := Validate(sec, joins(sec, itemList{{name: name, value: value}}))
	if errors.Is(err, account.ErrNoDirectory) {
		return nil
	}
	return err
}

// validateArrivingItem refuses a value that this version cannot read by itself. An agents
// item that capture would reject is one, because it would fail every later Items. So is a
// section with fields of this machine that is not an object, because laying those fields
// over it replaces it and hides that it is broken, and an item of a list that does not say
// the name its key does: its row is found by the name it says, so it would land as another
// item. A delete passes.
func validateArrivingItem(sec Section, name string, value json.RawMessage) error {
	if value == nil {
		return nil
	}
	if stripsMachineFields(sec) && !perItemSections[sec] {
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(value, &obj); err != nil || obj == nil {
			return invalidValueOf(fmt.Errorf("%s: section is not an object", sec))
		}
	}
	if namedArraySection(sec) {
		said, err := itemName(decodeObject(value))
		if err != nil {
			return invalidValueOf(fmt.Errorf("%s: %w", itemKey(sec, name), err))
		}
		if said != name {
			return invalidValueOf(fmt.Errorf("%s: the item says its name is %q", itemKey(sec, name), said))
		}
	}
	if sec == Agents {
		doc, err := ParseAgentEntryDoc(name, value)
		if err != nil {
			return invalidValueOf(err)
		}
		if err := ValidateAgentEntryDoc(doc); err != nil {
			return invalidValueOf(err)
		}
	}
	return invalidValueOf(validItem(sec, name, dropMachineFields(sec, value)))
}

// LoseIn keeps an edit that is not in force in the history, and changes nothing else. rev is
// the revision that has it, from which Restore brings it back. The revision points at the
// unchanged document, so rolling back to it is a no-op.
func (d *SharedDoc) LoseIn(t *db.Tx, key string, value json.RawMessage, label, why string) (rev int64, err error) {
	before, err := readSnapshot(t)
	if err != nil {
		return 0, err
	}
	change := Change{Path: key, Op: "add", After: compactCopy(value)}
	switch {
	case value == nil:
		change = Change{Path: key, Op: "remove"}
	case !json.Valid(value):
		change.After = mustJSON(string(value))
	}
	changes, err := json.Marshal([]Change{change})
	if err != nil {
		return 0, err
	}
	doc, err := EncodeDoc(before.doc)
	if err != nil {
		return 0, err
	}
	return t.SettingRevisionAdd(db.RevisionRow{
		At: d.store.now(), Source: supersededSourcePrefix + label, Message: why, Version: before.version,
		Changes: changes, Snapshot: doc,
	})
}
