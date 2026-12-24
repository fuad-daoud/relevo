// Package pairing owns how two machines come to trust each other: the one-time
// invite, and the exchange that proves both sides hold its code. Storing,
// listening and asking the owner are the caller's, behind the interfaces here.
package pairing

import (
	"bytes"
	"crypto/ed25519"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/fuad-daoud/relevo/internal/keys"
	"github.com/fuad-daoud/relevo/internal/refusal"
)

// Self is this machine as it presents itself in a join.
type Self struct {
	ID   string
	Name string
	Key  keys.Keypair
	// Version is the sync version this machine speaks.
	Version int
}

// Format prints which machine it is and never its key, so a printed Self does not
// put the private key into a log, alone or in an exported field. fmt does not call
// it for an unexported field: a struct that holds a Self in one must not be printed.
func (s Self) Format(f fmt.State, _ rune) { _, _ = fmt.Fprintf(f, "%s (%s)", s.Name, s.ID) }

// MarshalText keeps the key out of encoded logs too, which do not use Format.
func (s Self) MarshalText() ([]byte, error) { return fmt.Appendf(nil, "%v", s), nil }

// Peer is a machine this one trusts.
type Peer struct {
	ID   string
	Name string
	Key  ed25519.PublicKey
	// Address and Fingerprint say how to reach the peer. They are empty on the
	// machine that invited, which never connects.
	Address     string
	Fingerprint string
	// Dials is true on the machine that joined.
	Dials    bool
	PairedAt time.Time
	// Removed is a machine that was taken out. It is never trusted again, under its id or its
	// key, and has no name here, so that another one can have that.
	Removed bool
}

// InviterStore is what the inviting machine keeps. No method takes a context: a
// client that hangs up must not be able to cancel the counting of its own try.
type InviterStore interface {
	// Self is read again for every request, because a rename or a new key
	// changes what must be answered.
	Self() (Self, error)
	// Invite returns the one invite there is, valid or not, and false when there
	// is none. A new invite replaces the one before: no message of a join says
	// which invite it is for.
	Invite() (Invite, bool, error)
	// ChangeInvite reads the invite, gives it to change and saves the answer, or
	// deletes the invite when change returns false. All of it is one write
	// transaction, or two tries at once could count as one. It returns
	// ErrNoInvite when no invite has that id.
	ChangeInvite(id string, change func(Invite) (Invite, bool)) error
	// Peers returns every peer that Admit saved. One whose Announce failed may
	// have no name and no key: it has to be in the list all the same, and its
	// machine mends it by joining again. Whoever checks a peer's signature has to
	// refuse a peer without a key first, because ed25519.Verify panics on one.
	Peers() ([]Peer, error)
	// Admit deletes the invite and saves the peer, over one with the same id, in
	// one transaction. It returns ErrNoInvite and saves nothing when no invite
	// has that id, which is what lets only one of two joins in. The name and the
	// key may be left for Announce to save, when they are kept in another database
	// that the transaction cannot cover. It returns ErrStartAgain and saves
	// nothing when this machine's key is not signer, the key the proof it is
	// answered with is signed with, by the time the transaction runs.
	Admit(inviteID string, p Peer, signer ed25519.PublicKey) error
	// Announce tells the machines that follow this one about the peer. It runs
	// after Admit and can run again for the same peer. Once it returns nil, Peers
	// has the peer's name and key.
	Announce(p Peer) error
	// Rekey gives this machine another key than shared, which another machine has
	// too, and signs what it wrote again. It refuses when that would cut off a
	// machine or server that knows the old one, and changes nothing when this
	// machine's key is another one already.
	Rekey(shared ed25519.PublicKey) error
}

// JoinerStore is what the joining machine keeps.
type JoinerStore interface {
	Self() (Self, error)
	Peers() ([]Peer, error)
	// SavePeer saves the peer over one with the same id. It returns
	// ErrStartAgain and saves nothing when this machine's key is not mine, the
	// key the hello carried and the other machine now holds, by the time it
	// saves. When it fails it may leave the peer without its name and key, as a
	// failed Announce does.
	SavePeer(p Peer, mine ed25519.PublicKey) error
}

// The reasons a join ends. Both machines use them: the inviter sends a fixed
// word for each, so nothing the other machine wrote is ever printed as a reason.
var (
	ErrMalformed = refusal.Sentinel("the other machine could not read the join request")
	ErrTooLarge  = refusal.Sentinel("the other machine refused the join request as too large")
	ErrNoInvite  = refusal.Sentinel("no invite is valid there: the code was used, has expired or was cancelled after wrong tries; " +
		"run `relevo machine invite` there again")
	ErrWrongProof  = refusal.Sentinel("the code is wrong, or the connection was changed on its way; copy the whole join command again")
	ErrStartAgain  = refusal.Sentinel("the join has to start again; run the same command once more")
	ErrVersion     = refusal.Sentinel("the two machines speak different sync versions")
	ErrSameMachine = refusal.Sentinel("both machines have the same id: one state directory is a copy of the other. " +
		"Run `relevo machine renew --yes` on the copy, then `relevo machine invite` and `relevo machine join` again")
	ErrSameName = refusal.Sentinel("both machines have the same name; rename one with `relevo machine rename <name>`")
	ErrSameKey  = refusal.Sentinel("both machines hold the same key, and the other one could not take a new one; the log of its daemon says why. " +
		"Put that right there, or run `relevo config secret rm client.key` on this machine if it was never paired, and join again")
	ErrKnownThere = refusal.Sentinel("the other machine already trusts a different machine with this one's name; " +
		"rename this one with `relevo machine rename <name>`, or remove that one there first with `relevo machine remove <name>`")
	ErrSpentThere = refusal.Sentinel("the other machine removed this one, or knows its id with another key or its key with another id; " +
		"this machine has to become a new one, with `relevo machine renew`")
)

// The reasons only the joining machine gives.
var (
	ErrOtherCertificate = refusal.Sentinel("the certificate at that address is not the one the join command names")
	ErrKnownHere        = refusal.Sentinel("this machine already trusts a different machine with that name; " +
		"rename one of the two with `relevo machine rename <name>`, or remove it here first with `relevo machine remove <name>`")
	ErrSpentHere = refusal.Sentinel("this machine removed the other one, or knows its id with another key or its key with another id; " +
		"the other machine has to become a new one, with `relevo machine renew` there")
	ErrBadAnswer   = refusal.Sentinel("the other machine did not give a valid answer")
	ErrFailedThere = errors.New("the other machine failed at its own work; the log of its daemon says why")
	// ErrUnproven is the one to stop at: whoever answered does not hold the code.
	ErrUnproven = refusal.Sentinel("the other machine did not prove that it holds the code; nothing was saved here")
	// ErrUnfinished says the proof was sent and no usable answer came back, so
	// the other machine may have let this one in.
	ErrUnfinished = errors.New("the join was not finished, and the other machine may already list this one; " +
		"run `relevo machine invite` there and join again")
)

// maxText is the longest id or name. Linux allows a host name of 64 bytes, and a
// machine is named after its host until it is renamed.
const maxText = 64

// CheckName says whether name can be a machine's name. The set is narrow because
// a name that came from another machine is printed, put into commands to copy and
// written before a slash in front of a binding's name.
func CheckName(name string) error {
	if !plain(name) {
		return refusal.New("a machine's name is 1 to %d letters, digits, dots, dashes and underscores, and starts with a letter or digit", maxText)
	}
	return nil
}

func plain(s string) bool { return plainUpTo(s, maxText) }

func plainUpTo(s string, longest int) bool {
	if s == "" || len(s) > longest {
		return false
	}
	for i := range len(s) {
		c := s[i]
		letterOrDigit := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
		if !letterOrDigit && (i == 0 || !strings.ContainsRune(".-_", rune(c))) {
			return false
		}
	}
	return true
}

// check holds this machine to what it demands of the other one, so a name the
// other would refuse is reported here and not as a malformed request there.
func (s Self) check() error {
	if !plain(s.ID) {
		return errors.New("this machine's id is not valid")
	}
	if err := CheckName(s.Name); err != nil {
		return fmt.Errorf("this machine's name cannot be used, rename it with `relevo machine rename <name>`: %w", err)
	}
	if len(s.Key.Private) != ed25519.PrivateKeySize || !bytes.Equal(s.Key.Private[ed25519.PrivateKeySize-ed25519.PublicKeySize:], s.Key.Public) {
		return errors.New("this machine's key is not valid")
	}
	if s.Version < 1 {
		return errors.New("this machine names no sync version")
	}
	return nil
}

// clash reports whether trusting p would leave two machines that share a key or an id, or two
// that share a name. A machine has one id and one key for life, and the entries it wrote are
// known by both, so what was ever used is spent, while a name only has to be free now. The same
// id with the same key is the same machine joining again, and so is the same id with no key: a
// join that failed half way left that behind, and refusing it would leave a peer nobody can
// mend, or remove by name.
func clash(known []Peer, p Peer) (spent, named bool) {
	for _, k := range known {
		sameID, sameKey := k.ID == p.ID, k.Key.Equal(p.Key)
		switch {
		case sameID && !k.Removed && (sameKey || len(k.Key) == 0):
		case sameID || sameKey:
			return true, false
		case sameName(k.Name, p.Name):
			named = true
		}
	}
	return false, named
}

// sameName ignores case: an owner would not tell `Zen` from `zen` in a command.
func sameName(a, b string) bool { return strings.EqualFold(a, b) }
