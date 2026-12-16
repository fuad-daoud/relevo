package config

import (
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/keys"
)

// PutSecret stores value under name, with a revision naming the secret and never
// the value.
func (s *Store) PutSecret(name string, value []byte) error {
	value, err := canonicalSecret(name, value)
	if err != nil {
		return err
	}
	return s.db.Tx(func(t *db.Tx) error {
		if err := t.SecretPut(name, value, s.now().UTC()); err != nil {
			return err
		}
		return s.recordSecret(t, name, "set")
	})
}

// SecretDelete removes name's stored value. An unstored name writes nothing.
func (s *Store) SecretDelete(name string) error {
	return s.db.Tx(func(t *db.Tx) error {
		if _, held, err := t.SecretGet(name); err != nil || !held {
			return err
		}
		if err := t.SecretDelete(name); err != nil {
			return err
		}
		return s.recordSecret(t, name, "remove")
	})
}

// recordSecret is the tail of every secret write: one revision naming the secret
// and the operation, in the write's own transaction.
func (s *Store) recordSecret(t *db.Tx, name, op string) error {
	before, err := readSnapshot(t)
	if err != nil {
		return err
	}
	return s.record(t, before, []Change{{Path: "secret." + name, Op: op}})
}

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
