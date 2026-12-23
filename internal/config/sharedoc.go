package config

import (
	"encoding/json"

	"github.com/fuad-daoud/relevo/internal/db"
)

// SharedDoc is the part of the config another machine may hold. One key is one
// candidate, agent, actor, account, server or repository, or one whole-section
// body for the sections with no items.
type SharedDoc struct {
	store *Store
}

// Doc returns the shared document of this store.
func (s *Store) Doc() *SharedDoc { return &SharedDoc{store: s} }

// Items returns the shared document as one value per syncable key. It reads the
// shared layer and never the local one, which holds the fields that must not leave
// this machine: merging it here would put this machine's directories into every
// item.
func (d *SharedDoc) Items() (map[string]json.RawMessage, error) {
	shared, err := d.store.Current()
	if err != nil {
		return nil, err
	}

	items, err := itemsOf(shared)
	if err != nil {
		return nil, err
	}
	// An agents item carries the harness files of its native kinds, read off
	// this machine's homes, so a peer receives the agent and not only the name
	// of one.
	captured, err := d.store.captureAgents()
	if err != nil {
		return nil, err
	}
	if captured != nil {
		for name, item := range captured.items {
			items[itemKey(Agents, name)] = item
		}
	}
	return items, nil
}

// itemsOf is one value per syncable key of a shared document.
func itemsOf(shared Doc) (map[string]json.RawMessage, error) {
	out := map[string]json.RawMessage{}
	for _, sec := range Sections {
		body, ok := shared[sec]
		if !ok {
			continue
		}
		items, err := splits(sec, body)
		if err != nil {
			return nil, err
		}
		for _, it := range items {
			out[docKeyOf(sec, it.name)] = it.value
		}
	}
	return out, nil
}

// docKeyOf is the doc key of one item, or of a whole section; per-item sections use
// the item key.
func docKeyOf(sec Section, name string) string {
	if perItemSections[sec] {
		return itemKey(sec, name)
	}
	return string(sec)
}

// writeSection stores one shared section body and bumps the config version a
// reader's reload watches. It is the only way a section reaches its rows, so a
// peer's change takes effect as one made here by `relevo config set` does, with no
// restart.
func (s *Store) writeSection(t *db.Tx, sec Section, body json.RawMessage) error {
	items, err := splits(sec, body)
	if err != nil {
		return invalidValueOf(err)
	}
	return s.storeItems(t, sec, items, true)
}

// deleteSection removes one shared section, bumping the version with it.
func (s *Store) deleteSection(t *db.Tx, sec Section) error {
	return s.storeItems(t, sec, nil, false)
}

// writeRecord stores a section and records the change in one transaction for callers
// that change exactly one section.
func (s *Store) writeRecord(t *db.Tx, before snapshot, sec Section, body json.RawMessage) error {
	if err := s.writeSection(t, sec, body); err != nil {
		return err
	}
	return s.record(t, before, nil)
}

// deleteRecord removes a section and records the removal.
func (s *Store) deleteRecord(t *db.Tx, before snapshot, sec Section) error {
	if err := s.deleteSection(t, sec); err != nil {
		return err
	}
	return s.record(t, before, nil)
}

// mergedDoc is the shared document with every section's local overrides laid over
// it, the only view of the config a caller ever sees. The read runs in one
// transaction so the shared rows and overrides read back are the same snapshot.
func (s *Store) mergedDoc() (Doc, error) {
	var out Doc
	err := s.db.ReadTx(func(t *db.ReadTx) error {
		shared, err := readDoc(t)
		if err != nil {
			return err
		}
		out, err = mergedDoc(t, shared)
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
