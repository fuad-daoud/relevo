package pairing

import (
	"bytes"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"sync"
	"time"
)

const (
	// maxPending bounds the hellos that wait for their proof, since anyone who
	// reaches the port can send one while an invite is valid.
	maxPending = 64
	// pendingLife is how long a hello waits. The proof follows it at once.
	pendingLife = time.Minute
)

// Inviter answers the two requests of a join. One machine has one, because it
// alone knows the hellos it answered.
type Inviter struct {
	store       InviterStore
	fingerprint string
	now         func() time.Time

	// mu makes joins happen one after the other: two machines with this one's
	// key would otherwise each make it take a new one. It is never held while
	// a body is read or an answer is sent.
	mu      sync.Mutex
	pending []pendingHello
}

// pendingHello is an answered hello. It is only in memory: losing it costs the
// joiner another start, while saving it would let a stranger write to the disk.
type pendingHello struct {
	at      time.Time
	joiner  party
	version int
	inviter party
}

// NewInviter takes the fingerprint of the certificate the listener presents.
func NewInviter(store InviterStore, fingerprint string, now func() time.Time) (*Inviter, error) {
	fp, err := parseFingerprint(fingerprint)
	if err != nil {
		return nil, errors.New("the fingerprint of this machine's certificate is not valid")
	}
	return &Inviter{store: store, fingerprint: fp, now: now}, nil
}

// Handler serves HelloPath and ProvePath. The server around it sets the time a
// request may take to arrive.
func (i *Inviter) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+HelloPath, func(w http.ResponseWriter, r *http.Request) {
		var req greeting
		err := readRequest(w, r, &req)
		var answer greeting
		if err == nil {
			answer, err = i.hello(req)
		}
		respond(w, answer, err)
	})
	mux.HandleFunc("POST "+ProvePath, func(w http.ResponseWriter, r *http.Request) {
		var req proveRequest
		err := readRequest(w, r, &req)
		var answer proof
		if err == nil {
			answer, err = i.prove(req)
		}
		respond(w, answer, err)
	})
	return mux
}

func respond(w http.ResponseWriter, answer any, err error) {
	if err == nil {
		writeAnswer(w, http.StatusOK, answer)
		return
	}
	body := refusalBody{Refused: reasonOf(err)}
	if body.Refused == reasonInternal {
		slog.Error("a machine could not join", "error", err)
	}
	var other *versionError
	if errors.As(err, &other) {
		body.Version = other.inviter
	}
	writeAnswer(w, statusOf(err), body)
}

// versionError is ErrVersion with what the joiner needs to say which to upgrade.
type versionError struct{ inviter int }

func (e *versionError) Error() string { return ErrVersion.Error() }
func (e *versionError) Unwrap() error { return ErrVersion }

// hello introduces this machine. It refuses nothing about the other one, because
// each reason would tell something to a machine that has proved nothing.
func (i *Inviter) hello(req greeting) (greeting, error) {
	joiner, ok := req.party()
	if !ok || req.Version < 1 {
		return greeting{}, ErrMalformed
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if _, err := i.validInvite(); err != nil {
		return greeting{}, err
	}
	self, err := i.self()
	if err != nil {
		return greeting{}, err
	}
	nonce := make([]byte, nonceSize)
	_, _ = rand.Read(nonce) // never fails: it ends the process instead
	if len(i.pending) == maxPending {
		// The oldest goes, not the newest: a flood would otherwise lock the
		// owner's machine out until the flood's hellos ran out.
		i.pending = slices.Delete(i.pending, 0, 1)
	}
	answer := greetingOf(self, nonce)
	inviter, _ := answer.party()
	i.pending = append(i.pending, pendingHello{at: i.now(), joiner: joiner, version: req.Version, inviter: inviter})
	return answer, nil
}

func (i *Inviter) validInvite() (Invite, error) {
	invite, ok, err := i.store.Invite()
	if err != nil {
		return Invite{}, fmt.Errorf("read the invite: %w", err)
	}
	if !ok || !invite.Valid(i.now()) {
		return Invite{}, ErrNoInvite
	}
	return invite, nil
}

func (i *Inviter) self() (Self, error) {
	self, err := i.store.Self()
	if err != nil {
		return Self{}, fmt.Errorf("read this machine's identity: %w", err)
	}
	return self, self.check()
}

// take gives a hello to the first proof that names it, right or wrong. A proof
// sent a second time therefore finds nothing to be checked against.
func (i *Inviter) take(nonce []byte) (pendingHello, bool) {
	at := slices.IndexFunc(i.pending, func(h pendingHello) bool { return bytes.Equal(h.inviter.Nonce, nonce) })
	if at < 0 {
		return pendingHello{}, false
	}
	h := i.pending[at]
	i.pending = slices.Delete(i.pending, at, at+1)
	return h, i.now().Sub(h.at) < pendingLife
}

// prove checks the joiner's proof, lets it in and returns this machine's own.
// Only a wrong proof costs a try: the other ways out compare nothing with the
// code, so they are no guesses.
func (i *Inviter) prove(req proveRequest) (proof, error) {
	if len(req.Nonce) != nonceSize || !req.wellFormed() {
		return proof{}, ErrMalformed
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	h, found := i.take(req.Nonce)
	invite, err := i.validInvite()
	if err != nil {
		return proof{}, err
	}
	self, err := i.self()
	if err != nil {
		return proof{}, err
	}
	// A rename or a new key since the hello leaves the joiner with a transcript
	// that names a machine this one no longer is.
	if !found || self.ID != h.inviter.ID || self.Name != h.inviter.Name || !self.Key.Public.Equal(h.inviter.Key) {
		return proof{}, ErrStartAgain
	}
	t := transcript(i.fingerprint, h.joiner, h.inviter)
	if !req.proves(invite.Code, asJoiner, h.joiner.Key, t) {
		return proof{}, i.countTry(invite.ID)
	}
	if err := i.admit(invite, self, h); err != nil {
		return proof{}, err
	}
	return prove(invite.Code, asInviter, self.Key, t), nil
}

// countTry saves the try before its caller answers, so hanging up saves no one a
// try. A try that could not be saved is not answered as a wrong proof.
func (i *Inviter) countTry(id string) error {
	if err := i.store.ChangeInvite(id, Invite.afterWrongProof); err != nil {
		return fmt.Errorf("count a wrong proof: %w", err)
	}
	slog.Warn("a machine tried to join with a wrong proof")
	return ErrWrongProof
}

// admit holds a machine that proved it has the code to the rules of a pair, then
// saves it. A refusal leaves the invite as it is, so the owner can put right what
// was refused and use the same command again.
func (i *Inviter) admit(invite Invite, self Self, h pendingHello) error {
	switch {
	case h.version != self.Version:
		return &versionError{inviter: self.Version}
	case h.joiner.ID == self.ID:
		return ErrSameMachine
	case sameName(h.joiner.Name, self.Name):
		return ErrSameName
	case h.joiner.Key.Equal(self.Key.Public):
		if err := i.store.Rekey(h.joiner.Key); err != nil {
			slog.Error("a machine with this one's key could not join: no new key was made", "name", h.joiner.Name, "error", err)
			return ErrSameKey
		}
		return ErrStartAgain
	}
	known, err := i.store.Peers()
	if err != nil {
		return fmt.Errorf("read the known machines: %w", err)
	}
	p := Peer{ID: h.joiner.ID, Name: h.joiner.Name, Key: h.joiner.Key, PairedAt: i.now()}
	switch spent, named := clash(known, p); {
	case spent:
		return ErrSpentThere
	case named:
		return ErrKnownThere
	}
	if err := i.store.Admit(invite.ID, p, self.Key.Public); err != nil {
		return fmt.Errorf("save a machine that joined: %w", err)
	}
	if err := i.store.Announce(p); err != nil {
		return fmt.Errorf("announce a machine that joined: %w", err)
	}
	slog.Info("a machine joined", "name", p.Name, "id", p.ID)
	return nil
}
