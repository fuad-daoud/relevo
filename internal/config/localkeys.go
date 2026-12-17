package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// The one key vocabulary the settings use. The rows of the shared settings, the
// rows of the local layer, the keys an arriving entry names and the
// machine-field patches all write against the same strings here rather than
// derivations that could drift apart.

// perItemSections are stored as one row per item, so two machines, or two
// processes, editing two different accounts each keep their edit instead of
// displacing the other's.
var perItemSections = map[Section]bool{
	Candidates: true,
	Agents:     true,
	Actors:     true,
	Accounts:   true,
	Servers:    true,
	Repos:      true,
}

// keySeparator joins a section name to an item name in a doc key.
const keySeparator = "/"

func itemKey(sec Section, name string) string {
	return string(sec) + keySeparator + name
}

// splitKey divides a doc key into its section and, for a per-item section,
// the item it names. A key this machine has no shape for is refused rather
// than guessed at: applying it would write to a section or item the entry
// never named.
func splitKey(key string) (Section, string, error) {
	sec, name, split := strings.Cut(key, keySeparator)
	section := Section(sec)
	if !known(section) {
		return "", "", fmt.Errorf("config doc key %q names no section", key)
	}
	if !perItemSections[section] {
		if split {
			return "", "", fmt.Errorf("config doc key %q names an item of a whole-section section", key)
		}
		return section, "", nil
	}
	if !split || name == "" || strings.Contains(name, keySeparator) {
		return "", "", fmt.Errorf("config doc key %q names no item of section %s", key, section)
	}
	return section, name, nil
}

// itemName reads the name an item of an array-shaped section carries. The
// section's own validator says whether a name is well formed; this only finds
// it, so an absent name is a refusal and a malformed one is left to
// validation.
func itemName(row map[string]json.RawMessage) (string, error) {
	raw, ok := row["name"]
	if !ok {
		return "", fmt.Errorf("item has no name")
	}
	var name string
	if err := json.Unmarshal(raw, &name); err != nil {
		return "", fmt.Errorf("item name is not text: %w", err)
	}
	return name, nil
}

// item is one named value of a per-item section, or with no name the whole body of
// any other section.
type item struct {
	name  string
	value json.RawMessage
}

// itemList is the items of one section in their order.
type itemList []item

// arranged is the list in the order of names.
func (l itemList) arranged(order []string) itemList {
	names := make([]string, len(l))
	for i, it := range l {
		names[i] = it.name
	}
	out := make(itemList, 0, len(l))
	for _, name := range arranged(order, names) {
		out = append(out, l[l.index(name)])
	}
	return out
}

func (l itemList) index(name string) int {
	return slices.IndexFunc(l, func(it item) bool { return it.name == name })
}

// get returns the value of one item, or nil when the section has none of the name.
func (l itemList) get(name string) json.RawMessage {
	if i := l.index(name); i >= 0 {
		return l[i].value
	}
	return nil
}

// with returns the list with one item set: in its place when it has one, so that an
// edit never moves it, and last when it is new.
func (l itemList) with(name string, value json.RawMessage) itemList {
	if i := l.index(name); i >= 0 {
		out := slices.Clone(l)
		out[i].value = value
		return out
	}
	return append(slices.Clone(l), item{name: name, value: value})
}

func (l itemList) without(name string) itemList {
	return slices.DeleteFunc(slices.Clone(l), func(it item) bool { return it.name == name })
}

// splits takes a section's body apart into its items. Candidates and accounts are
// lists whose order the owner chose, so their items come in it; the items of an
// object have no order and come sorted.
func splits(sec Section, body json.RawMessage) (itemList, error) {
	switch {
	case !perItemSections[sec]:
		return itemList{{value: body}}, nil
	case namedArraySection(sec):
		return splitNamedArray(sec, body)
	default:
		return splitNamedObject(sec, body)
	}
}

func namedArraySection(sec Section) bool { return sec == Candidates || sec == Accounts }

func splitNamedArray(sec Section, body json.RawMessage) (itemList, error) {
	var rows []json.RawMessage
	if err := json.Unmarshal(body, &rows); err != nil {
		return nil, fmt.Errorf("%s: %w", sec, err)
	}
	out := make(itemList, 0, len(rows))
	for _, raw := range rows {
		var row map[string]json.RawMessage
		if err := json.Unmarshal(raw, &row); err != nil {
			return nil, fmt.Errorf("%s: item is not an object: %w", sec, err)
		}
		name, err := itemName(row)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", sec, err)
		}
		if out.index(name) >= 0 {
			// Two items of one name would share a row, and one of them would be lost.
			return nil, fmt.Errorf("%s: two items are named %q", sec, name)
		}
		out = append(out, item{name: name, value: raw})
	}
	return out, nil
}

func splitNamedObject(sec Section, body json.RawMessage) (itemList, error) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(body, &obj); err != nil {
		return nil, fmt.Errorf("%s: %w", sec, err)
	}
	out := make(itemList, 0, len(obj))
	for _, name := range slices.Sorted(maps.Keys(obj)) {
		out = append(out, item{name: name, value: obj[name]})
	}
	return out, nil
}

// joins builds a section's body from its items. The values go in byte for byte:
// what a person wrote is what they read back, and an encoder would escape the &&
// of a command.
func joins(sec Section, items itemList) json.RawMessage {
	if !perItemSections[sec] {
		if len(items) == 0 {
			return nil
		}
		return items[0].value
	}
	first, last := "{", "}"
	if namedArraySection(sec) {
		first, last = "[", "]"
	} else {
		items = slices.Clone(items)
		slices.SortFunc(items, func(a, b item) int { return strings.Compare(a.name, b.name) })
	}
	if len(items) == 0 {
		return json.RawMessage(first + last)
	}
	// The section is laid out as its items are, so a body that was indented comes
	// back indented and a compact one compact.
	open, next, end, colon := "", ",", "", ":"
	if slices.ContainsFunc(items, func(it item) bool { return bytes.ContainsRune(it.value, '\n') }) {
		open, next, end, colon = "\n  ", ",\n  ", "\n", ": "
	}
	var out bytes.Buffer
	out.WriteString(first + open)
	for i, it := range items {
		if i > 0 {
			out.WriteString(next)
		}
		if !namedArraySection(sec) {
			out.Write(mustJSON(it.name))
			out.WriteString(colon)
		}
		out.Write(it.value)
	}
	out.WriteString(end + last + end)
	return out.Bytes()
}

// sameValue reports whether two JSON values say the same, by the rule the history
// draws its lines with: an item the history calls unchanged is never written.
func sameValue(a, b json.RawMessage) bool { return len(diffRaw("", a, b)) == 0 }
