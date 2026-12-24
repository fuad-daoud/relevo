package pairing

import (
	"crypto/ed25519"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/fuad-daoud/relevo/internal/changes"
	"github.com/fuad-daoud/relevo/internal/config"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/installation"
	"github.com/fuad-daoud/relevo/internal/keys"
)

// Pairing keeps in the stores which machines this one trusts. It is the InviterStore and
// the JoinerStore of a real machine.
//
// What proves a machine is in the private database: the invite, and which machines were
// paired with this one. Their names and keys are in the shared one, where the machines that
// follow this one read them. No transaction covers both, so each function here says what a
// process that stops in between leaves.
type Pairing struct {
	db     *db.DB
	root   string
	config *config.Store
	now    func() time.Time
	net    network
	// every is how soon the listener follows what is stored.
	every time.Duration
	// Exchange is what the paired machines give each other. Without one they are paired and no
	// more.
	Exchange Exchange
	// History answers a paired machine what is below remote.HistoryPath, nil for nothing.
	History http.Handler
}

// New takes the state root that d is the database of.
func New(d *db.DB, root string, c *config.Store) *Pairing {
	return &Pairing{db: d, root: root, config: c, now: time.Now, net: realNetwork, every: time.Second}
}

var (
	_ InviterStore = (*Pairing)(nil)
	_ JoinerStore  = (*Pairing)(nil)
)

func (p *Pairing) Self() (Self, error) {
	inst, err := p.installation()
	if err != nil {
		return Self{}, err
	}
	raw, ok, err := p.db.SecretGet(db.ClientKey)
	if err != nil {
		return Self{}, err
	}
	if !ok {
		return Self{}, errors.New("this machine's key was removed; the next relevo command makes a new one")
	}
	key, err := keys.ParsePrivate(raw)
	if err != nil {
		return Self{}, fmt.Errorf("this machine's key cannot be read: %w", err)
	}
	return Self{ID: inst.ID, Name: inst.Label, Key: key, Version: changes.SyncVersion}, nil
}

func (p *Pairing) installation() (installation.Installation, error) {
	inst, ok, err := installation.Read(p.root)
	if err == nil && !ok {
		err = fmt.Errorf("%s has no %s", p.root, installation.FileName)
	}
	return inst, err
}

func (p *Pairing) Invite() (Invite, bool, error) {
	v, ok, err := p.db.InviteGet()
	if err != nil || !ok {
		return Invite{}, false, err
	}
	out, err := inviteOf(v)
	return out, err == nil, err
}

func inviteOf(v db.Invite) (Invite, error) {
	out := Invite{ID: v.ID, ExpiresAt: v.ExpiresAt, Tries: v.Tries}
	if copy(out.Code[:], v.Code) != len(v.Code) || len(v.Code) != len(out.Code) {
		return Invite{}, errors.New("the stored invite has no valid code")
	}
	return out, nil
}

func (v Invite) row() db.Invite {
	return db.Invite{ID: v.ID, Code: v.Code[:], ExpiresAt: v.ExpiresAt, Tries: v.Tries}
}

func (p *Pairing) ChangeInvite(id string, change func(Invite) (Invite, bool)) error {
	return p.withInvite(id, func(t *db.Tx, v Invite) error {
		v, keep := change(v)
		if !keep {
			return t.InviteDelete(id)
		}
		return t.InvitePut(v.row())
	})
}

func (p *Pairing) withInvite(id string, fn func(*db.Tx, Invite) error) error {
	return p.db.Private().Tx(func(t *db.Tx) error {
		row, ok, err := t.InviteGet()
		if err != nil {
			return err
		}
		if !ok || row.ID != id {
			return ErrNoInvite
		}
		v, err := inviteOf(row)
		if err != nil {
			return err
		}
		return fn(t, v)
	})
}

// Peers returns the machines that were paired with this one, and those it knows of from a
// machine it is paired with: no new one may share an id, a key or a name with any of them.
// One that was taken out, by this machine or another, has no name here, so that is free.
func (p *Pairing) Peers() ([]Peer, error) {
	known, err := p.known()
	if err != nil {
		return nil, err
	}
	out := make([]Peer, 0, len(known))
	for _, k := range known {
		out = append(out, k.Peer)
	}
	return out, nil
}

// Admit leaves the peer without its name and key until Announce has run. Everything this
// machine wrote has the key it has now before it lets another one in, for after that it keeps
// that one.
//
// signer is the key the other machine's answer is signed with, and the one it would hold.
// Another process can store a new key at any time until then, and the join then starts again,
// with the invite as it was. The key is read in the transaction that takes the invite, so no
// such change comes between the check and the invite's use, and none comes after it.
func (p *Pairing) Admit(inviteID string, peer Peer, signer ed25519.PublicKey) error {
	if err := p.ready(); err != nil {
		return err
	}
	return p.letIn(inviteID, peer, signer)
}

func (p *Pairing) letIn(inviteID string, peer Peer, signer ed25519.PublicKey) error {
	return p.withInvite(inviteID, func(t *db.Tx, _ Invite) error {
		if err := holds(t, signer); err != nil {
			return err
		}
		return errors.Join(t.InviteDelete(inviteID), t.PeerPut(peer.row()))
	})
}

// holds returns ErrStartAgain when the key of this machine is not key, or was removed, by
// the time t runs. A key that cannot be read is a store that is broken, which a join that
// starts again would only meet again.
func holds(t *db.Tx, key ed25519.PublicKey) error {
	raw, ok, err := t.SecretGet(db.ClientKey)
	if err != nil {
		return err
	}
	if !ok {
		return ErrStartAgain
	}
	mine, err := keys.ParsePrivate(raw)
	if err != nil {
		return fmt.Errorf("this machine's key cannot be read: %w", err)
	}
	if !mine.Public.Equal(key) {
		return ErrStartAgain
	}
	return nil
}

func (p *Pairing) Announce(peer Peer) error {
	return p.db.Tx(func(t *db.Tx) error {
		return t.MachinePair(p.now(), peer.ID, peer.Name, keys.MarshalPublic(peer.Key, ""))
	})
}

// SavePeer reads the key in the transaction that saves the peer, so a key another process put
// in its place after the hello is not missed. No list may have another one either: a process that
// stored it and ended before it signed the list leaves one that the other machine never believes,
// and after the peer is saved it is too late to sign it again. The next join does that first.
func (p *Pairing) SavePeer(peer Peer, mine ed25519.PublicKey) error {
	if err := p.db.Private().Tx(func(t *db.Tx) error {
		if err := holds(t, mine); err != nil {
			return err
		}
		me, _, err := p.db.KnownMachine(p.db.Machine())
		if err == nil && me.PublicKey != "" && me.PublicKey != keys.MarshalPublic(mine, "") {
			err = errors.New("this machine's list of changes is not signed with its new key yet")
		}
		if err != nil {
			return err
		}
		return t.PeerPut(peer.row())
	}); err != nil {
		return err
	}
	return p.Announce(peer)
}

func (p Peer) row() db.Peer {
	return db.Peer{Machine: p.ID, Address: p.Address, Fingerprint: p.Fingerprint, Dials: p.Dials, PairedAt: p.PairedAt}
}

// Key returns the public key of a machine that was paired with this one, as keys.MarshalPublic
// writes it without a label. ok is false for every other machine, for one that was taken out
// and for one whose join did not finish.
func (p *Pairing) Key(machine string) (publicKey string, ok bool, err error) {
	trusted, err := p.trusted()
	if err != nil {
		return "", false, err
	}
	for _, t := range trusted {
		if t.ID == machine {
			return keys.MarshalPublic(t.Key, ""), true, nil
		}
	}
	return "", false, nil
}

// trusted returns the peers whose requests are answered. It is read for each request, so a
// machine that was taken out is refused from then on, whoever took it out.
func (p *Pairing) trusted() ([]Peer, error) {
	known, err := p.known()
	if err != nil {
		return nil, err
	}
	var out []Peer
	for _, k := range known {
		if k.State == Paired {
			out = append(out, k.Peer)
		}
	}
	return out, nil
}
