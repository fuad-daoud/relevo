// Package entry is one line of a machine's list of changes: what it holds, the bytes its
// hash and signature are made of, and the rules for which changes make one. It knows no
// database.
package entry

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/fuad-daoud/relevo/internal/keys"
)

// Kind is what a change was made to. A reader keeps an entry of a kind it does not know.
type Kind string

const (
	KindSetting Kind = "setting"
	KindLimit   Kind = "limit"
	KindProject Kind = "project"
	KindBinding Kind = "binding"
	KindRound   Kind = "round"
	KindChain   Kind = "chain"
	KindMachine Kind = "machine"
)

// Entry is one change. Entries of a list are numbered from 1 without a gap, and each
// hash covers the one before it, so the last one speaks for the whole list.
type Entry struct {
	List   string
	Number int64
	// At has no more than milliseconds: the hash is made from its text, and what the
	// text leaves out would be lost in the database.
	At   time.Time
	Kind Kind
	Key  string
	// Value is the whole new value. Its bytes are hashed as they are, so whoever stores
	// or passes on an entry never encodes it again.
	Value json.RawMessage
	// Files are the hashes of the files Value names.
	Files     []string
	Hash      [32]byte
	Signature []byte
}

// Head is the last entry of a list.
type Head struct {
	List      string
	Machine   string
	PublicKey string
	// Number is 0 and Hash empty for a list without an entry.
	Number int64
	Hash   [32]byte
}

// What is hashed and signed starts with its name, so that neither can pass for the
// other or for anything else this key signs.
const (
	hashDomain      = "relevo-entry-1\x00"
	signatureDomain = "relevo-entry-sig-1\x00"
)

var (
	// ErrHash is an entry that does not follow the one before it, or that was changed.
	ErrHash = errors.New("the entry does not match its hash")
	// ErrSignature is an entry that the machine it names did not make.
	ErrSignature = errors.New("the entry is not signed by its machine")
)

// timeLayout is the text of every time in the databases. It is part of what is hashed, so
// it can never change.
const timeLayout = "2006-01-02T15:04:05.000Z"

func FormatTime(t time.Time) string { return t.UTC().Format(timeLayout) }

func ParseTime(s string) (time.Time, error) { return time.Parse(timeLayout, s) }

// Hash returns the hash of e after an entry with the hash prev, which is empty before the
// first one. Every machine must compute the same one for ever, so a change of these
// bytes is a new kind of list and not a new version of this function.
func Hash(prev [32]byte, e Entry) [32]byte {
	b := append([]byte(hashDomain), prev[:]...)
	b = appendText(b, e.List)
	b = binary.BigEndian.AppendUint64(b, uint64(e.Number))
	b = appendText(b, FormatTime(e.At))
	b = appendText(b, string(e.Kind))
	b = appendText(b, e.Key)
	value := sha256.Sum256(e.Value)
	b = append(b, value[:]...)
	b = binary.BigEndian.AppendUint64(b, uint64(len(e.Files)))
	for _, f := range slices.Sorted(slices.Values(e.Files)) {
		b = appendText(b, f)
	}
	return sha256.Sum256(b)
}

// appendText writes the length before the text, so that no two fields can trade bytes
// and give the same hash.
func appendText(b []byte, s string) []byte {
	return append(binary.BigEndian.AppendUint64(b, uint64(len(s))), s...)
}

func signed(hash [32]byte) []byte { return append([]byte(signatureDomain), hash[:]...) }

// Sign fills in the hash and the signature of e, the entry after the one with the hash
// prev.
func Sign(key ed25519.PrivateKey, prev [32]byte, e *Entry) {
	e.Hash = Hash(prev, *e)
	e.Signature = ed25519.Sign(key, signed(e.Hash))
}

// Verify checks that e follows the entry with the hash prev and that the machine with
// publicKey made it.
func Verify(publicKey string, prev [32]byte, e Entry) error {
	pub, err := keys.ParsePublic(publicKey)
	if err != nil {
		return fmt.Errorf("entry %s/%d: %w", e.List, e.Number, err)
	}
	if Hash(prev, e) != e.Hash {
		return fmt.Errorf("entry %s/%d: %w", e.List, e.Number, ErrHash)
	}
	if !ed25519.Verify(pub, signed(e.Hash), e.Signature) {
		return fmt.Errorf("entry %s/%d: %w", e.List, e.Number, ErrSignature)
	}
	return nil
}

// Encode returns the JSON of a value. Documents inside one keep their bytes: json.Marshal
// would write some characters of theirs in another way, and the other machine would then
// store another text than this one has.
func Encode(value any) (json.RawMessage, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(value); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// Text is a stored text that is a JSON document, as part of a value: the document itself.
// An empty one is null. One that would not come out as it went in is written as the JSON
// string of it: a text that is not JSON, which only an older relevo can have left, and a
// document with spaces between its parts or a line separator in it, which the encoder
// takes out or escapes. So the other machine stores what this one has, and no text can keep a change from being saved.
type Text string

func (t Text) MarshalJSON() ([]byte, error) {
	if t == "" {
		return []byte("null"), nil
	}
	var doc bytes.Buffer
	same := json.Compact(&doc, []byte(t)) == nil && doc.String() == string(t) && !strings.ContainsAny(string(t), "\u2028\u2029")
	if same && t != "null" && t[0] != '"' {
		return []byte(t), nil
	}
	return Encode(string(t))
}

func (t *Text) UnmarshalJSON(raw []byte) error {
	switch {
	case string(raw) == "null":
		*t = ""
		return nil
	case raw[0] == '"':
		return json.Unmarshal(raw, (*string)(t))
	}
	*t = Text(raw)
	return nil
}
