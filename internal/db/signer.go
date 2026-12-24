package db

import (
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/fuad-daoud/relevo/internal/keys"
)

// ClientKey is the secret this machine is known by: to the servers it is enrolled on, and
// to the owner's other machines, which check the entries it signs with it.
const ClientKey = "client.key"

// signer signs this machine's entries. It holds the key in memory, because an entry is
// signed inside a transaction on the shared database and the key is in the other one. It
// hands the key to this package alone, so a handle without the private database can make
// entries and cannot read what makes them.
type signer struct {
	// read returns the stored secret of that name.
	read func(name string) ([]byte, bool, error)

	mu  sync.Mutex
	key keys.Keypair
	err error
}

// newSigner loads the key from the private database, making one when there is none. A key
// that cannot be read does not fail the open: the commands that replace it open the stores
// too.
func newSigner(private *DB) (*signer, error) {
	s := &signer{read: private.SecretGet}
	raw, ok, err := s.read(ClientKey)
	if err != nil {
		return nil, err
	}
	if !ok {
		if raw, err = private.makeClientKey(); err != nil {
			return nil, err
		}
	}
	s.take(raw)
	return s, nil
}

// makeClientKey stores a new key unless another process has done so meanwhile, and
// returns the stored one.
func (d *DB) makeClientKey() (raw []byte, err error) {
	made, err := keys.Generate()
	if err != nil {
		return nil, fmt.Errorf("db: make the machine's key: %w", err)
	}
	fresh, err := keys.MarshalPrivate(made)
	if err != nil {
		return nil, fmt.Errorf("db: make the machine's key: %w", err)
	}
	err = d.Tx(func(t *Tx) error {
		stored, ok, err := t.SecretGet(ClientKey)
		if err != nil || ok {
			raw = stored
			return err
		}
		raw = fresh
		return t.SecretPut(ClientKey, fresh, time.Now())
	})
	return raw, err
}

// errUnusableKey is a stored key that is gone or cannot be read, which is not a store that
// failed: that one may have the right key.
var errUnusableKey = errors.New("this machine has no key to sign with")

// load takes the stored key, whichever there was before.
func (s *signer) load() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	raw, ok, err := s.read(ClientKey)
	if err == nil && ok {
		s.take(raw)
	}
	return err
}

func (s *signer) take(raw []byte) {
	s.key, s.err = keys.ParsePrivate(raw)
	if s.err != nil {
		s.err = fmt.Errorf("db: this machine's key cannot be read; relevo config secret rm %s makes way for a new one: %w: %w", ClientKey, errUnusableKey, s.err)
	}
}

// keyFor returns the key to go on with a list that was signed with publicKey. Another
// process may have replaced the key since this one loaded it, so where the two do not
// match the stored one decides, for every process alike.
func (s *signer) keyFor(publicKey string) (key keys.Keypair, fits bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err == nil && keys.MarshalPublic(s.key.Public, "") == publicKey {
		return s.key, true, nil
	}
	raw, ok, err := s.read(ClientKey)
	if err != nil {
		return keys.Keypair{}, false, err
	}
	if !ok {
		// Making one here would take the turn to write the private database inside that of
		// the shared one, and another process can hold it the other way round.
		return keys.Keypair{}, false, fmt.Errorf("db: this machine's key was removed; the next relevo command makes a new one: %w", errUnusableKey)
	}
	s.take(raw)
	return s.key, s.err == nil && keys.MarshalPublic(s.key.Public, "") == publicKey, s.err
}
