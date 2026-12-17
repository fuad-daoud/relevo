package entry

import (
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/keys"
)

func fixedEntry() Entry {
	return Entry{
		List: "01LIST", Number: 7, At: time.Date(2026, 12, 16, 9, 30, 5, 250_000_000, time.UTC),
		Kind: KindRound, Key: "01BINDING/3", Value: json.RawMessage(`{"phase":"finished","row":{"model":"a<b>&c"}}`),
		Files: []string{"bbbb", "aaaa"},
	}
}

func fixedKey() keys.Keypair {
	private := ed25519.NewKeyFromSeed([]byte("0123456789abcdef0123456789abcdef"))
	return keys.Keypair{Private: private, Public: private.Public().(ed25519.PublicKey)}
}

// TestHashIsPinned pins the bytes that are hashed and signed. A list written by one version
// is checked by every other one for as long as it exists, so these may never change: a
// failure here is a broken format and not an outdated test.
func TestHashIsPinned(t *testing.T) {
	e := fixedEntry()
	Sign(fixedKey().Private, [32]byte{1, 2, 3}, &e)
	const wantHash = "3ad0733c802bf286a4afc39bf3538496ce638dd4ff08a7df45917f9a93270dee"
	if got := hex.EncodeToString(e.Hash[:]); got != wantHash {
		t.Errorf("hash = %s, want %s", got, wantHash)
	}
	const wantSignature = "b492d13b098e301a3eb795a67ca979460f516562d5dde15aff18ccf55652246b5a2a441321efd021d94c6e682fbef9fa7afe9327113f65736454ead259bd1d0b"
	if got := hex.EncodeToString(e.Signature); got != wantSignature {
		t.Errorf("signature = %s, want %s", got, wantSignature)
	}
	slices.Reverse(e.Files)
	if Hash([32]byte{1, 2, 3}, e) != e.Hash {
		t.Error("the hash depends on the order the files are given in")
	}
}

// TestAnyChangedByteBreaksTheHash changes each part in turn, also so that only the border
// between two parts moves.
func TestAnyChangedByteBreaksTheHash(t *testing.T) {
	key := fixedKey()
	public := keys.MarshalPublic(key.Public, "")
	prev := [32]byte{9}
	good := fixedEntry()
	Sign(key.Private, prev, &good)
	if err := Verify(public, prev, good); err != nil {
		t.Fatalf("Verify of an untouched entry: %v", err)
	}
	for name, change := range map[string]func(*Entry){
		"list":                  func(e *Entry) { e.List = "01LISu" },
		"number":                func(e *Entry) { e.Number++ },
		"time":                  func(e *Entry) { e.At = e.At.Add(time.Millisecond) },
		"kind":                  func(e *Entry) { e.Kind = KindChain },
		"key":                   func(e *Entry) { e.Key = "01BINDING/4" },
		"kind to key":           func(e *Entry) { e.Kind, e.Key = "roun", "d"+e.Key },
		"value":                 func(e *Entry) { e.Value = append(slices.Clone(e.Value), ' ') },
		"file":                  func(e *Entry) { e.Files = []string{"aaaa", "bbbc"} },
		"file missing":          func(e *Entry) { e.Files = []string{"aaaa"} },
		"two files run as one":  func(e *Entry) { e.Files = []string{"aaaabbbb"} },
		"border of two files":   func(e *Entry) { e.Files = []string{"aaaab", "bbb"} },
		"hash":                  func(e *Entry) { e.Hash[31] ^= 1 },
		"a byte of the content": func(e *Entry) { v := slices.Clone(e.Value); v[12] ^= 1; e.Value = v },
	} {
		e := good
		change(&e)
		if err := Verify(public, prev, e); !errors.Is(err, ErrHash) {
			t.Errorf("%s: Verify = %v, want ErrHash", name, err)
		}
	}
	if err := Verify(public, [32]byte{8}, good); !errors.Is(err, ErrHash) {
		t.Errorf("after another entry: Verify = %v, want ErrHash", err)
	}
}

func TestVerifyRefusesAnotherSigner(t *testing.T) {
	prev := [32]byte{}
	e := fixedEntry()
	Sign(fixedKey().Private, prev, &e)
	other, err := keys.Generate()
	if err != nil {
		t.Fatal(err)
	}
	if err := Verify(keys.MarshalPublic(other.Public, ""), prev, e); !errors.Is(err, ErrSignature) {
		t.Errorf("another machine's key: Verify = %v, want ErrSignature", err)
	}
	if err := Verify("no key", prev, e); err == nil || errors.Is(err, ErrSignature) || errors.Is(err, ErrHash) {
		t.Errorf("a key that is none: Verify = %v, want an error about the key", err)
	}
	// A signature over the bare hash, as another protocol might ask this key for.
	e.Signature = ed25519.Sign(fixedKey().Private, e.Hash[:])
	if err := Verify(keys.MarshalPublic(fixedKey().Public, ""), prev, e); !errors.Is(err, ErrSignature) {
		t.Errorf("a signature made for something else: Verify = %v, want ErrSignature", err)
	}
}

// TestTextComesOutAsItWentIn passes stored texts through a value and back: the other
// machine must store the bytes this one has.
func TestTextComesOutAsItWentIn(t *testing.T) {
	for _, text := range []string{
		``, `{}`, `{"a":1}`, `[1,2]`, `{"a":"<b> & \u00e9 é \u2028"}`, "{\"a\":\"\u2028\"}", "{\"a\":\"\u2029\"}", `{"b":1,"a":2,"a":3}`, `12`, `true`,
		`null`, `"text"`, `""`, `{ "a": 1 }`, "{\"a\":1}\n", ` `, `not json`, `{"a":`, `1e400`,
	} {
		raw, err := Encode(struct{ V Text }{Text(text)})
		if err != nil {
			t.Errorf("Encode(%q): %v", text, err)
			continue
		}
		var back struct{ V Text }
		if err := json.Unmarshal(raw, &back); err != nil {
			t.Errorf("Unmarshal(%s): %v", raw, err)
		}
		if string(back.V) != text {
			t.Errorf("%q came out as %q", text, back.V)
		}
	}
	var v struct{ V Text }
	if err := json.Unmarshal([]byte(`{"V":{"a":[1]}}`), &v); err != nil || v.V != `{"a":[1]}` {
		t.Errorf("a document = %q, %v, want it embedded", v.V, err)
	}
}

func TestEncodeFailsOnWhatIsNoJSON(t *testing.T) {
	if _, err := Encode(func() {}); err == nil {
		t.Error("Encode of a function returned no error")
	}
}

func TestStampsAreText(t *testing.T) {
	raw, err := Encode(Setting{Value: `"v"`, Stamp: 1 << 62, Replaced: &Edit{Stamp: 1<<62 - 1, Machine: "m"}})
	if err != nil {
		t.Fatal(err)
	}
	want := `{"value":"\"v\"","removed":false,"stamp":"4611686018427387904","replaced":{"stamp":"4611686018427387903","machine":"m"}}`
	if string(raw) != want {
		t.Errorf("setting = %s, want %s", raw, want)
	}
}
