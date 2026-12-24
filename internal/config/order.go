package config

import (
	"encoding/json"
	"slices"
	"strings"

	"github.com/fuad-daoud/relevo/internal/db"
)

// The order of a section that is a list is a setting of its own, the names of its items.
// A row of the settings has a place too, which is what this machine reads the list by,
// but a place cannot travel: moving one item would be an edit of every other, and an
// older edit of one of those would be lost to it.

// orderPrefix starts the key of an order. It is no section, so no read of the sections
// sees these rows.
const orderPrefix = "order" + keySeparator

func orderKey(sec Section) string { return orderPrefix + string(sec) }

// arranged puts names in order: the ones it has where it has them, then the rest by
// name. Every machine arranges a list this way, so an item that an order does not know yet
// is at the same place on all of them.
func arranged(order, names []string) []string {
	out := make([]string, 0, len(names))
	for _, name := range order {
		if slices.Contains(names, name) && !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	rest := slices.DeleteFunc(slices.Clone(names), func(name string) bool { return slices.Contains(out, name) })
	slices.SortFunc(rest, strings.Compare)
	return append(out, rest...)
}

// orderOf returns the order of a list that was written, nil where none was. The list is
// then arranged by name, as the other machines have it, and where its items happen to stand
// here does not matter: nobody told them of that.
func orderOf(sec Section, rows map[string]db.Setting) ([]string, error) {
	row, ok := rows[orderKey(sec)]
	if !ok || row.Removed {
		return nil, nil
	}
	var names []string
	if err := json.Unmarshal(row.Value, &names); err != nil {
		return nil, err
	}
	return names, nil
}

// standing returns the names of the items of sec by their place.
func standing(sec Section, rows map[string]db.Setting) []string {
	var live []db.Setting
	for _, row := range rows {
		if of, _, ok := rowKey(row.Key); ok && of == sec && !row.Removed {
			live = append(live, row)
		}
	}
	slices.SortFunc(live, func(a, b db.Setting) int { return int(a.Position - b.Position) })
	names := make([]string, len(live))
	for i, row := range live {
		_, names[i], _ = rowKey(row.Key)
	}
	return names
}

// keepOrder writes the order of sec where its items stand in another one than every
// machine would derive from held, the order that was written.
func (s *Store) keepOrder(t *db.Tx, sec Section, held []string) error {
	rows, err := settingsByKey(t)
	if err != nil {
		return err
	}
	names := standing(sec, rows)
	if slices.Equal(names, arranged(held, names)) {
		return nil
	}
	row := rows[orderKey(sec)]
	row.Key, row.Value, row.Removed = orderKey(sec), mustJSON(names), false
	if err := s.edited(t, &row); err != nil {
		return err
	}
	return t.SettingPut(row)
}

// NoteOrders writes the order of every list whose items have places and no order, for a
// store that was not filled through this package. Nobody edited it, so it has no stamp.
// It must run before the list of changes is opened, or other machines never learn the
// order.
func (s *Store) NoteOrders() error {
	seed := s.As("migration", "")
	return s.db.Tx(func(t *db.Tx) error {
		rows, err := settingsByKey(t)
		if err != nil {
			return err
		}
		for _, sec := range []Section{Candidates, Accounts} {
			if _, ok := rows[orderKey(sec)]; ok {
				continue
			}
			if err := seed.keepOrder(t, sec, nil); err != nil {
				return err
			}
		}
		return nil
	})
}

// settingsByKey is every stored row, the removed ones too.
func settingsByKey(t *db.Tx) (map[string]db.Setting, error) {
	rows, err := t.Settings(true)
	if err != nil {
		return nil, err
	}
	out := make(map[string]db.Setting, len(rows))
	for _, row := range rows {
		out[row.Key] = row
	}
	return out, nil
}
