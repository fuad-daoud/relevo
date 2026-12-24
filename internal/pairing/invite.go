package pairing

import (
	"crypto/rand"
	"encoding/base32"
	"encoding/hex"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"github.com/fuad-daoud/relevo/internal/refusal"
)

const (
	// Life is how long an invite can be used.
	Life = 10 * time.Minute
	// MaxTries is how many wrong proofs cancel an invite.
	MaxTries = 5
)

// Code is the secret of an invite: 128 random bits, so it cannot be searched for
// with a recorded exchange.
type Code [16]byte

var codeText = base32.StdEncoding.WithPadding(base32.NoPadding)

// Text is the code as the owner copies it. It is the only way to the secret as
// text: every fmt verb prints a placeholder, so a printed code does not reach a
// log, alone or in an exported field. fmt does not call Format for an unexported
// field: a struct that holds a code in one must not be printed.
func (c Code) Text() string { return codeText.EncodeToString(c[:]) }

func (c Code) Format(f fmt.State, _ rune) { _, _ = f.Write([]byte("<code>")) }

// MarshalText keeps the code out of encoded logs too, which do not use Format.
func (c Code) MarshalText() ([]byte, error) { return []byte("<code>"), nil }

// ParseCode reads the text of a code, in either case. Its error never repeats the
// text, which is the secret or most of it.
func ParseCode(text string) (Code, error) {
	text = strings.ToUpper(text)
	raw, err := codeText.DecodeString(text)
	// Encoding it again refuses a last letter whose spare bits are set, and the
	// line breaks the decoder skips, so a code has one spelling.
	if err != nil || len(raw) != len(Code{}) || codeText.EncodeToString(raw) != text {
		return Code{}, refusal.New("that is not a join code; copy the whole join command again")
	}
	return Code(raw), nil
}

// Invite is one offer to pair.
type Invite struct {
	ID        string
	Code      Code
	ExpiresAt time.Time
	// Tries counts the wrong proofs so far.
	Tries int
}

func NewInvite(now time.Time) Invite {
	v := Invite{ID: rand.Text(), ExpiresAt: now.Add(Life)}
	_, _ = rand.Read(v.Code[:]) // never fails: it ends the process instead
	return v
}

// Valid says whether the invite still lets a machine in.
func (v Invite) Valid(now time.Time) bool {
	return now.Before(v.ExpiresAt) && v.Tries < MaxTries
}

// afterWrongProof is the invite with one more try on it, and false when that was
// the last one.
func (v Invite) afterWrongProof() (Invite, bool) {
	v.Tries++
	return v, v.Tries < MaxTries
}

// Invitation is what the owner carries from one machine to the other.
type Invitation struct {
	// Address is host:port.
	Address     string
	Fingerprint string
	Code        Code
}

// Command is the line the owner runs on the other machine. It holds the secret.
func (i Invitation) Command() string {
	return "relevo machine join " + i.Address + " " + i.Fingerprint + " " + i.Code.Text()
}

// ParseInvitation reads the three arguments of that command. No error repeats an
// argument: two given in the wrong order would put the code into the message.
func ParseInvitation(address, fingerprint, code string) (Invitation, error) {
	c, err := ParseCode(code)
	if err != nil {
		return Invitation{}, err
	}
	fp, err := parseFingerprint(fingerprint)
	if err != nil {
		return Invitation{}, err
	}
	if !dialable(address) {
		return Invitation{}, refusal.New("the address has to be <host>:<port>, with an IPv6 address in brackets; copy the whole join command again")
	}
	return Invitation{Address: address, Fingerprint: fp, Code: c}, nil
}

// maxHost is the longest name DNS can hold.
const maxHost = 253

// dialable says whether address is a host and a port that can be dialled. The host
// has the narrow set of a machine's name, because the address is saved, printed and
// put into commands to copy like one. Only the port and the brackets have one
// spelling: a host has several, so two addresses must not be compared as text.
func dialable(address string) bool {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return false
	}
	n, err := strconv.ParseUint(port, 10, 16)
	// Joining them again refuses brackets around anything but an IPv6 address, and
	// a port with zeros before it.
	if err != nil || n == 0 || net.JoinHostPort(host, strconv.FormatUint(n, 10)) != address {
		return false
	}
	// An address with a zone means something on the machine that printed it only.
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.Zone() == "" || plainUpTo(host, maxHost)
}

// parseFingerprint gives the one spelling that keys.Fingerprint makes. The text
// goes into the transcript, where a capital letter would be a different machine.
func parseFingerprint(text string) (string, error) {
	const prefix = "sha256:"
	text = strings.ToLower(text)
	digits, ok := strings.CutPrefix(text, prefix)
	raw, err := hex.DecodeString(digits)
	if !ok || err != nil || len(raw) != 32 {
		return "", refusal.New("that is not a certificate fingerprint; copy the whole join command again")
	}
	return text, nil
}
