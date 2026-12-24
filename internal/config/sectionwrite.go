package config

import (
	"encoding/json"
	"fmt"
	"sort"

	"github.com/fuad-daoud/relevo/internal/db"
)

// Put stores body as sec in one transaction; a refused body writes nothing. A
// write the next Load would refuse is refused here.
//
// Machine fields leave the body for local overrides before anything is
// stored, and validation reads the merged document: a body omitting an
// account's config dir is valid because the local row still supplies it.
func (s *Store) Put(sec Section, body []byte) ([]string, error) {
	if sec == Candidates {
		filled, _, err := fillCandidateNames(body)
		if err != nil {
			return nil, invalidValueOf(err)
		}
		body = filled
	}

	var warnings []string
	if err := s.db.Tx(func(t *db.Tx) error {
		before, err := readSnapshot(t)
		if err != nil {
			return err
		}
		left := passedOver(t, before.doc)
		prospective, err := s.sharedHalf(t, before.doc, Doc{sec: body})
		if err != nil {
			return err
		}
		merged, err := mergedDoc(t, prospective)
		if err != nil {
			return invalidValueOf(err)
		}
		merged = judged(merged, left)
		if err := validateProspective(merged); err != nil {
			return err
		}
		if _, stays := prospective[sec]; !stays && known(sec) {
			return nil
		}
		warnings, err = Validate(sec, merged[sec])
		if err != nil {
			return invalidValueOf(err)
		}
		return s.writeRecord(t, before, sec, prospective[sec])
	}); err != nil {
		return nil, err
	}
	s.captureAfterWrite(sec)
	return warnings, nil
}

// Delete removes sec's stored body, if any, in one transaction. The version
// still bumps when sec was absent: it is a change counter, not a section
// count. A removal the next Load would refuse is refused here.
//
// The local layer stays, so removing a section never takes this machine's
// directories with it.
func (s *Store) Delete(sec Section) error {
	if err := s.db.Tx(func(t *db.Tx) error {
		before, err := readSnapshot(t)
		if err != nil {
			return err
		}
		left := passedOver(t, before.doc)
		merged, err := mergedDoc(t, docWithout(before.doc, sec))
		if err != nil {
			return err
		}
		merged = judged(merged, left)
		if err := validateProspective(merged); err != nil {
			return err
		}
		return s.deleteRecord(t, before, sec)
	}); err != nil {
		return err
	}
	s.captureAfterWrite(sec)
	return nil
}

// PutDoc stores every section in doc in one transaction, validating every
// body first; an unknown section or the first invalid body aborts with
// nothing written, and a retired section is skipped. Sections absent from doc
// are untouched. A write the next Load would refuse is refused here. Machine
// fields of every named section split out as Put splits them.
func (s *Store) PutDoc(doc map[Section]json.RawMessage) ([]string, error) {
	if err := checkDocSections(doc); err != nil {
		return nil, invalidValueOf(err)
	}

	if body, ok := doc[Candidates]; ok {
		filled, _, err := fillCandidateNames(body)
		if err != nil {
			return nil, invalidValueOf(err)
		}
		doc[Candidates] = filled
	}

	var warnings []string
	if err := s.db.Tx(func(t *db.Tx) error {
		before, err := readSnapshot(t)
		if err != nil {
			return err
		}
		left := passedOver(t, before.doc)
		prospective, err := s.sharedHalf(t, before.doc, doc)
		if err != nil {
			return err
		}
		written := Doc{}
		for sec := range doc {
			if body, stays := prospective[sec]; stays && known(sec) {
				written[sec] = body
			}
		}
		merged, err := mergedDoc(t, prospective)
		if err != nil {
			return err
		}
		merged = judged(merged, left)
		if err := validateProspective(merged); err != nil {
			return err
		}
		warnings, err = docWarnings(written, merged)
		if err != nil {
			return err
		}
		for _, sec := range Sections {
			if body, named := written[sec]; named {
				if err := s.writeSection(t, sec, body); err != nil {
					return err
				}
			}
		}
		return s.record(t, before, nil)
	}); err != nil {
		return nil, err
	}
	return warnings, nil
}

// docWarnings returns the warnings of every section written, read off the
// merged bodies rather than the shared halves: the warned document is the one
// a reader gets.
func docWarnings(written, merged Doc) ([]string, error) {
	var warnings []string
	for _, sec := range Sections {
		if _, named := written[sec]; !named {
			continue
		}
		w, err := Validate(sec, merged[sec])
		if err != nil {
			return nil, err
		}
		warnings = append(warnings, w...)
	}
	return warnings, nil
}

func checkDocSections(doc map[Section]json.RawMessage) error {
	var unknown []string
	for sec := range doc {
		if !known(sec) && !Retired(sec) {
			unknown = append(unknown, string(sec))
		}
	}
	if len(unknown) == 0 {
		return nil
	}
	sort.Strings(unknown)
	return fmt.Errorf("unknown config section %q", unknown[0])
}

func known(sec Section) bool {
	for _, s := range Sections {
		if s == sec {
			return true
		}
	}
	return false
}
