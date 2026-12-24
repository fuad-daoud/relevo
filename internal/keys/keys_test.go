package keys

import (
	"bytes"
	"encoding/pem"
	"errors"
	"testing"
)

func TestKeyRoundTrip(t *testing.T) {
	kp, err := Generate()
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}

	// Private PEM round-trip
	pemBytes, err := MarshalPrivate(kp)
	if err != nil {
		t.Fatalf("MarshalPrivate: %v", err)
	}
	parsedKP, err := ParsePrivate(pemBytes)
	if err != nil {
		t.Fatalf("ParsePrivate: %v", err)
	}
	if !bytes.Equal(kp.Private, parsedKP.Private) {
		t.Fatal("parsed private key does not match original")
	}
	if !bytes.Equal(kp.Public, parsedKP.Public) {
		t.Fatal("parsed public key does not match original")
	}

	// Public line round-trip with comment including spaces
	comment := "my test key comment with spaces"
	pubLine := MarshalPublic(kp.Public, comment)
	parsedPub, err := ParsePublic(pubLine)
	if err != nil {
		t.Fatalf("ParsePublic: %v", err)
	}
	if !bytes.Equal(kp.Public, parsedPub) {
		t.Fatal("parsed public key line does not match original")
	}

	// Public line round-trip without comment
	pubLineNoComment := MarshalPublic(kp.Public, "")
	parsedPubNoComment, err := ParsePublic(pubLineNoComment)
	if err != nil {
		t.Fatalf("ParsePublic (no comment): %v", err)
	}
	if !bytes.Equal(kp.Public, parsedPubNoComment) {
		t.Fatal("parsed public key (no comment) does not match original")
	}
}

func TestParsePublicRejects(t *testing.T) {
	cases := []struct {
		name  string
		input string
	}{
		{"rsa AAAA", "rsa AAAA"},
		{"wrong-length base64", "ed25519 AAAA"},
		{"not base64", "ed25519 !!!!"},
		{"no key", "ed25519  a comment"},
		{"empty", ""},
		{"random text", "not a valid line"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParsePublic(tc.input)
			if !errors.Is(err, ErrKeyFormat) {
				t.Fatalf("ParsePublic(%q): got %v, want ErrKeyFormat", tc.input, err)
			}
		})
	}
}

func TestParsePrivateRejectsWrongType(t *testing.T) {
	cases := []struct {
		name string
		typ  string
	}{
		{"PRIVATE KEY", "PRIVATE KEY"},
		{"EC PRIVATE KEY", "EC PRIVATE KEY"},
		{"RELEVO ED25519 PUBLIC KEY", "RELEVO ED25519 PUBLIC KEY"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			block := pem.EncodeToMemory(&pem.Block{
				Type:  tc.typ,
				Bytes: make([]byte, 64),
			})
			_, err := ParsePrivate(block)
			if !errors.Is(err, ErrKeyType) {
				t.Fatalf("ParsePrivate(%q): got %v, want ErrKeyType", tc.typ, err)
			}
		})
	}
}

// TestParsePrivateAcceptsLegacyType pins that a key stored before the relevo
// rename keeps working: the pre-rename label parses to the same keypair
// and re-marshalling it lands under the current label.
func TestParsePrivateAcceptsLegacyType(t *testing.T) {
	kp, err := Generate()
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	legacy := pem.EncodeToMemory(&pem.Block{
		Type:  "RELAY ED25519 PRIVATE KEY", // name-guard: legacy
		Bytes: []byte(kp.Private),
	})

	parsed, err := ParsePrivate(legacy)
	if err != nil {
		t.Fatalf("ParsePrivate(legacy label): %v", err)
	}
	if !bytes.Equal(parsed.Private, kp.Private) {
		t.Fatal("parsed private key does not match original")
	}
	if !bytes.Equal(parsed.Public, kp.Public) {
		t.Fatal("parsed public key does not match original")
	}

	current, err := MarshalPrivate(parsed)
	if err != nil {
		t.Fatalf("MarshalPrivate: %v", err)
	}
	block, _ := pem.Decode(current)
	if block == nil || block.Type != pemTypePrivate {
		t.Fatalf("re-marshalled block = %v, want type %q", block, pemTypePrivate)
	}
}

func TestParsePrivateRejectsWrongLength(t *testing.T) {
	block := pem.EncodeToMemory(&pem.Block{
		Type:  "RELEVO ED25519 PRIVATE KEY",
		Bytes: make([]byte, 32),
	})
	_, err := ParsePrivate(block)
	if !errors.Is(err, ErrKeyFormat) {
		t.Fatalf("ParsePrivate(wrong length): got %v, want ErrKeyFormat", err)
	}
}

func TestParsePrivateRejectsNotPEM(t *testing.T) {
	_, err := ParsePrivate([]byte("garbage"))
	if !errors.Is(err, ErrKeyFormat) {
		t.Fatalf("ParsePrivate(not PEM): got %v, want ErrKeyFormat", err)
	}
}

func TestMarshalPrivateType(t *testing.T) {
	kp, err := Generate()
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	pemBytes, err := MarshalPrivate(kp)
	if err != nil {
		t.Fatalf("MarshalPrivate: %v", err)
	}
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		t.Fatal("pem.Decode returned nil block")
	}
	if block.Type != "RELEVO ED25519 PRIVATE KEY" {
		t.Fatalf("block.Type = %q, want %q", block.Type, "RELEVO ED25519 PRIVATE KEY")
	}
	if !bytes.Equal(block.Bytes, kp.Private) {
		t.Fatalf("block.Bytes mismatch: got %x, want %x", block.Bytes, kp.Private)
	}
}

// TestIsLegacyPrivatePEM pins the legacy-label detection: only a PEM block
// carrying the pre-rename private-key type reports true.
func TestIsLegacyPrivatePEM(t *testing.T) {
	legacy := pem.EncodeToMemory(&pem.Block{Type: legacyPEMTypePrivate, Bytes: []byte("key")})
	current := pem.EncodeToMemory(&pem.Block{Type: pemTypePrivate, Bytes: []byte("key")})

	if !IsLegacyPrivatePEM(legacy) {
		t.Error("IsLegacyPrivatePEM(legacy label) = false, want true")
	}
	if IsLegacyPrivatePEM(current) {
		t.Error("IsLegacyPrivatePEM(current label) = true, want false")
	}
	if IsLegacyPrivatePEM([]byte("not a pem block")) {
		t.Error("IsLegacyPrivatePEM(garbage) = true, want false")
	}
}

// TestMarshalPrivateRefusesAShortKey pins that an empty or cut key is never written
// out as a file that will not parse back.
func TestMarshalPrivateRefusesAShortKey(t *testing.T) {
	for _, priv := range [][]byte{nil, make([]byte, 32)} {
		if _, err := MarshalPrivate(Keypair{Private: priv}); !errors.Is(err, ErrKeyFormat) {
			t.Errorf("MarshalPrivate of a %d byte key = %v, want ErrKeyFormat", len(priv), err)
		}
	}
}
