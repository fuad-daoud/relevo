package pairing

import (
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"

	"github.com/fuad-daoud/relevo/internal/keys"
)

const nonceSize = 32

// party is one side of a join as both sides saw it.
type party struct {
	ID, Name string
	Key      ed25519.PublicKey
	Nonce    []byte
}

// transcript is the hash both proofs are made over. It holds everything the two
// machines told each other and the certificate they said it over, so a proof
// fails when any of that differs between the two ends. Changing a byte of it
// stops this version pairing with others.
func transcript(fingerprint string, joiner, inviter party) [sha256.Size]byte {
	data := []byte("relevo-join-1\x00")
	add := func(field []byte) {
		data = binary.BigEndian.AppendUint64(data, uint64(len(field)))
		data = append(data, field...)
	}
	add([]byte(fingerprint))
	for _, p := range []party{joiner, inviter} {
		add([]byte(p.ID))
		add([]byte(p.Name))
		add(p.Key)
		add(p.Nonce)
	}
	return sha256.Sum256(data)
}

// role keeps one side's proof from being sent back as the other's.
type role string

const (
	asJoiner  role = "joiner"
	asInviter role = "inviter"
)

// proof shows that its maker holds the code and the private key.
type proof struct {
	MAC       []byte `json:"mac"`
	Signature []byte `json:"signature"`
}

func codeMAC(code Code, as role, t [sha256.Size]byte) []byte {
	h := hmac.New(sha256.New, code[:])
	h.Write([]byte(as))
	h.Write(t[:])
	return h.Sum(nil)
}

func prove(code Code, as role, key keys.Keypair, t [sha256.Size]byte) proof {
	return proof{MAC: codeMAC(code, as, t), Signature: ed25519.Sign(key.Private, t[:])}
}

// proves checks both halves whatever the first one gives, and the code half in
// constant time, so the time an answer takes says nothing about either.
func (p proof) proves(code Code, as role, key ed25519.PublicKey, t [sha256.Size]byte) bool {
	holdsCode := hmac.Equal(p.MAC, codeMAC(code, as, t))
	holdsKey := ed25519.Verify(key, t[:], p.Signature)
	return holdsCode && holdsKey
}

func (p proof) wellFormed() bool {
	return len(p.MAC) == sha256.Size && len(p.Signature) == ed25519.SignatureSize
}
