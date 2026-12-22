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

// NextClientKey is the key that takes the place of ClientKey. It is stored before the list
// is signed with it (see Tx.ListResign) and becomes ClientKey after, since the two are in
// different databases. Whichever of them the list was signed with is this machine's key.
const NextClientKey = "client.key.next"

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

func (s *signer) take(raw []byte) {
	s.key, s.err = keys.ParsePrivate(raw)
	if s.err != nil {
		s.err = fmt.Errorf("db: this machine's key cannot be read; relevo config secret rm %s makes way for a new one: %w", ClientKey, s.err)
	}
}

// keyFor returns the key to go on with a list that was signed with publicKey. Another
// process may have replaced the key since this one loaded it, so where the two do not
// match the stored one decides, for every process alike.
func (s *signer) keyFor(publicKey string) (keys.Keypair, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err == nil && keys.MarshalPublic(s.key.Public, "") == publicKey {
		return s.key, nil
	}
	if next, ok, err := s.next(publicKey); err != nil || ok {
		return next, err
	}
	raw, ok, err := s.read(ClientKey)
	if err != nil {
		return keys.Keypair{}, err
	}
	if !ok {
		// Making one here would take the turn to write the private database inside that of
		// the shared one, and another process can hold it the other way round.
		return keys.Keypair{}, errors.New("db: this machine's key was removed; the next relevo command makes a new one")
	}
	s.take(raw)
	return s.key, s.err
}

// next is the key that waits to take the place of the stored one, ok only where the list was
// signed with it already: a process that stopped in between left it like that.
func (s *signer) next(publicKey string) (key keys.Keypair, ok bool, err error) {
	if publicKey == "" {
		return key, false, nil
	}
	raw, ok, err := s.read(NextClientKey)
	if err != nil || !ok {
		return key, false, err
	}
	key, err = keys.ParsePrivate(raw)
	if err != nil || keys.MarshalPublic(key.Public, "") != publicKey {
		return keys.Keypair{}, false, nil // one that is of no use, and is replaced by the next that is made
	}
	return key, true, nil
}
