package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
)

// ErrNoRevision reports a lookup naming a revision that is not stored.
var ErrNoRevision = errors.New("no such revision")

// ErrNoChange reports a rollback whose target equals the stored config.
var ErrNoChange = errors.New("config already equals that revision")

// seedSources are the labels of writes that are not a person's edit. An import is a
// person's edit and so is not among them: somebody put the file there, with what they want
// the settings to be.
var seedSources = map[string]bool{"init": true, "migration": true}

// As returns a copy of s labelled with source and message; the receiver is
// unchanged, so a runtime's base store stays unlabelled.
func (s *Store) As(source, message string) *Store {
	c := *s
	c.source = source
	c.message = message
	c.seeding = seedSources[source]
	return &c
}

func (s *Store) WithClock(now func() time.Time) *Store {
	c := *s
	c.now = now
	return &c
}

// snapshot is a document with the config version it was read at.
type snapshot struct {
	doc     Doc
	version int64
}

func readSnapshot(t *db.Tx) (snapshot, error) {
	doc, err := readDoc(t)
	if err != nil {
		return snapshot{}, err
	}
	version, err := t.ConfigVersion()
	if err != nil {
		return snapshot{}, err
	}
	return snapshot{doc: doc, version: version}, nil
}

// record appends one revision for a write that changed something; as the
// last statement of every write transaction, it commits with the change or
// not.
func (s *Store) record(t *db.Tx, before snapshot, extra []Change) error {
	after, err := readDoc(t)
	if err != nil {
		return err
	}

	changes := append(DiffDocs(before.doc, after), extra...)
	if len(changes) == 0 {
		return nil
	}

	version, err := t.ConfigVersion()
	if err != nil {
		return err
	}

	// The first revision on a machine that already has config is preceded by a
	// baseline carrying the version before the write, so it can be rolled back.
	if len(before.doc) > 0 {
		exists, err := t.RevisionsExist()
		if err != nil {
			return err
		}
		if !exists {
			snapshot, err := EncodeDoc(before.doc)
			if err != nil {
				return err
			}
			if _, err := t.SettingRevisionAdd(db.RevisionRow{
				At:       s.now(),
				Source:   "baseline",
				Message:  "config before revisions",
				Version:  before.version,
				Changes:  []byte("[]"),
				Snapshot: snapshot,
			}); err != nil {
				return err
			}
		}
	}

	source := s.source
	if source == "" {
		source = "unknown"
	}
	changesJSON, err := json.Marshal(changes)
	if err != nil {
		return err
	}
	snapshot, err := EncodeDoc(after)
	if err != nil {
		return err
	}
	if _, err := t.SettingRevisionAdd(db.RevisionRow{
		At:       s.now(),
		Source:   source,
		Message:  s.message,
		Version:  version,
		Changes:  changesJSON,
		Snapshot: snapshot,
	}); err != nil {
		return err
	}
	return nil
}

// Current is the shared document, without this machine's overrides.
func (s *Store) Current() (Doc, error) {
	var doc Doc
	err := s.db.ReadTx(func(t *db.ReadTx) error {
		var err error
		doc, err = readDoc(t)
		return err
	})
	return doc, err
}

func (s *Store) Log(limit int) ([]db.RevisionRow, error) { return s.db.Revisions(limit) }

// Revision returns one revision with its snapshot, or ErrNoRevision.
func (s *Store) Revision(rev int64) (db.RevisionRow, error) {
	r, ok, err := s.db.Revision(rev)
	if err != nil {
		return db.RevisionRow{}, err
	}
	if !ok {
		return db.RevisionRow{}, fmt.Errorf("%w: #%d", ErrNoRevision, rev)
	}
	return r, nil
}
