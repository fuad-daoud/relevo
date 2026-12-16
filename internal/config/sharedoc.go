package config

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/hlc"
)

// supersededSourcePrefix labels the revision an arriving item lands under when it
// would leave the merged config invalid: the entry was newer and still lost
// because taking it would have broken the config.
const supersededSourcePrefix = "sync-superseded:"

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
	if err := d.store.localLayerReady(); err != nil {
		return nil, err
	}
	if err := d.store.hooksLocalReady(); err != nil {
		return nil, err
	}
	shared, err := d.store.Current()
	if err != nil {
		return nil, err
	}

	items, err := itemsOf(shared, false)
	if err != nil {
		return nil, err
	}
	// The hooks item carries the scripts themselves, read off this machine's
	// disk, so a peer receives the hooks rather than only the names of them.
	hooks, err := d.store.captureHooks()
	if err != nil {
		return nil, err
	}
	if hooks != nil {
		items[string(Hooks)], err = EncodeHookDoc(hooks.doc)
		if err != nil {
			return nil, err
		}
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

// itemsOf is one value per syncable key of a shared document. A section that does
// not split into named items is an error, or with lenient is left out: a body with
// no named items has no keys to stamp.
func itemsOf(shared Doc, lenient bool) (map[string]json.RawMessage, error) {
	out := map[string]json.RawMessage{}
	for _, sec := range Sections {
		body, ok := shared[sec]
		if !ok {
			continue
		}
		items, err := splits(sec, body)
		if err != nil {
			if lenient {
				continue
			}
			return nil, err
		}
		for name, item := range items {
			out[docKeyOf(sec, name)] = item
		}
	}
	return out, nil
}

// ItemWriteStampIn is the stamp recorded when key was last written on this
// machine, which is what an arriving item is weighed against. An item that arrived
// from a peer records none.
func (d *SharedDoc) ItemWriteStampIn(t *db.Tx, key string) (hlc.Stamp, bool, error) {
	text, ok, err := t.ConfigWriteStamp(key)
	if err != nil || !ok {
		return 0, false, err
	}
	stamp, err := hlc.ParseStamp(text)
	return stamp, err == nil, err
}

// applyKeyIn writes one key's value, or removes the key when value is nil. It writes
// only the shared layer and drops the fields naming things on this machine, so an
// arriving item can neither redirect a directory or serve policy nor carry a peer's
// into the shared body. The prospective document is merged with the local layer and
// validated as the reader would see it, so a write the reader would refuse is
// refused here. The caller decides whether a refused item is lost or retried once its
// dependencies land. The second result is a failure of the store or the disk, which
// says nothing about the item.
func (s *Store) applyKeyIn(t *db.Tx, sec Section, name string, value json.RawMessage) (refusal error, hard error) {
	unstamped := *s
	unstamped.unstamped = true
	s = &unstamped
	if err := validateArrivingItem(sec, name, value); err != nil {
		return err, nil
	}
	before, err := readSnapshot(t)
	if err != nil {
		return nil, err
	}
	body, err := setDocKey(before.doc, sec, name, dropMachineFields(sec, value))
	if err != nil {
		return invalidValueOf(err), nil
	}
	if sec == Hooks && name == "" {
		// An arriving hooks item is already root-relative, so nothing is
		// divided out of it; the shared member is checked against this
		// machine's own rules rather than taken on trust.
		if err := s.validateHooksBody(body); err != nil {
			return err, nil
		}
	}

	prospective := copyDoc(before.doc)
	if body == nil {
		delete(prospective, sec)
	} else {
		prospective[sec] = body
	}
	patches, err := readDocPatches(t, prospective)
	if err != nil {
		return nil, err
	}
	merged, err := mergeDoc(prospective, patches)
	if err != nil {
		return invalidValueOf(err), nil
	}
	if err := validateProspective(merged); err != nil {
		return err, nil
	}
	if sec == Hooks && body != nil {
		if err := s.validateHooksBody(body); err != nil {
			return err, nil
		}
	}
	if body == nil {
		return nil, s.deleteRecord(t, before, sec)
	}
	if err := s.writeRecord(t, before, sec, body); err != nil {
		return nil, err
	}
	if sec == Hooks {
		// The scripts land with the argv rows that name them, inside the
		// caller's transaction, so a document and the files it carries are one
		// decision. A file this machine has edited is kept either way.
		hooks, err := ParseHookDoc(body)
		if err != nil {
			return invalidValueOf(err), nil
		}
		hooks.Root = s.root
		if err := s.applyHookFiles(t, hooks); err != nil {
			return refusalOrFailure(err)
		}
	}
	if sec == Agents && body != nil {
		// A native agent's harness files land with the entry that names them,
		// in the caller's transaction, and the agent is queued for a re-render
		// once that transaction has committed: the render reads the config the
		// apply wrote, so running it inside would render the agent as it used
		// to be. A source agent carries no file and is re-rendered from its own
		// text, which is what re-renders without touching native files means.
		//
		// The agents section is a per-item one, so the item is read back out of
		// the body the write stored rather than taken as the body: the entry is
		// what carries the files, and it is one agent's.
		items, err := splits(Agents, body)
		if err != nil {
			return invalidValueOf(err), nil
		}
		if err := s.applyAgentFiles(t, name, items[name]); err != nil {
			return refusalOrFailure(err)
		}
		s.queueAgentRender(name)
	}
	return nil, nil
}

// refusalOrFailure sorts an error of landing an item's files. A path or a size this
// machine will not take is a refusal, and the item can be recorded as lost. A disk
// that failed is not: the same item may land on the next try.
func refusalOrFailure(err error) (refusal error, hard error) {
	for _, refused := range []error{ErrInvalidValue, ErrHookPath, ErrAgentPath} {
		if errors.Is(err, refused) {
			return invalidValueOf(err), nil
		}
	}
	return nil, err
}

// queueAgentRender asks for the re-render an arriving agents item needs. A store with
// no renderer still lands the item and its files; only the render is skipped.
func (s *Store) queueAgentRender(agent string) {
	if s.rerender != nil {
		s.rerender(agent)
	}
}

// validateArrivingItem refuses, before anything is stored, what the check of the
// merged config cannot see: an agents item that capture would reject, which would
// fail every later Items, and a section with fields of this machine that is not an
// object, because laying those fields over it replaces it and hides that it is broken.
// A delete, and every other section, passes.
func validateArrivingItem(sec Section, name string, value json.RawMessage) error {
	if value != nil && stripsMachineFields(sec) && !perItemSections[sec] {
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(value, &obj); err != nil || obj == nil {
			return invalidValueOf(fmt.Errorf("%s: section is not an object", sec))
		}
	}
	if sec != Agents || len(value) == 0 {
		return nil
	}
	body := dropMachineFields(sec, value)
	doc, err := ParseAgentEntryDoc(name, body)
	if err != nil {
		return invalidValueOf(err)
	}
	if err := ValidateAgentEntryDoc(doc); err != nil {
		return invalidValueOf(err)
	}
	return nil
}

// docKeyOf is the doc key of one item, or of a whole section; per-item sections use
// the item key.
func docKeyOf(sec Section, name string) string {
	if perItemSections[sec] {
		return itemKey(sec, name)
	}
	return string(sec)
}

// setDocKey returns the shared body of sec with one key set or removed, or nil when
// the whole section is gone.
func setDocKey(doc Doc, sec Section, name string, value json.RawMessage) (json.RawMessage, error) {
	if !perItemSections[sec] {
		return value, nil
	}
	items := map[string]json.RawMessage{}
	if len(doc[sec]) > 0 {
		var err error
		if items, err = splits(sec, doc[sec]); err != nil {
			return nil, err
		}
	}
	if value == nil {
		delete(items, name)
	} else {
		items[name] = value
	}
	return joins(sec, items)
}

// writeSection stores one shared section body and bumps the config version a
// reader's reload watches. It is the shared write path, so a peer's change takes
// effect as one made here by `relevo config set` does, with no restart.
func (s *Store) writeSection(t *db.Tx, sec Section, body json.RawMessage) error {
	return t.ConfigPut(string(sec), body, s.now().UTC())
}

// deleteSection removes one shared section, bumping the version with it.
func (s *Store) deleteSection(t *db.Tx, sec Section) error {
	return t.ConfigDelete(string(sec))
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

// recordSuperseded leaves the config as it is and records why an arriving item did
// not land. The revision points at the unchanged document, so rolling back to it
// is a no-op.
func (s *Store) recordSuperseded(t *db.Tx, before snapshot, key string, value json.RawMessage, label string, cause error) error {
	changes, err := json.Marshal([]Change{{Path: key, Op: "add", After: compactCopy(value)}})
	if err != nil {
		return err
	}
	snapshot, err := EncodeDoc(before.doc)
	if err != nil {
		return err
	}
	_, err = t.RevisionInsert(db.RevisionRow{
		At:       s.now(),
		Source:   supersededSourcePrefix + label,
		Message:  cause.Error(),
		Version:  before.version,
		Changes:  changes,
		Snapshot: snapshot,
	})
	return err
}
