package config

import (
	"bytes"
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
		shared, err := readDoc(t)
		if err != nil {
			return err
		}
		left := passedOver(t, shared)
		written := Doc{}
		for _, sec := range Sections {
			next, ok := doc[sec]
			if !ok {
				continue
			}
			patches, body, err := s.localPatchesFor(t, sec, next)
			if err != nil {
				return invalidValueOf(err)
			}
			if err := writeLocalPatches(t, patches, s.now().UTC()); err != nil {
				return err
			}
			written[sec] = body
		}
		return validateLocalProspective(t, written, left)
	})
}

// localPatchesFor returns the overrides turning sec's merged value into next, one
// row per doc key, and the merged value they lead to: next itself, or next over a
// section somebody changed since the caller read it. The local layer never adds or
// removes a section or an item, so such a write is refused as a shared write the
// caller makes without --local.
func (s *Store) localPatchesFor(t *db.Tx, sec Section, next json.RawMessage) (map[string]json.RawMessage, json.RawMessage, error) {
	shared, ok, err := storedBody(t, sec)
	if err != nil {
		return nil, nil, err
	}
	if !ok {
		return nil, nil, fmt.Errorf("%s: the shared config has no such section, and adding one is a shared write", sec)
	}
	if string(compactJSON(next)) == "null" {
		return nil, nil, fmt.Errorf("%s: a local override cannot remove a shared section", sec)
	}
	current, err := mergedBody(t, sec, shared)
	if err != nil {
		return nil, nil, err
	}
	if next, err = s.rebased(sec, current, next); err != nil {
		return nil, nil, err
	}
	heldItems, err := splits(sec, current)
	if err != nil {
		return nil, nil, err
	}
	nextItems, err := splits(sec, next)
	if err != nil {
		return nil, nil, err
	}
	for _, it := range nextItems {
		if heldItems.index(it.name) < 0 {
			return nil, nil, fmt.Errorf("%s: the shared config has no such item, and adding one is a shared write", docKeyOf(sec, it.name))
		}
	}
	patches := map[string]json.RawMessage{}
	for _, it := range heldItems {
		if nextItems.index(it.name) < 0 {
			return nil, nil, fmt.Errorf("%s: a local override cannot remove a shared item", docKeyOf(sec, it.name))
		}
		if patches, err = diffInto(t, patches, docKeyOf(sec, it.name), it.value, respelled(sec, nextItems.get(it.name))); err != nil {
			return nil, nil, err
		}
	}
	return patches, next, nil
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
	held, _, err := t.SettingLocalGet(key)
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
func validateLocalProspective(t *db.Tx, doc Doc, left []leftOut) error {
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
		if err := validateProspective(judged(merged, left)); err != nil {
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

// mustJSON encodes a decoded value again. It leaves &, < and > as they are: a
// setting is read back by the person who wrote the command in it.
func mustJSON(v any) json.RawMessage {
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return json.RawMessage("{}")
	}
	return bytes.TrimSuffix(out.Bytes(), []byte("\n"))
}
