package pairing

import (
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

// Rekey gives this machine a new key because another one has the key shared as well. It refuses
// once any machine was paired with it, and while a server works for the key it has. Where an
// earlier try stored one already, this takes no other: the key that is kept as the old one has to
// stay the one that the servers know.
func (p *Pairing) Rekey(shared ed25519.PublicKey) error {
	self, err := p.Self()
	if err != nil {
		return err
	}
	if self.Key.Public.Equal(shared) {
		if err := p.newKey(self.Key); err != nil {
			return err
		}
	}
	slog.Warn("another machine has this one's key, so this one has a new one now; `relevo machine list` says what to run on each server")
	return nil
}

// newKey goes through the config store, because that is what makes a running daemon sign its
// requests to servers with the new one.
func (p *Pairing) newKey(was keys.Keypair) error {
	if err := p.db.FreeOfServers(); err != nil {
		return err
	}
	settings, err := p.config.Load()
	if err != nil {
		return err
	}
	servers, _ := json.Marshal(serverNames(settings.Servers)) // texts always encode
	old, err := keys.MarshalPrivate(was)
	if err != nil {
		return err
	}
	made, err := keys.Generate()
	if err != nil {
		return err
	}
	return p.config.As("daemon", "another machine has the same key").PutClientKey(made, func(t *db.Tx) error {
		return errors.Join(t.SecretPut(oldClientKey, old, p.now()), t.KVPut(enrollKey, servers))
	})
}

// ready makes this machine's list, or signs it with the key it has now where a process stored
// that and ended before it did: another machine is told one key and checks every entry with it.
// It fails where the key is lost, as there is nothing then that another machine would take.
func (p *Pairing) ready() error {
	_, err := changes.Open(p.db, p.now())
	return err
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
