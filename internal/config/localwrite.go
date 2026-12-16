package config

import (
	"encoding/json"
	"fmt"

	"github.com/fuad-daoud/relevo/internal/db"
)

// PutLocal stores doc as this machine's overrides rather than shared
// sections, so nothing in it reaches another machine.
//
// Patches are diffs against the shared layer, so a peer's change to a
// neighbouring key still reaches this machine and only the named field stays
// held here.
func (s *Store) PutLocal(doc Doc) error {
	return s.db.Tx(func(t *db.Tx) error {
		for _, sec := range Sections {
			next, ok := doc[sec]
			if !ok {
				continue
			}
			patches, err := localPatchesFor(t, sec, next)
			if err != nil {
				return invalidValueOf(err)
			}
			if err := writeLocalPatches(t, patches, s.now().UTC()); err != nil {
				return err
			}
		}
		return validateLocalProspective(t, doc)
	})
}

// localPatchesFor returns the overrides turning sec's merged value into next,
// one row per doc key. The local layer never adds or removes a section or an
// item, so such a write is refused as a shared write the caller makes without
// --local.
func localPatchesFor(t *db.Tx, sec Section, next json.RawMessage) (map[string]json.RawMessage, error) {
	shared, ok, err := t.ConfigGet(string(sec))
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("%s: the shared config has no such section, and adding one is a shared write", sec)
	}
	if string(compactJSON(next)) == "null" {
		return nil, fmt.Errorf("%s: a local override cannot remove a shared section", sec)
	}
	current, err := mergedBody(t, sec, shared)
	if err != nil {
		return nil, err
	}

	patches := map[string]json.RawMessage{}
	if perItemSections[sec] {
		heldItems, err := splits(sec, current)
		if err != nil {
			return nil, err
		}
		nextItems, err := splits(sec, next)
		if err != nil {
			return nil, err
		}
		for name := range nextItems {
			if _, held := heldItems[name]; !held {
				return nil, fmt.Errorf("%s: the shared config has no such item, and adding one is a shared write", itemKey(sec, name))
			}
		}
		for name := range heldItems {
			if _, kept := nextItems[name]; !kept {
				return nil, fmt.Errorf("%s: a local override cannot remove a shared item", itemKey(sec, name))
			}
			patches, err = diffInto(t, patches, itemKey(sec, name), heldItems[name], nextItems[name])
			if err != nil {
				return nil, err
			}
		}
		return patches, nil
	}
	return diffInto(t, patches, string(sec), current, next)
}

// diffInto records the merge-patch turning base into next under key, laid
// over the row already stored there. The row accumulates because each write
// diffs against the merged value, so replacing it would drop earlier
// overrides. An absent next is a null removal; a next equal to base writes
// nothing.
func diffInto(t *db.Tx, patches map[string]json.RawMessage, key string, base, next json.RawMessage) (map[string]json.RawMessage, error) {
	diff := diffPatch(base, next)
	if string(diff) == "{}" {
		return patches, nil
	}
	held, _, err := t.ConfigLocalGet(key)
	if err != nil {
		return patches, err
	}
	if len(held) == 0 {
		patches[key] = diff
		return patches, nil
	}
	merged, err := mergePatch(held, diff)
	if err != nil {
		return patches, err
	}
	patches[key] = merged
	return patches, nil
}

// diffPatch returns the merge-patch turning base into next: a member next
// lacks is a null, a member it holds recurses, and any other value replaces.
//
// Both sides are one key's value, never a whole array: array sections are
// split into named items first, so an array is never diffed by position.
func diffPatch(base, next json.RawMessage) json.RawMessage {
	out := map[string]json.RawMessage{}

	var nextObj map[string]json.RawMessage
	if err := json.Unmarshal(next, &nextObj); err == nil && nextObj != nil {
		baseObj := decodeObject(base)
		for key := range baseObj {
			if _, ok := nextObj[key]; !ok {
				out[key] = json.RawMessage("null")
			}
		}
		for key, value := range nextObj {
			out[key] = diffPatch(baseObj[key], value)
		}
		return mustJSON(out)
	}

	if string(compactJSON(base)) == string(compactJSON(next)) {
		return json.RawMessage("{}")
	}
	return compactJSON(next)
}

// validateLocalProspective refuses a local write the merged config would
// refuse on shared terms: an override is still config this machine runs.
func validateLocalProspective(t *db.Tx, doc Doc) error {
	shared, err := readDoc(t)
	if err != nil {
		return err
	}
	for sec, body := range doc {
		prospective := copyDoc(shared)
		prospective[sec] = body
		merged, err := mergedDoc(t, prospective)
		if err != nil {
			return invalidValueOf(err)
		}
		if err := validateProspective(merged); err != nil {
			return err
		}
	}
	return nil
}

func decodeObject(raw json.RawMessage) map[string]json.RawMessage {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return map[string]json.RawMessage{}
	}
	return obj
}

func mustJSON(v any) json.RawMessage {
	out, err := json.Marshal(v)
	if err != nil {
		return json.RawMessage("{}")
	}
	return out
}
