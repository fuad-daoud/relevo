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
	if name == SecretClientKey {
		key, err := keys.ParsePrivate(value)
		if err != nil {
			return err
		}
		return s.PutClientKey(key, nil)
	}
	if err := s.db.Private().Tx(func(t *db.Tx) error { return t.SecretPut(name, value, s.now().UTC()) }); err != nil {
		return err
	}
	return s.recordSecret(name, "set")
}

// PutClientKey stores the key this machine is known by, where it may still have another one:
// see db.DB.ClientKeyPut. also runs in the transaction that stores it.
func (s *Store) PutClientKey(key keys.Keypair, also func(*db.Tx) error) error {
	if err := s.db.ClientKeyPut(s.now().UTC(), key, also); err != nil {
		return err
	}
	return s.recordSecret(SecretClientKey, "set")
}

// SecretDelete removes name's stored value. An unstored name writes nothing. This machine is
// never without a client key, so a new one takes the place of that.
func (s *Store) SecretDelete(name string) error {
	_, held, err := s.db.SecretGet(name)
	if err != nil || !held {
		return err
	}
	if name == SecretClientKey {
		made, err := keys.Generate()
		if err != nil {
			return err
		}
		err = s.db.ClientKeyPut(s.now().UTC(), made, nil)
		if err != nil {
			return err
		}
	} else if err := s.db.Private().Tx(func(t *db.Tx) error { return t.SecretDelete(name) }); err != nil {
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
