package config

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// Which fields of the config doc name things on the writing machine, and so
// never leave it. An account's config dir and home are directories on this
// filesystem, and the policy's serve block configures this host's server.
// They leave every shared write for the local layer instead, while the shared
// body keeps every field meaning the same thing everywhere.

// machineFields lists, per section, the fields routed to the local layer. A
// whole-section field leaves the section object; on a per-item section the
// same fields leave every item, under that item's name.
var machineFields = map[Section][]string{
	Accounts: {"config_dir", "home"},
	Policy:   {"serve"},
}

func stripsMachineFields(sec Section) bool { return len(machineFields[sec]) > 0 }

// splitMachineFields divides one section body into the staying shared half
// and the overrides describing this machine, keyed by doc key. The split is
// total: no machine field survives shared and no shared field diverts, so a peer
// receives the whole of what means the same everywhere.
func splitMachineFields(sec Section, body json.RawMessage) (shared json.RawMessage, patches map[string]json.RawMessage, err error) {
	if !stripsMachineFields(sec) {
		return body, nil, nil
	}
	fields := machineFields[sec]
	if perItemSections[sec] {
		return splitItemMachineFields(sec, body, fields)
	}

	var obj map[string]json.RawMessage
	if err := json.Unmarshal(body, &obj); err != nil || obj == nil {
		return nil, nil, fmt.Errorf("%s: section is not an object: %w", sec, err)
	}
	taken := takeFields(obj, fields)
	if len(taken) == 0 {
		return body, nil, nil
	}
	patch, err := json.Marshal(taken)
	if err != nil {
		return nil, nil, err
	}
	remaining, err := json.Marshal(obj)
	if err != nil {
		return nil, nil, err
	}
	return remaining, map[string]json.RawMessage{string(sec): patch}, nil
}

func splitItemMachineFields(sec Section, body json.RawMessage, fields []string) (json.RawMessage, map[string]json.RawMessage, error) {
	items, err := splits(sec, body)
	if err != nil {
		return nil, nil, err
	}
	patches := map[string]json.RawMessage{}
	for i, it := range items {
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(it.value, &obj); err != nil || obj == nil {
			return nil, nil, fmt.Errorf("%s: item %s is not an object: %w", sec, it.name, err)
		}
		taken := takeFields(obj, fields)
		if len(taken) == 0 {
			continue
		}
		patch, err := json.Marshal(taken)
		if err != nil {
			return nil, nil, err
		}
		remaining, err := json.Marshal(obj)
		if err != nil {
			return nil, nil, err
		}
		items[i].value = remaining
		patches[itemKey(sec, it.name)] = patch
	}
	if len(patches) == 0 {
		return body, nil, nil
	}
	return joins(sec, items), patches, nil
}

// takeFields moves fields out of obj and returns them under the names this package
// looks them up by. Letter case does not count, as it does not for the decoder that
// reads the section: a field it would use must not stay in the shared row. Of two
// spellings the later in sort order wins, which is the one that decoder takes from a
// merged body, whose keys are sorted.
func takeFields(obj map[string]json.RawMessage, fields []string) map[string]json.RawMessage {
	taken := make(map[string]json.RawMessage, len(fields))
	for _, key := range slices.Sorted(maps.Keys(obj)) {
		for _, field := range fields {
			if strings.EqualFold(key, field) {
				taken[field] = obj[key]
				delete(obj, key)
			}
		}
	}
	return taken
}

// respelled returns one item's value with its machine fields under the names this
// package looks them up by, so that an override is found again by the write that
// changes or clears it.
func respelled(sec Section, value json.RawMessage) json.RawMessage {
	obj := decodeObject(value)
	taken := takeFields(obj, machineFields[sec])
	if len(taken) == 0 {
		return value
	}
	maps.Copy(obj, taken)
	return mustJSON(obj)
}

// clearedFields returns the overrides a write must add to clear machine
// fields the written body lacks: one null per field the stored body holds and
// the written body does not. Without them a field unset on this machine would
// keep returning from the previous write's row, and `relevo config unset` on
// it would report success while changing nothing.
func clearedFields(sec Section, stored, body json.RawMessage, overrides, patches map[string]json.RawMessage) map[string]json.RawMessage {
	fields, ok := machineFields[sec]
	if !ok {
		return patches
	}
	if perItemSections[sec] {
		return clearedItemFields(sec, stored, body, overrides, patches)
	}
	storedSet := fieldSet(stored, fields)
	bodySet := fieldSet(body, fields)
	for _, field := range fields {
		if _, held := storedSet[field]; !held {
			continue
		}
		if _, kept := bodySet[field]; !kept {
			patches = addPatch(patches, string(sec), field, json.RawMessage("null"))
		}
	}
	return patches
}

// clearedItemFields is clearedFields for each item of body. An item body lacks is
// left out: its override says nothing while the item is gone, and is the only place
// that knows the directory when a rollback brings the item back. An item that is new
// in body is judged against that override instead, or it would take over the fields
// of the removed item of its name. stored is empty when the section is not there.
func clearedItemFields(sec Section, stored, body json.RawMessage, overrides, patches map[string]json.RawMessage) map[string]json.RawMessage {
	if len(stored) == 0 {
		stored = emptyBody(sec)
	}
	storedItems, err := splits(sec, stored)
	if err != nil {
		return patches
	}
	bodyItems, err := splits(sec, body)
	if err != nil {
		return patches
	}
	for _, it := range bodyItems {
		key := itemKey(sec, it.name)
		was := storedItems.get(it.name)
		if was == nil {
			was = overrides[key]
		}
		held, kept := fieldSet(was, machineFields[sec]), fieldSet(it.value, machineFields[sec])
		for field := range held {
			if _, still := kept[field]; !still {
				patches = addPatch(patches, key, field, json.RawMessage("null"))
			}
		}
	}
	return patches
}

// staleFields returns the overrides that clear what a removed item left in this
// machine's layer where it makes the item now taking its name invalid. A rollback and
// an arrival need it: their bodies hold no machine field, so nothing in them tells a
// directory that still belongs from one that does not. A field not in the way stays,
// because it is what completes an item that comes back. before and target are the
// shared bodies of sec. One that cannot be taken apart clears nothing: the check of
// the whole document refuses a broken target, and a broken before is no reason to
// keep the config from being rolled back out of it.
func staleFields(sec Section, before, target json.RawMessage, overrides map[string]json.RawMessage) map[string]json.RawMessage {
	if !perItemSections[sec] || !stripsMachineFields(sec) || len(target) == 0 {
		return nil
	}
	if len(before) == 0 {
		before = emptyBody(sec)
	}
	live, err := splits(sec, before)
	if err != nil {
		return nil
	}
	items, err := splits(sec, target)
	if err != nil {
		return nil
	}
	var stale map[string]json.RawMessage
	for _, it := range items {
		key := itemKey(sec, it.name)
		if live.index(it.name) >= 0 || len(overrides[key]) == 0 {
			continue
		}
		merged, err := mergePatch(it.value, overrides[key])
		if err != nil {
			return nil
		}
		if field := fieldInTheWay(sec, it.name, merged); field != "" {
			stale = addPatch(stale, key, field, json.RawMessage("null"))
		}
	}
	return stale
}

// fieldInTheWay returns the machine field without which an invalid item is valid, or
// "" when there is none. It looks for one, because an override only ever holds the
// field of one harness, beside which an old snapshot may have put that of another.
func fieldInTheWay(sec Section, name string, value json.RawMessage) string {
	valid := func(value json.RawMessage) bool {
		_, err := Validate(sec, joins(sec, itemList{{name: name, value: value}}))
		return err == nil
	}
	if valid(value) {
		return ""
	}
	for _, field := range machineFields[sec] {
		without := decodeObject(value)
		takeFields(without, []string{field})
		if valid(mustJSON(without)) {
			return field
		}
	}
	return ""
}

// addPatch records one field value in the row for key, keeping any field
// already there. A row writes whole, so a set and a clear landing on the same
// key meet before the write rather than overwrite.
func addPatch(patches map[string]json.RawMessage, key, field string, value json.RawMessage) map[string]json.RawMessage {
	if patches == nil {
		patches = map[string]json.RawMessage{}
	}
	current := decodeObject(patches[key])
	current[field] = value
	patches[key] = mustJSON(current)
	return patches
}

func fieldSet(body json.RawMessage, fields []string) map[string]json.RawMessage {
	return takeFields(decodeObject(body), fields)
}

// dropMachineFields returns value without the fields sec routes local, for
// one arriving item or whole-section body. A non-object value returns as is,
// for validation to refuse.
func dropMachineFields(sec Section, value json.RawMessage) json.RawMessage {
	if value == nil || !stripsMachineFields(sec) {
		return value
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(value, &obj); err != nil || obj == nil {
		return value
	}
	if len(takeFields(obj, machineFields[sec])) == 0 {
		return value
	}
	out, err := json.Marshal(obj)
	if err != nil {
		return value
	}
	return out
}
