package config

import (
	"fmt"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/keys"
)

// A secret and its history line are in two databases, so no transaction holds
// both. The secret is written first: what a crash between them loses is a line of
// history and never the secret itself.

// PutSecret stores value under name, with a revision naming the secret and never
// the value.
func (s *Store) PutSecret(name string, value []byte) error {
	value, err := canonicalSecret(name, value)
	if err != nil {
		return err
	}
	if err := s.storeSecret(name, value); err != nil {
		return err
	}
	return s.recordSecret(name, "set")
}

func (s *Store) storeSecret(name string, value []byte) error {
	return s.db.Private().Tx(func(t *db.Tx) error { return t.SecretPut(name, value, s.now().UTC()) })
}

// SecretDelete removes name's stored value. An unstored name writes nothing.
func (s *Store) SecretDelete(name string) error {
	held := false
	if err := s.db.Private().Tx(func(t *db.Tx) error {
		var err error
		if _, held, err = t.SecretGet(name); err != nil || !held {
			return err
		}
		return t.SecretDelete(name)
	}); err != nil || !held {
		return err
	}
	return s.recordSecret(name, "remove")
}

// recordSecret is the tail of every secret write: one revision naming the secret
// and the operation. Its failure says that the secret itself was written, or a
// person would take the error for a secret that was not.
func (s *Store) recordSecret(name, op string) error {
	err := s.db.Tx(func(t *db.Tx) error {
		before, err := readSnapshot(t)
		if err != nil {
			return err
		}
		return s.record(t, before, []Change{secretChange(name, op)})
	})
	if err != nil {
		return fmt.Errorf("config: %s %s is done, but the config history does not have it: %w", op, name, err)
	}
	return nil
}

// secretChange is a secret's line in the history: its name and never its value,
// because the history is shared and the secret is not.
func secretChange(name, op string) Change { return Change{Path: "secret." + name, Op: op} }

// canonicalSecret validates and re-marshals a client key so a malformed PEM never
// reaches the database and only the current label survives a re-store. Every other
// name passes through untouched.
func canonicalSecret(name string, value []byte) ([]byte, error) {
	if name != SecretClientKey {
		return value, nil
	}
	kp, err := keys.ParsePrivate(value)
	if err != nil {
		return nil, err
	}
	return keys.MarshalPrivate(kp)
}
