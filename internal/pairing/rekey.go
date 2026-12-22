package pairing

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"

	"github.com/fuad-daoud/relevo/internal/changes"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/keys"
)

// oldClientKey is the key that was replaced. Servers this machine was enrolled on know it,
// and so does the other machine that has it.
const oldClientKey = "client.key.old"

// enrollKey is the kv row with the servers that do not know this machine's new key yet.
const enrollKey = "machine.enroll"

// Rekey gives this machine a new key because another one has the key shared as well. Everything it
// wrote is signed again, so it refuses once any machine was paired with it, and while a server
// works for the key it has.
//
// The new key is stored beside the old one first. The transaction that signs the list with it
// is the moment it becomes this machine's, and db finds it there from then on. Putting it in
// its place is left to settle, which any later start does as well. Where an earlier try left
// that to this one, the machine has its new key and takes no other: the key that is kept as
// the old one has to stay the one that the servers know.
func (p *Pairing) Rekey(shared ed25519.PublicKey) error {
	if err := p.settle(); err != nil {
		return err
	}
	self, err := p.Self()
	if err != nil {
		return err
	}
	if self.Key.Public.Equal(shared) {
		if err := p.newKey(); err != nil {
			return err
		}
	}
	slog.Warn("another machine has this one's key, so this one has a new one now; `relevo machine list` says what to run on each server")
	return nil
}

func (p *Pairing) newKey() error {
	next, err := p.nextKey()
	if err != nil {
		return err
	}
	if err := p.db.Tx(func(t *db.Tx) error { return changes.Resign(t, next) }); err != nil {
		return err
	}
	return p.settle()
}

// nextKey returns the key that waits, or makes one. It is never deleted unused: another
// process could be signing with it.
func (p *Pairing) nextKey() (key keys.Keypair, err error) {
	made, err := keys.Generate()
	if err != nil {
		return key, err
	}
	fresh, err := keys.MarshalPrivate(made)
	if err != nil {
		return key, err
	}
	err = p.db.Private().Tx(func(t *db.Tx) error {
		stored, ok, err := t.SecretGet(db.NextClientKey)
		if err != nil {
			return err
		}
		if key, err = keys.ParsePrivate(stored); ok && err == nil {
			return nil
		}
		key = made
		return t.SecretPut(db.NextClientKey, fresh, p.now())
	})
	return key, err
}

// settle puts the new key in its place when the list is signed with it already. The config
// store writes it, because that is what makes a running daemon sign its requests to servers
// with the new one. The waiting copy goes last: until then the whole can be done again.
func (p *Pairing) settle() error {
	raw, ok, err := p.db.SecretGet(db.NextClientKey)
	if err != nil || !ok {
		return err
	}
	next, err := keys.ParsePrivate(raw)
	if err != nil {
		return nil // nothing was signed with it, and nextKey makes another
	}
	self, _, err := p.db.KnownMachine(p.db.Machine())
	if err != nil || self.PublicKey != keys.MarshalPublic(next.Public, "") {
		return err
	}
	settings, err := p.config.Load()
	if err != nil {
		return err
	}
	servers, _ := json.Marshal(serverNames(settings.Servers)) // texts always encode
	if err := p.db.Private().Tx(func(t *db.Tx) error {
		old, ok, err := t.SecretGet(db.ClientKey)
		if err != nil || !ok || bytes.Equal(old, raw) {
			return err
		}
		return t.SecretPut(oldClientKey, old, p.now())
	}); err != nil {
		return err
	}
	if err := p.config.As("daemon", "another machine has the same key").PutSecret(db.ClientKey, raw); err != nil {
		return err
	}
	return p.db.Private().Tx(func(t *db.Tx) error {
		return errors.Join(t.KVPut(enrollKey, servers), t.SecretDelete(db.NextClientKey))
	})
}

// oneKey signs everything this machine wrote with the key it has now, where that was replaced
// before the first pairing: another machine is told one key and checks every entry with it.
// After a pairing nothing is signed again. It returns this machine with the key it has then.
func (p *Pairing) oneKey() (Self, error) {
	if err := p.settle(); err != nil {
		return Self{}, err
	}
	self, err := p.Self()
	if err != nil {
		return Self{}, err
	}
	now := keys.MarshalPublic(self.Key.Public, "")
	heads, err := changes.Heads(p.db)
	if err != nil {
		return Self{}, err
	}
	if !slices.ContainsFunc(heads, func(h changes.Head) bool { return h.Machine == self.ID && h.PublicKey != now }) {
		return self, nil
	}
	err = p.db.Tx(func(t *db.Tx) error { return changes.Resign(t, self.Key) })
	if err != nil && !errors.Is(err, db.ErrPairedBefore) {
		return Self{}, fmt.Errorf("sign what this machine wrote with its new key: %w", err)
	}
	return self, nil
}

// ToEnroll returns the servers that were in the settings when this machine got a new key and
// were not seen to know it since, with the line that enrolls it there.
func (p *Pairing) ToEnroll() (servers []string, line string, err error) {
	servers, err = p.toEnroll(p.db)
	if err != nil || len(servers) == 0 {
		return nil, "", err
	}
	self, err := p.Self()
	if err != nil {
		return nil, "", err
	}
	return servers, keys.MarshalPublic(self.Key.Public, self.Name), nil
}

func (p *Pairing) toEnroll(kv interface {
	KVGet(key string) ([]byte, bool, error)
}) (servers []string, err error) {
	raw, ok, err := kv.KVGet(enrollKey)
	if err != nil || !ok {
		return nil, err
	}
	if err := json.Unmarshal(raw, &servers); err != nil {
		return nil, fmt.Errorf("servers to enroll on: %w", err)
	}
	return servers, nil
}

// Enrolled notes servers that answered this machine under the key it has.
func (p *Pairing) Enrolled(on []string) error {
	waiting, err := p.toEnroll(p.db)
	if err != nil || !slices.ContainsFunc(waiting, func(s string) bool { return slices.Contains(on, s) }) {
		return err
	}
	return p.db.Private().Tx(func(t *db.Tx) error {
		waiting, err := p.toEnroll(t)
		if err != nil {
			return err
		}
		left, _ := json.Marshal(slices.DeleteFunc(waiting, func(s string) bool { return slices.Contains(on, s) })) // texts always encode
		return t.KVPut(enrollKey, left)
	})
}
