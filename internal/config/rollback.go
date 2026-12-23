package config

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/fuad-daoud/relevo/internal/db"
)

// rollbackTarget is a revision's document in the form it would be stored in: its
// candidates named, and the fields that name things on this machine taken out. A
// revision written before those fields had a place of their own still holds them.
func (s *Store) rollbackTarget(rev int64) (target Doc, taken docPatches, err error) {
	row, err := s.Revision(rev)
	if err != nil {
		return nil, nil, err
	}
	if target, err = decodeSnapshot(row.Snapshot); err != nil {
		return nil, nil, err
	}
	taken = docPatches{}
	for _, sec := range Sections {
		body, ok := target[sec]
		if !ok {
			continue
		}
		if sec == Candidates {
			if body, _, err = fillCandidateNames(body); err != nil {
				return nil, nil, fmt.Errorf("rollback to #%d: %w", rev, err)
			}
		}
		if target[sec], taken[sec], err = splitMachineFields(sec, body); err != nil {
			return nil, nil, fmt.Errorf("rollback to #%d: %w", rev, err)
		}
	}
	return target, taken, nil
}

// RollbackPlan returns the changes rolling back to rev would make, or
// ErrNoChange when there are none, so the CLI answers without a transaction.
func (s *Store) RollbackPlan(rev int64) ([]Change, error) {
	target, _, err := s.rollbackTarget(rev)
	if err != nil {
		return nil, err
	}
	current, err := s.Current()
	if err != nil {
		return nil, err
	}
	changes := DiffDocs(current, target)
	if len(changes) == 0 {
		return nil, ErrNoChange
	}
	return changes, nil
}

// Rollback makes the stored config equal to rev's snapshot as one new
// revision sourced "rollback" with message "rollback to #<rev>", plus
// s.message when set. A snapshot that no longer validates writes nothing,
// and an already-matching config returns ErrNoChange.
func (s *Store) Rollback(rev int64) (db.RevisionRow, error) {
	target, taken, err := s.rollbackTarget(rev)
	if err != nil {
		return db.RevisionRow{}, err
	}

	message := fmt.Sprintf("rollback to #%d", rev)
	if s.message != "" {
		message += "; " + s.message
	}
	s = s.As("rollback", message)

	if err := s.db.Tx(func(t *db.Tx) error {
		before, err := readSnapshot(t)
		if err != nil {
			return err
		}
		if len(DiffDocs(before.doc, target)) == 0 {
			return ErrNoChange
		}
		left := passedOver(t, before.doc)
		if err := s.keepMachineFields(t, before.doc, target, taken); err != nil {
			return err
		}
		if err := validateTarget(t, target, left); err != nil {
			return fmt.Errorf("rollback to #%d: %w", rev, err)
		}
		return s.applySnapshot(t, before, target)
	}); err != nil {
		return db.RevisionRow{}, err
	}

	rows, err := s.db.Revisions(1)
	if err != nil {
		return db.RevisionRow{}, err
	}
	if len(rows) == 0 {
		return db.RevisionRow{}, errors.New("rollback recorded no revision")
	}
	return rows[0], nil
}

// keepMachineFields gives the local layer the fields an old snapshot still held,
// where this machine says nothing of its own about them, and takes out of it what
// would refuse an account the rollback brings back.
func (s *Store) keepMachineFields(t *db.Tx, before, target Doc, taken docPatches) error {
	for _, sec := range Sections {
		overrides, err := readLocalPatches(t, sec)
		if err != nil {
			return err
		}
		missing := map[string]json.RawMessage{}
		for key, patch := range taken[sec] {
			fields, own := decodeObject(patch), decodeObject(overrides[key])
			for field := range own {
				delete(fields, field)
			}
			if len(fields) > 0 {
				missing[key] = mustJSON(fields)
			}
		}
		stale := staleFields(sec, before[sec], target[sec], overlaid(overrides, missing))
		if err := s.writeMachineFields(t, overrides, overlaid(missing, stale)); err != nil {
			return err
		}
	}
	return nil
}

// validateTarget checks every section of target under this machine's overrides,
// because that is the document a reader gets: an account is not complete without
// the directory only this machine knows. One that never had a directory here is in the
// snapshot all the same, and comes back as unused as it was.
func validateTarget(t *db.Tx, target Doc, left []leftOut) error {
	merged, err := mergedDoc(t, target)
	if err != nil {
		return err
	}
	merged, _ = withoutLoginless(judged(merged, left))
	for _, sec := range Sections {
		body, ok := merged[sec]
		if !ok {
			continue
		}
		if _, err := Validate(sec, body); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) applySnapshot(t *db.Tx, before snapshot, target Doc) error {
	for _, sec := range Sections {
		body, wanted := target[sec]
		current, present := before.doc[sec]
		var err error
		switch {
		case wanted && (!present || !sameValue(current, body)):
			err = s.writeSection(t, sec, body)
		case !wanted && present:
			err = s.deleteSection(t, sec)
		}
		if err != nil {
			return err
		}
	}
	return s.record(t, before, nil)
}

func decodeSnapshot(raw []byte) (Doc, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("revision snapshot: %w", err)
	}
	doc := Doc{}
	for name, body := range m {
		doc[Section(name)] = body
	}
	return doc, nil
}
