package pairing

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/db/dbtest"
	"github.com/fuad-daoud/relevo/internal/keys"
)

// logs holds everything the package logged in this test binary.
var logs lockedBuffer

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestMain(m *testing.M) {
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	watchSteps()
	os.Exit(dbtest.Main(m))
}

var start = time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)

type clock struct {
	mu sync.Mutex
	at time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at = c.at.Add(d)
}

func machine(t *testing.T, name string) Self {
	t.Helper()
	key, err := keys.Generate()
	if err != nil {
		t.Fatal(err)
	}
	return Self{ID: "01J" + strings.ToUpper(name), Name: name, Key: key, Version: 1}
}

// store is both stores. fail names methods that return an error, ops lists the
// methods that were called, writes first to last included.
type store struct {
	mu        sync.Mutex
	self      Self
	invite    *Invite
	peers     []Peer
	announced []Peer
	newKey    *keys.Keypair
	fail      map[string]error
	ops       []string
	// apart keeps names and keys where Announce writes them, not where Admit
	// does, so a peer that was never announced has neither.
	apart bool
}

var errDisk = errors.New("disk is full")

func (s *store) begin(op string) (func(), error) {
	s.mu.Lock()
	s.ops = append(s.ops, op)
	return s.mu.Unlock, s.fail[op]
}

func (s *store) Self() (Self, error) {
	done, err := s.begin("self")
	defer done()
	return s.self, err
}

func (s *store) Invite() (Invite, bool, error) {
	done, err := s.begin("invite")
	defer done()
	if err != nil || s.invite == nil {
		return Invite{}, false, err
	}
	return *s.invite, true, nil
}

func (s *store) ChangeInvite(id string, change func(Invite) (Invite, bool)) error {
	done, err := s.begin("change")
	defer done()
	if err != nil {
		return err
	}
	if s.invite == nil || s.invite.ID != id {
		return ErrNoInvite
	}
	if v, keep := change(*s.invite); keep {
		s.invite = &v
	} else {
		s.invite = nil
	}
	return nil
}

func (s *store) Peers() ([]Peer, error) {
	done, err := s.begin("peers")
	defer done()
	known := append([]Peer(nil), s.peers...)
	if !s.apart {
		return known, err
	}
	for i := range known {
		known[i].Name, known[i].Key = "", nil
		for _, a := range s.announced {
			if a.ID == known[i].ID {
				known[i].Name, known[i].Key = a.Name, a.Key
			}
		}
	}
	return known, err
}

func (s *store) save(p Peer) {
	for i, k := range s.peers {
		if k.ID == p.ID {
			s.peers[i] = p
			return
		}
	}
	s.peers = append(s.peers, p)
}

func (s *store) Admit(id string, p Peer, signer ed25519.PublicKey) error {
	done, err := s.begin("admit")
	defer done()
	if err != nil {
		return err
	}
	if s.invite == nil || s.invite.ID != id {
		return ErrNoInvite
	}
	if !s.self.Key.Public.Equal(signer) {
		return ErrStartAgain
	}
	s.invite = nil
	s.save(p)
	return nil
}

func (s *store) Announce(p Peer) error {
	done, err := s.begin("announce")
	defer done()
	if err == nil {
		s.announced = append(s.announced, p)
	}
	return err
}

func (s *store) Rekey(ed25519.PublicKey) error {
	done, err := s.begin("rekey")
	defer done()
	if err == nil {
		s.self.Key = *s.newKey
	}
	return err
}

func (s *store) SavePeer(p Peer, _ ed25519.PublicKey) error {
	done, err := s.begin("save")
	defer done()
	if err == nil {
		s.save(p)
	}
	return err
}

func (s *store) tries() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.invite == nil {
		return -1
	}
	return s.invite.Tries
}

func (s *store) wrote() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, op := range s.ops {
		if op != "self" && op != "invite" && op != "peers" {
			out = append(out, op)
		}
	}
	return out
}

func (s *store) touched() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.ops)
}

func (s *store) peerList() []Peer {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Peer(nil), s.peers...)
}

// world is an inviter listening on loopback, with one valid invite.
type world struct {
	t       *testing.T
	clock   *clock
	store   *store
	inviter *Inviter
	code    Code
	to      Invitation
	url     string

	mu sync.Mutex
	// around, when set, sits between the wire and the inviter.
	around func(next http.Handler) http.Handler
	// seen is every body and status that left the inviter, and texts what the
	// joiner would have printed.
	seen  []answer
	texts []string
	path  []string
	// joined is the key of every machine that joined with the real joiner.
	joined []keys.Keypair
}

type answer struct {
	status int
	body   []byte
}

type tee struct {
	http.ResponseWriter
	got *answer
}

func (w tee) WriteHeader(status int) { w.got.status = status; w.ResponseWriter.WriteHeader(status) }
func (w tee) Write(p []byte) (int, error) {
	w.got.body = append(w.got.body, p...)
	return w.ResponseWriter.Write(p)
}

func newWorld(t *testing.T) *world {
	t.Helper()
	w := &world{t: t, clock: &clock{at: start}}
	invite := NewInvite(start)
	w.code = invite.Code
	w.store = &store{self: machine(t, "zen"), invite: &invite, fail: map[string]error{}}
	cert, pair := certificate(t)
	var err error
	w.inviter, err = NewInviter(w.store, keys.Fingerprint(cert.DER), w.clock.now)
	if err != nil {
		t.Fatal(err)
	}
	srv := serveTLS(t, pair, http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		next := w.inviter.Handler()
		w.mu.Lock()
		if w.around != nil {
			next = w.around(next)
		}
		w.path = append(w.path, r.URL.Path)
		w.mu.Unlock()
		var got answer
		next.ServeHTTP(tee{rw, &got}, r)
		w.mu.Lock()
		defer w.mu.Unlock()
		w.seen = append(w.seen, got)
	}))
	w.url = srv.URL
	w.to = Invitation{Address: srv.Listener.Addr().String(), Fingerprint: keys.Fingerprint(cert.DER), Code: w.code}
	firstKey := w.store.self.Key
	t.Cleanup(func() {
		srv.Close() // waits for the handlers, so every answer is in seen
		w.noSecretLeft(w.store.self.Key, firstKey)
	})
	return w
}

func certificate(t *testing.T) (keys.Certificate, tls.Certificate) {
	t.Helper()
	cert, err := keys.SelfSigned(nil, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	pair, err := tls.X509KeyPair(cert.CertPEM, cert.KeyPEM)
	if err != nil {
		t.Fatal(err)
	}
	return cert, pair
}

func serveTLS(t *testing.T, pair tls.Certificate, h http.Handler) *httptest.Server {
	t.Helper()
	srv := httptest.NewUnstartedServer(h)
	srv.TLS = &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{pair}}
	srv.Config.ErrorLog = slog.NewLogLogger(slog.DiscardHandler, slog.LevelInfo)
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv
}

// spellings is secret in each form a log or an answer could hold it in.
func spellings(secret []byte) []string {
	var each []string
	for _, b := range secret {
		each = append(each, strconv.Itoa(int(b)))
	}
	return []string{
		string(secret), hex.EncodeToString(secret), codeText.EncodeToString(secret),
		base64.StdEncoding.EncodeToString(secret), strings.Join(each, " "), strings.Join(each, ","),
	}
}

// keySpellings looks for the seed and for the whole private key, because the seed
// is a prefix of it whose base64 and base32 end in other letters.
func keySpellings(k keys.Keypair) []string {
	return append(spellings(k.Private.Seed()), spellings(k.Private)...)
}

func mustJSON(v any) []byte {
	raw, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return raw
}

// noSecretLeft holds every test that uses a world to the same rule: no log line,
// no answer and no error text holds the code or a private key, and no log line or
// refusal holds a proof.
func (w *world) noSecretLeft(private ...keys.Keypair) {
	w.t.Helper()
	w.mu.Lock()
	defer w.mu.Unlock()
	texts := append([]string{logs.String()}, w.texts...)
	proofs := append([]string(nil), texts...)
	for _, a := range w.seen {
		texts = append(texts, string(a.body))
		if a.status != http.StatusOK {
			proofs = append(proofs, string(a.body))
		}
	}
	secrets := spellings(w.code[:])
	for _, k := range append(private, w.joined...) {
		secrets = append(secrets, keySpellings(k)...)
	}
	for _, secret := range secrets {
		for _, text := range texts {
			if strings.Contains(text, secret) {
				w.t.Errorf("a secret is in %q", text)
			}
		}
	}
	for _, text := range proofs {
		if strings.Contains(strings.ToLower(text), "signature") {
			w.t.Errorf("a proof is in %q", text)
		}
	}
}

// join runs the real joiner against the world.
func (w *world) join(s *store) (Peer, error) { return w.joinWith(s, w.to) }

func (w *world) joinWith(s *store, to Invitation) (Peer, error) {
	w.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	w.mu.Lock()
	w.joined = append(w.joined, s.self.Key)
	w.mu.Unlock()
	p, err := Join(ctx, s, w.clock.now, to)
	if err != nil {
		w.mu.Lock()
		w.texts = append(w.texts, err.Error())
		w.mu.Unlock()
		for _, secret := range append(spellings(to.Code[:]), keySpellings(s.self.Key)...) {
			if strings.Contains(err.Error(), secret) {
				w.t.Errorf("a secret is in the error %q", err)
			}
		}
	}
	return p, err
}

func joinerStore(self Self) *store { return &store{self: self, fail: map[string]error{}} }

// hand is a joiner made by hand, for the requests the real one never sends.
type hand struct {
	w     *world
	self  Self
	nonce []byte
	hello greeting
	them  greeting
}

func (w *world) hand(self Self) *hand {
	h := &hand{w: w, self: self, nonce: bytes.Repeat([]byte{7}, nonceSize)}
	h.hello = greetingOf(self, h.nonce)
	h.hello.Version = self.Version
	return h
}

func (w *world) post(path string, body []byte) (int, http.Header, []byte) {
	w.t.Helper()
	client := pinnedClient(w.to.Fingerprint)
	defer client.CloseIdleConnections()
	resp, err := client.Post(w.url+path, "application/json", bytes.NewReader(body))
	if err != nil {
		w.t.Errorf("post %s: %v", path, err)
		return 0, nil, nil
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		w.t.Errorf("read the answer of %s: %v", path, err)
	}
	return resp.StatusCode, resp.Header, raw
}

func (h *hand) sayHello() {
	h.w.t.Helper()
	status, _, raw := h.w.post(HelloPath, mustJSON(h.hello))
	if status != http.StatusOK {
		h.w.t.Fatalf("hello = %d %s", status, raw)
	}
	h.them = greeting{} // decoding over the last answer would change its nonce in place
	if err := json.Unmarshal(raw, &h.them); err != nil {
		h.w.t.Fatal(err)
	}
}

func (h *hand) request(code Code, fingerprint string) []byte {
	joiner, _ := h.hello.party()
	inviter, _ := h.them.party()
	t := transcript(fingerprint, joiner, inviter)
	return mustJSON(proveRequest{Nonce: h.them.Nonce, proof: prove(code, asJoiner, h.self.Key, t)})
}

// prove sends body and returns the word the inviter refused with, or "".
func (h *hand) prove(body []byte) string {
	h.w.t.Helper()
	status, _, raw := h.w.post(ProvePath, body)
	if status == http.StatusOK {
		return ""
	}
	return refusedWord(h.w.t, raw)
}

func refusedWord(t *testing.T, raw []byte) string {
	t.Helper()
	var r refusalBody
	if err := json.Unmarshal(raw, &r); err != nil || r.Refused == "" {
		t.Errorf("refusal %q does not read: %v", raw, err)
	}
	return r.Refused
}

func samePeer(a, b Peer) bool {
	return a.ID == b.ID && a.Name == b.Name && bytes.Equal(a.Key, b.Key) && a.Address == b.Address &&
		a.Fingerprint == b.Fingerprint && a.Dials == b.Dials && a.PairedAt.Equal(b.PairedAt)
}

func fixedKey(seed byte) keys.Keypair {
	private := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{seed}, ed25519.SeedSize))
	return keys.Keypair{Private: private, Public: private.Public().(ed25519.PublicKey)}
}
