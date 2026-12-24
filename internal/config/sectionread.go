package config

import (
	"encoding/json"

	"github.com/fuad-daoud/relevo/internal/db"
)

// The section and secret read surface: what the stored rows say, one body or
// one secret at a time; the write surface is in sectionwrite.go.

// docReader reads the stored rows inside one snapshot: a write transaction's own,
// or a read transaction's, which waits for no writer.
type docReader interface {
	metaReader
	Settings(includeRemoved bool) ([]db.Setting, error)
	SettingLocalGet(key string) ([]byte, bool, error)
	SettingLocalKeys(prefix string) ([]string, error)
}

// storedBody is the shared body of one section. A section this build has retired
// is read too, from the one row it was stored as, so that doctor can name it.
func storedBody(t docReader, sec Section) (json.RawMessage, bool, error) {
	if known(sec) {
		doc, err := readDoc(t)
		body, ok := doc[sec]
		return body, ok, err
	}
	rows, err := t.Settings(false)
	if err != nil {
		return nil, false, err
	}
	for _, row := range rows {
		if row.Key == string(sec) {
			return row.Value, true, nil
		}
	}
	return nil, false, nil
}

// Body returns the stored body of one section, with this machine's overrides
// laid over it; ok is false when the section is absent. The merged body is
// what `config get`, `config export` and the bare `config` read, so a caller
// never needs to know a machine field lives in the local layer to see it.
func (s *Store) Body(sec Section) ([]byte, bool, error) {
	var (
		out     []byte
		present bool
	)
	err := s.db.ReadTx(func(t *db.ReadTx) error {
		body, ok, err := storedBody(t, sec)
		if err != nil || !ok {
			return err
		}
		merged, err := mergedBody(t, sec, body)
		if err != nil {
			return err
		}
		out, present = merged, true
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	return out, present, nil
}

func (s *Store) Has(sec Section) (bool, error) {
	_, ok, err := s.Body(sec)
	return ok, err
}

func (s *Store) Secret(name string) ([]byte, bool, error) {
	return s.db.SecretGet(name)
}

func (s *Store) Version() (int64, error) { return s.db.ConfigVersion() }

// loadSecrets fills the client key Load reports. An absent one leaves the field
// at its zero value, which is how a machine with no client key reads.
func (s *Store) loadSecrets(L *Loaded) error {
	key, ok, err := s.db.SecretGet(SecretClientKey)
	if err != nil {
		return err
	}
	if ok {
		L.ClientKey = key
	}
	return nil
}

func (s *Store) SecretNames() ([]string, error) { return s.db.SecretNames() }
