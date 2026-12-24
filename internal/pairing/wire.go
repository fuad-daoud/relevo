package pairing

import (
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"io"
	"net/http"
)

// The two requests of a join. They are the only ones a machine answers without
// knowing who asks.
const (
	HelloPath = "/v1/join/hello"
	ProvePath = "/v1/join/prove"
)

// maxBody bounds every body read on either side. The longest message, two texts
// of 64 bytes and two values of 32, is a tenth of it.
const maxBody = 4 << 10

// greeting is a machine introducing itself. Version is the joiner's alone: the
// inviter says which it speaks only to a machine that proved it holds the code.
type greeting struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Key     []byte `json:"key"`
	Nonce   []byte `json:"nonce"`
	Version int    `json:"version,omitempty"`
}

func greetingOf(s Self, nonce []byte) greeting {
	return greeting{ID: s.ID, Name: s.Name, Key: s.Key.Public, Nonce: nonce}
}

// party checks what the other machine said before anything stores, hashes or
// prints it.
func (g greeting) party() (party, bool) {
	ok := plain(g.ID) && plain(g.Name) && len(g.Key) == ed25519.PublicKeySize && len(g.Nonce) == nonceSize
	return party{ID: g.ID, Name: g.Name, Key: g.Key, Nonce: g.Nonce}, ok
}

// proveRequest names the hello it belongs to by the nonce the inviter answered
// with, since the two requests need not share a connection.
type proveRequest struct {
	Nonce []byte `json:"nonce"`
	proof
}

// refusalBody holds a word of reasons and never an error's own text, which could
// name a path or a file of the machine that refused.
type refusalBody struct {
	Refused string `json:"refused"`
	// Version is the sync version of the machine that refused, sent with the
	// version reason only.
	Version int `json:"version,omitempty"`
}

const reasonInternal = "internal"

// reasons are the words on the wire. A machine of another version reads them, so
// a word is never given another meaning.
var reasons = []struct {
	word string
	err  error
}{
	{"malformed", ErrMalformed},
	{"too_large", ErrTooLarge},
	{"no_invite", ErrNoInvite},
	{"wrong_proof", ErrWrongProof},
	{"start_again", ErrStartAgain},
	{"version", ErrVersion},
	{"same_machine", ErrSameMachine},
	{"same_name", ErrSameName},
	{"same_key", ErrSameKey},
	{"known", ErrKnownThere},
	{"spent", ErrSpentThere},
}

func reasonOf(err error) string {
	for _, r := range reasons {
		if errors.Is(err, r.err) {
			return r.word
		}
	}
	return reasonInternal
}

func errorOf(word string) error {
	for _, r := range reasons {
		if r.word == word {
			return r.err
		}
	}
	if word == reasonInternal {
		return ErrFailedThere
	}
	return ErrBadAnswer
}

func statusOf(err error) int {
	switch {
	case errors.Is(err, ErrMalformed):
		return http.StatusBadRequest
	case errors.Is(err, ErrTooLarge):
		return http.StatusRequestEntityTooLarge
	case reasonOf(err) == reasonInternal:
		return http.StatusInternalServerError
	}
	return http.StatusForbidden
}

// readRequest reads a whole small JSON body. A length over the bound is refused
// from the header, before a byte of the body is read.
func readRequest(w http.ResponseWriter, r *http.Request, into any) error {
	if r.ContentLength > maxBody {
		return ErrTooLarge
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		return ErrTooLarge
	}
	if err != nil || json.Unmarshal(raw, into) != nil {
		return ErrMalformed
	}
	return nil
}

func writeAnswer(w http.ResponseWriter, status int, body any) {
	raw, _ := json.Marshal(body) // texts, numbers and bytes always encode
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(raw) // the client hung up; what was decided is already saved
}
