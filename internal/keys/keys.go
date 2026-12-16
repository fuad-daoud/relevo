// Package keys makes and reads the keys two machines know each other by: a
// client's ed25519 key pair and a server's self-signed certificate.
package keys

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"strings"
)

var ErrKeyFormat = errors.New("invalid key format")

var ErrKeyType = errors.New("invalid key type; ed25519 required")

const pemTypePrivate = "RELEVO ED25519 PRIVATE KEY"

// legacyPEMTypePrivate is the private-key label from before the rename. Old
// files still carry it, so it must keep parsing. Nothing writes it:
// MarshalPrivate emits the current label only.
const legacyPEMTypePrivate = "RELAY ED25519 PRIVATE KEY" // name-guard: legacy

// IsLegacyPrivatePEM reports whether data holds a PEM block of the pre-rename
// private key type. It is how a writer tells a legacy-labelled key apart from
// one already carrying the current label; a block of any other type, or no
// block at all, reports false.
func IsLegacyPrivatePEM(data []byte) bool {
	block, _ := pem.Decode(data)
	return block != nil && block.Type == legacyPEMTypePrivate
}

type Keypair struct {
	Private ed25519.PrivateKey // 64 bytes
	Public  ed25519.PublicKey  // 32 bytes
}

func Generate() (Keypair, error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return Keypair{}, err
	}
	return Keypair{
		Private: priv,
		Public:  pub,
	}, nil
}

func MarshalPrivate(k Keypair) ([]byte, error) {
	if len(k.Private) != ed25519.PrivateKeySize {
		return nil, ErrKeyFormat
	}
	return pem.EncodeToMemory(&pem.Block{
		Type:  pemTypePrivate,
		Bytes: []byte(k.Private),
	}), nil
}

// ParsePrivate parses a PEM-encoded private key, also reading the pre-rename
// label because old files still carry it, and preflight, which cannot write,
// must parse the key it finds.
func ParsePrivate(data []byte) (Keypair, error) {
	block, _ := pem.Decode(data)
	if block == nil {
		return Keypair{}, ErrKeyFormat
	}
	if block.Type != pemTypePrivate && block.Type != legacyPEMTypePrivate {
		return Keypair{}, ErrKeyType
	}
	if len(block.Bytes) != ed25519.PrivateKeySize {
		return Keypair{}, ErrKeyFormat
	}
	priv := ed25519.PrivateKey(block.Bytes)
	pub := priv.Public().(ed25519.PublicKey)
	return Keypair{
		Private: priv,
		Public:  pub,
	}, nil
}

func MarshalPublic(pub ed25519.PublicKey, comment string) string {
	b64 := base64.StdEncoding.EncodeToString(pub)
	if comment != "" {
		return "ed25519 " + b64 + " " + comment
	}
	return "ed25519 " + b64
}

// ParsePublic parses an enrollment line formatted as "ed25519 <base64>[ <comment>]".
func ParsePublic(line string) (ed25519.PublicKey, error) {
	line = strings.TrimRight(line, "\r\n")
	if !strings.HasPrefix(line, "ed25519 ") {
		return nil, ErrKeyFormat
	}
	rest := strings.TrimPrefix(line, "ed25519 ")
	parts := strings.SplitN(rest, " ", 2)
	b64Key := parts[0]
	if b64Key == "" {
		return nil, ErrKeyFormat
	}
	raw, err := base64.StdEncoding.DecodeString(b64Key)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrKeyFormat, err)
	}
	if len(raw) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("%w: expected %d bytes, got %d", ErrKeyFormat, ed25519.PublicKeySize, len(raw))
	}
	return ed25519.PublicKey(raw), nil
}
