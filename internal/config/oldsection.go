package config

import (
	"encoding/json"
	"fmt"
)

// StoredItem is one row of the settings: its key, its value, and its place among the
// items of a section that is a list, 0 in every other.
type StoredItem struct {
	Key      string
	Value    json.RawMessage
	Position int64
}

// StoredSection is a section as its rows hold it.
type StoredSection struct {
	Items []StoredItem
	// Local are the fields that name things on this machine, by the key of the item
	// they were in.
	Local map[string]json.RawMessage
	// Empty says the section is there and holds nothing, which no row can say.
	Empty bool
}

// EmptySectionsKey and ItemSeparator are what a writer of these rows needs that does
// not go through a Store.
const (
	EmptySectionsKey = emptySectionsKey
	ItemSeparator    = keySeparator
)

// FromOldSection takes a section that v0.27.3 kept as one document apart into its
// rows. A candidate without a name gets the one that version would have derived for
// it. A section this build does not know stays whole.
func FromOldSection(sec Section, body json.RawMessage) (StoredSection, error) {
	if sec == Candidates {
		filled, _, err := fillCandidateNames(body)
		if err != nil {
			return StoredSection{}, fmt.Errorf("%s: %w", sec, err)
		}
		body = filled
	}
	shared, local, err := splitMachineFields(sec, body)
	if err != nil {
		return StoredSection{}, err
	}
	items, err := splits(sec, shared)
	if err != nil {
		return StoredSection{}, err
	}
	out := StoredSection{Local: local, Empty: perItemSections[sec] && len(items) == 0}
	for i, it := range items {
		item := StoredItem{Key: docKeyOf(sec, it.name), Value: it.value}
		if namedArraySection(sec) {
			item.Position = int64(i + 1)
		}
		out.Items = append(out.Items, item)
	}
	return out, nil
}

// HasSection reports whether key is one this build reads as a setting.
func HasSection(key string) bool {
	_, _, ok := rowKey(key)
	return ok
}
