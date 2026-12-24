package pairing

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/keys"
)

func TestHelloChangesNothing(t *testing.T) {
	w := newWorld(t)
	before := *w.store.invite
	for range 3 {
		w.hand(machine(t, "laptop")).sayHello()
	}
	if wrote := w.store.wrote(); len(wrote) != 0 {
		t.Errorf("a hello wrote %v", wrote)
	}
	if *w.store.invite != before {
		t.Error("a hello changed the invite")
	}
}

// TestHelloTellsOnlyWhoThisMachineIs holds the whole answer, headers included, to
// the four values of the protocol, whatever the other machine claims to be.
func TestHelloTellsOnlyWhoThisMachineIs(t *testing.T) {
	w := newWorld(t)
	w.store.self.Version = 7
	w.store.peers = []Peer{{ID: "01JDESK", Name: "desk", Key: fixedKey(6).Public}}
	copied := w.store.self
	old := machine(t, "laptop")
	known := machine(t, "desk")
	nonces := map[string]bool{}
	for _, self := range []Self{old, known, copied} {
		status, header, raw := w.post(HelloPath, mustJSON(w.hand(self).hello))
		var got map[string]any
		if err := json.Unmarshal(raw, &got); err != nil || status != http.StatusOK {
			t.Fatalf("hello = %d %s, %v", status, raw, err)
		}
		nonces[fmt.Sprint(got["nonce"])] = true
		delete(got, "nonce")
		want := map[string]any{}
		_ = json.Unmarshal(mustJSON(map[string]any{"id": w.store.self.ID, "name": "zen", "key": w.store.self.Key.Public}), &want)
		if !maps.Equal(got, want) {
			t.Errorf("hello as %s answered %v, want %v and a nonce", self.Name, got, want)
		}
		if names := slices.Sorted(maps.Keys(header)); !slices.Equal(names, []string{"Content-Length", "Content-Type", "Date"}) {
			t.Errorf("hello answered the headers %v", names)
		}
	}
	if len(nonces) != 3 {
		t.Errorf("three hellos gave %d nonces, want a new one each", len(nonces))
	}
}

// TestWithoutAValidInviteEveryAnswerIsTheSame pins that a stranger cannot tell a
// used code from an expired one, or from none, or who this machine is.
func TestWithoutAValidInviteEveryAnswerIsTheSame(t *testing.T) {
	for name, setup := range map[string]func(*world){
		"none":    func(w *world) { w.store.invite = nil },
		"expired": func(w *world) { w.clock.add(Life) },
		"spent":   func(w *world) { w.store.invite.Tries = MaxTries },
	} {
		w := newWorld(t)
		h := w.hand(machine(t, "laptop"))
		h.sayHello()
		setup(w)
		for path, body := range map[string][]byte{HelloPath: mustJSON(h.hello), ProvePath: h.request(w.code, w.to.Fingerprint)} {
			status, _, raw := w.post(path, body)
			if status != http.StatusForbidden || string(raw) != `{"refused":"no_invite"}` {
				t.Errorf("%s: %s = %d %s, want 403 and no_invite alone", name, path, status, raw)
			}
		}
		w.nobodyJoined(nil)
	}
}

func TestOtherMethodsAndPathsAreNotServed(t *testing.T) {
	w := newWorld(t)
	for _, tc := range []struct {
		method, path string
		want         int
	}{{"GET", HelloPath, 405}, {"PUT", ProvePath, 405}, {"POST", "/v1/join/", 404}, {"POST", "/", 404}} {
		rec := httptest.NewRecorder()
		w.inviter.Handler().ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, nil))
		if rec.Code != tc.want {
			t.Errorf("%s %s = %d, want %d", tc.method, tc.path, rec.Code, tc.want)
		}
	}
	if w.store.touched() != 0 {
		t.Error("a request outside the protocol reached the store")
	}
}

type unread struct{ t *testing.T }

func (u unread) Read([]byte) (int, error) {
	u.t.Error("the body of a request with a length over the bound was read")
	return 0, io.EOF
}

// TestBadBodiesAreRefusedEarly pins that a body that is not a message never
// reaches the store, so it costs no try and no read of the database.
func TestBadBodiesAreRefusedEarly(t *testing.T) {
	w := newWorld(t)
	h := w.hand(machine(t, "laptop"))
	h.sayHello()
	bodies := map[string][]byte{HelloPath: mustJSON(h.hello), ProvePath: h.request(w.code, w.to.Fingerprint)}
	before := w.store.touched()

	for path, good := range bodies {
		long := append(bytes.Repeat([]byte{' '}, maxBody), good...)
		for _, tc := range []struct {
			name   string
			body   io.Reader
			length int64
			want   string
		}{
			{"oversized by its header", unread{t}, maxBody + 1, "413 too_large"},
			{"oversized without a length", bytes.NewReader(long), -1, "413 too_large"},
			{"truncated", bytes.NewReader(good[:len(good)/2]), int64(len(good) / 2), "400 malformed"},
			{"cut off", io.MultiReader(bytes.NewReader(good[:9]), errReader{}), int64(len(good)), "400 malformed"},
			{"two messages", bytes.NewReader(slices.Concat(good, good)), -1, "400 malformed"},
			{"empty", strings.NewReader(""), 0, "400 malformed"},
			{"not json", strings.NewReader("\x00\xff\x1b[2J"), -1, "400 malformed"},
			{"another type", strings.NewReader(`["laptop"]`), -1, "400 malformed"},
			{"null", strings.NewReader("null"), -1, "400 malformed"},
			{"an empty object", strings.NewReader("{}"), -1, "400 malformed"},
			{"deeply nested", strings.NewReader(strings.Repeat("[", maxBody)), -1, "400 malformed"},
		} {
			r := httptest.NewRequest(http.MethodPost, path, tc.body)
			r.ContentLength = tc.length
			rec := httptest.NewRecorder()
			w.inviter.Handler().ServeHTTP(rec, r)
			if got := fmt.Sprintf("%d %s", rec.Code, refusedWord(t, rec.Body.Bytes())); got != tc.want {
				t.Errorf("%s %s = %s, want %s", path, tc.name, got, tc.want)
			}
		}
	}
	for field, size := range map[string][]int{"nonce": {0, 31, 33}, "mac": {0, 31, 33}, "signature": {0, 63, 65}} {
		for _, n := range size {
			var m map[string]any
			if err := json.Unmarshal(bodies[ProvePath], &m); err != nil {
				t.Fatal(err)
			}
			m[field] = make([]byte, n)
			if got := h.prove(mustJSON(m)); got != "malformed" {
				t.Errorf("a %s of %d bytes = %q, want malformed", field, n, got)
			}
		}
	}
	if got := w.store.touched(); got != before {
		t.Errorf("the store was asked %d times for bodies that are no message", got-before)
	}
	// None of them used up the hello.
	if got := h.prove(bodies[ProvePath]); got != "" {
		t.Errorf("the right proof afterwards was refused with %q", got)
	}
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

// badGreetings is every way an id, a name, a key or a nonce can be wrong.
func badGreetings(good greeting) map[string]greeting {
	out := map[string]greeting{}
	for i, text := range []string{
		"", strings.Repeat("a", maxText+1), "two\nlines", "\x1b[2Jzen", "nul\x00", "del\x7f", "c1\u009b", "\xff",
		"turned\u202e", "zero\u200bwidth", "a b", "a/b", "-rf", ".hidden", "$(reboot)", "`x`", "zeñ",
	} {
		id, name := good, good
		id.ID, name.Name = text, text
		out[fmt.Sprintf("id %d", i)], out[fmt.Sprintf("name %d", i)] = id, name
	}
	for _, n := range []int{0, 31, 33} {
		key, nonce := good, good
		key.Key, nonce.Nonce = make([]byte, n), make([]byte, n)
		out[fmt.Sprintf("key of %d", n)], out[fmt.Sprintf("nonce of %d", n)] = key, nonce
	}
	return out
}

func TestWhatTheOtherSideSaysIsChecked(t *testing.T) {
	t.Run("by the inviter", func(t *testing.T) {
		w := newWorld(t)
		good := w.hand(machine(t, "laptop")).hello
		cases := badGreetings(good)
		for _, version := range []int{0, -1} {
			g := good
			g.Version = version
			cases[fmt.Sprint("version ", version)] = g
		}
		for name, g := range cases {
			status, _, raw := w.post(HelloPath, mustJSON(g))
			if status != http.StatusBadRequest || string(raw) != `{"refused":"malformed"}` {
				t.Errorf("%s = %d %s, want malformed alone", name, status, raw)
			}
		}
		if w.store.touched() != 0 || len(w.inviter.pending) != 0 {
			t.Error("a malformed hello was kept or reached the store")
		}
		good.Name = strings.Repeat("a", maxText)
		if status, _, raw := w.post(HelloPath, mustJSON(good)); status != http.StatusOK {
			t.Errorf("the longest name = %d %s", status, raw)
		}
	})
	t.Run("by the joiner", func(t *testing.T) {
		good := greetingOf(machine(t, "zen"), bytes.Repeat([]byte{1}, nonceSize))
		for name, g := range badGreetings(good) {
			f := newFake(t, func(rw http.ResponseWriter, _ *http.Request) { writeAnswer(rw, http.StatusOK, g) })
			laptop := joinerStore(machine(t, "laptop"))
			_, err := f.join(laptop)
			if err == nil || err.Error() != ErrBadAnswer.Error() {
				t.Errorf("%s: err = %v, want ErrBadAnswer and nothing of the answer", name, err)
			}
			if f.requests.Load() != 1 || len(laptop.peers) != 0 {
				t.Errorf("%s: %d requests and %d peers, want to stop after the hello", name, f.requests.Load(), len(laptop.peers))
			}
		}
	})
}

// fake is whatever answers at the address of an invitation.
type fake struct {
	t        *testing.T
	to       Invitation
	requests atomic.Int32
}

func newFake(t *testing.T, h http.HandlerFunc) *fake {
	t.Helper()
	f := &fake{t: t}
	cert, pair := certificate(t)
	srv := serveTLS(t, pair, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.requests.Add(1)
		h(w, r)
	}))
	f.to = Invitation{Address: srv.Listener.Addr().String(), Fingerprint: keys.Fingerprint(cert.DER), Code: NewInvite(start).Code}
	return f
}

func (f *fake) join(s *store) (Peer, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	return Join(ctx, s, time.Now, f.to)
}

// TestTheJoinerSavesNothingWithoutAProof answers as a machine that holds the
// certificate but not the code or not its key.
func TestTheJoinerSavesNothingWithoutAProof(t *testing.T) {
	zen, laptop := machine(t, "zen"), machine(t, "laptop")
	for name, answerTo := range map[string]func(code Code, got proveRequest, sum [32]byte) proof{
		"the joiner's own proof": func(_ Code, got proveRequest, _ [32]byte) proof { return got.proof },
		"the joiner's half with a good signature": func(code Code, got proveRequest, sum [32]byte) proof {
			return proof{MAC: got.MAC, Signature: prove(code, asInviter, zen.Key, sum).Signature}
		},
		"another code": func(code Code, _ proveRequest, sum [32]byte) proof {
			code[0] ^= 1
			return prove(code, asInviter, zen.Key, sum)
		},
		"another key": func(code Code, _ proveRequest, sum [32]byte) proof {
			return prove(code, asInviter, fixedKey(6), sum)
		},
		"nothing": func(Code, proveRequest, [32]byte) proof { return proof{} },
	} {
		var f *fake
		var said greeting
		mine := greetingOf(zen, bytes.Repeat([]byte{1}, nonceSize))
		f = newFake(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == HelloPath {
				_ = json.NewDecoder(r.Body).Decode(&said)
				writeAnswer(w, http.StatusOK, mine)
				return
			}
			var got proveRequest
			_ = json.NewDecoder(r.Body).Decode(&got)
			joiner, _ := said.party()
			inviter, _ := mine.party()
			writeAnswer(w, http.StatusOK, answerTo(f.to.Code, got, transcript(f.to.Fingerprint, joiner, inviter)))
		})
		s := joinerStore(laptop)
		if _, err := f.join(s); !errors.Is(err, ErrUnproven) {
			t.Errorf("%s: err = %v, want ErrUnproven", name, err)
		}
		if len(s.peers) != 0 {
			t.Errorf("%s: the joiner saved %v", name, s.peers)
		}
	}
}

func TestAnswersThatAreNoneEndTheJoin(t *testing.T) {
	var elsewhere atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { elsewhere.Add(1) }))
	t.Cleanup(other.Close)
	for name, h := range map[string]http.HandlerFunc{
		"garbage":         func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("\x1b[2J<html>")) },
		"nothing":         func(http.ResponseWriter, *http.Request) {},
		"garbage refusal": func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "\x1b[2J", http.StatusBadGateway) },
		"unknown refusal": func(w http.ResponseWriter, _ *http.Request) { writeAnswer(w, 403, refusalBody{Refused: "\x1b[2J"}) },
		"oversized": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write(slices.Concat(mustJSON(greetingOf(machine(t, "zen"), make([]byte, nonceSize))), bytes.Repeat([]byte{' '}, maxBody)))
		},
		"cut off": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "4000")
			_, _ = w.Write([]byte(`{"id":`))
		},
		"a redirect": func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
		},
	} {
		f := newFake(t, h)
		if _, err := f.join(joinerStore(machine(t, "laptop"))); err == nil || err.Error() != ErrBadAnswer.Error() {
			t.Errorf("%s: err = %v, want ErrBadAnswer alone", name, err)
		}
	}
	if elsewhere.Load() != 0 {
		t.Error("the joiner followed a redirect away from the pinned certificate")
	}
}

// TestALongAnswerIsNotReadToItsEnd sends one byte more than an answer may have and
// never ends it, so a joiner that waits for the rest is still waiting when its
// time is over.
func TestALongAnswerIsNotReadToItsEnd(t *testing.T) {
	f := newFake(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(make([]byte, maxBody+1))
		_ = http.NewResponseController(w).Flush()
		<-r.Context().Done()
	})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	_, err := Join(ctx, joinerStore(machine(t, "laptop")), time.Now, f.to)
	if err == nil || err.Error() != ErrBadAnswer.Error() {
		t.Errorf("err = %v, want ErrBadAnswer alone", err)
	}
	if ctx.Err() != nil {
		t.Error("the joiner read on until its time was over")
	}
}

// TestABadAnswerToAProofSaysTheJoinMayStand pins that a joiner that sent its proof
// never reads as if nothing happened there.
func TestABadAnswerToAProofSaysTheJoinMayStand(t *testing.T) {
	for _, body := range []string{"garbage", `{"refused":"internal"}`} {
		mine := greetingOf(machine(t, "zen"), make([]byte, nonceSize))
		f := newFake(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == HelloPath {
				writeAnswer(w, http.StatusOK, mine)
				return
			}
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, body)
		})
		if _, err := f.join(joinerStore(machine(t, "laptop"))); !errors.Is(err, ErrUnfinished) {
			t.Errorf("after %s: err = %v, want ErrUnfinished", body, err)
		}
	}
}

// TestTheProofIsNotSentToAnotherCertificate changes the certificate between the
// two requests, which the server makes the joiner send over two connections.
func TestTheProofIsNotSentToAnotherCertificate(t *testing.T) {
	cert, first := certificate(t)
	_, second := certificate(t)
	var requests, handshakes atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.Header().Set("Connection", "close")
		writeAnswer(w, http.StatusOK, greetingOf(machine(t, "zen"), make([]byte, nonceSize)))
	}))
	srv.Config.ErrorLog = slog.NewLogLogger(slog.DiscardHandler, slog.LevelInfo)
	srv.TLS = &tls.Config{
		Certificates: []tls.Certificate{first},
		GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
			if handshakes.Add(1) == 1 {
				return &tls.Config{Certificates: []tls.Certificate{first}}, nil
			}
			return &tls.Config{Certificates: []tls.Certificate{second}}, nil
		},
	}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	to := Invitation{Address: srv.Listener.Addr().String(), Fingerprint: keys.Fingerprint(cert.DER), Code: NewInvite(start).Code}
	_, err := Join(context.Background(), joinerStore(machine(t, "laptop")), time.Now, to)
	if !errors.Is(err, ErrOtherCertificate) || errors.Is(err, ErrUnfinished) {
		t.Errorf("err = %v, want ErrOtherCertificate alone", err)
	}
	if handshakes.Load() != 2 || requests.Load() != 1 {
		t.Errorf("%d handshakes and %d requests, want 2 and the hello alone", handshakes.Load(), requests.Load())
	}
}

// TestTheWireIsPinned holds what a machine of another build must send and read.
func TestTheWireIsPinned(t *testing.T) {
	if HelloPath != "/v1/join/hello" || ProvePath != "/v1/join/prove" {
		t.Errorf("paths = %s, %s", HelloPath, ProvePath)
	}
	p := proof{MAC: []byte{3}, Signature: []byte{4}}
	for want, message := range map[string]any{
		`{"id":"01J","name":"zen","key":"AQ==","nonce":"Ag==","version":1}`: greeting{ID: "01J", Name: "zen", Key: []byte{1}, Nonce: []byte{2}, Version: 1},
		`{"nonce":"Ag==","mac":"Aw==","signature":"BA=="}`:                  proveRequest{Nonce: []byte{2}, proof: p},
		`{"mac":"Aw==","signature":"BA=="}`:                                 p,
		`{"refused":"version","version":2}`:                                 refusalBody{Refused: "version", Version: 2},
	} {
		if got := string(mustJSON(message)); got != want {
			t.Errorf("message = %s, want %s", got, want)
		}
	}
	for word, err := range map[string]error{
		"malformed": ErrMalformed, "too_large": ErrTooLarge, "no_invite": ErrNoInvite, "wrong_proof": ErrWrongProof,
		"start_again": ErrStartAgain, "version": ErrVersion, "same_machine": ErrSameMachine, "same_name": ErrSameName,
		"same_key": ErrSameKey, "known": ErrKnownThere, "spent": ErrSpentThere,
	} {
		f := newFake(t, func(w http.ResponseWriter, _ *http.Request) { writeAnswer(w, 403, refusalBody{Refused: word}) })
		if _, got := f.join(joinerStore(machine(t, "laptop"))); got == nil || got.Error() != err.Error() {
			t.Errorf("a refusal with %q reads as %v, want %v", word, got, err)
		}
		if got := reasonOf(fmt.Errorf("wrapped: %w", err)); got != word {
			t.Errorf("%v is sent as %q, want %q", err, got, word)
		}
	}
}

// recorder keeps the bytes a client sent on the wire.
type recorder struct {
	net.Conn
	mu  *sync.Mutex
	got *bytes.Buffer
}

func (r recorder) Read(p []byte) (int, error) {
	n, err := r.Conn.Read(p)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.got.Write(p[:n])
	return n, err
}

// TestNothingIsSentBeforeTheCertificateMatched listens on the wire, under TLS,
// and on the plain side of it. A joiner that meets another certificate has sent
// its half of a handshake and no request.
func TestNothingIsSentBeforeTheCertificateMatched(t *testing.T) {
	_, pair := certificate(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	var mu sync.Mutex
	var wire bytes.Buffer
	plain := make(chan int, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			plain <- -1
			return
		}
		defer func() { _ = conn.Close() }()
		_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
		inside := tls.Server(recorder{conn, &mu, &wire}, &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{pair}})
		n, _ := bufio.NewReader(inside).Read(make([]byte, 1))
		plain <- n
	}()
	laptop := joinerStore(machine(t, "laptop"))
	to := Invitation{Address: ln.Addr().String(), Fingerprint: keys.Fingerprint([]byte("another")), Code: NewInvite(start).Code}
	if _, err := Join(context.Background(), laptop, time.Now, to); err == nil || err.Error() != ErrOtherCertificate.Error() {
		t.Errorf("err = %v, want ErrOtherCertificate", err)
	}
	if n := <-plain; n != 0 {
		t.Errorf("%d bytes were sent inside the connection", n)
	}
	mu.Lock()
	defer mu.Unlock()
	if wire.Len() == 0 {
		t.Fatal("nothing was recorded, so the test proves nothing")
	}
	for _, said := range []string{laptop.self.ID, laptop.self.Name, string(laptop.self.Key.Public), HelloPath} {
		if bytes.Contains(wire.Bytes(), []byte(said)) {
			t.Errorf("%q was sent in the clear", said)
		}
	}
	if len(laptop.peers) != 0 {
		t.Error("the joiner saved a machine")
	}
}

// TestTheJoinerUsesNoProxy reads the field, because no join on loopback can show
// the difference: Go never sends a loopback address to a proxy. A proxy would be
// told the other machine's address before the certificate is checked.
func TestTheJoinerUsesNoProxy(t *testing.T) {
	transport, ok := pinnedClient(keys.Fingerprint([]byte("abc"))).Transport.(*http.Transport)
	if !ok || transport.Proxy != nil {
		t.Error("the joiner's client may ask a proxy for the connection")
	}
}

func TestTheJoinerRefusesOlderTLS(t *testing.T) {
	cert, pair := certificate(t)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("a request was sent over TLS 1.2") }))
	srv.TLS = &tls.Config{MaxVersion: tls.VersionTLS12, Certificates: []tls.Certificate{pair}}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	to := Invitation{Address: srv.Listener.Addr().String(), Fingerprint: keys.Fingerprint(cert.DER)}
	if _, err := Join(context.Background(), joinerStore(machine(t, "laptop")), time.Now, to); err == nil {
		t.Error("the join went through")
	}
}

// watcher looks at the store in the moment the answer starts.
type watcher struct {
	*httptest.ResponseRecorder
	tries func() int
	at    int
}

func (w *watcher) WriteHeader(status int) { w.at = w.tries(); w.ResponseRecorder.WriteHeader(status) }

func TestATryIsSavedBeforeTheAnswerStarts(t *testing.T) {
	w := newWorld(t)
	h := w.hand(machine(t, "laptop"))
	h.sayHello()
	rec := &watcher{ResponseRecorder: httptest.NewRecorder(), tries: w.store.tries, at: -2}
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	body := bytes.NewReader(h.request(Code{}, w.to.Fingerprint))
	w.inviter.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, ProvePath, body).WithContext(gone))
	if rec.Code != http.StatusForbidden || rec.at != 1 {
		t.Errorf("answer %d started with %d tries saved, want 403 with 1", rec.Code, rec.at)
	}
}

// TestHangingUpSavesNoTry sends a wrong proof and closes the connection without
// waiting for the answer.
func TestHangingUpSavesNoTry(t *testing.T) {
	w := newWorld(t)
	h := w.hand(machine(t, "laptop"))
	h.sayHello()
	body := h.request(Code{}, w.to.Fingerprint)
	release := make(chan struct{})
	w.around = func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			close(release)
			<-r.Context().Done() // the server saw the client go
			r.Body = io.NopCloser(bytes.NewReader(raw))
			next.ServeHTTP(rw, r)
		})
	}
	conn, err := tls.Dial("tcp", w.to.Address, &tls.Config{InsecureSkipVerify: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fmt.Fprintf(conn, "POST %s HTTP/1.1\r\nHost: zen\r\nContent-Length: %d\r\n\r\n%s", ProvePath, len(body), body); err != nil {
		t.Fatal(err)
	}
	<-release
	_ = conn.Close()
	for deadline := time.Now().Add(10 * time.Second); w.store.tries() != 1; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("tries = %d after the client hung up, want 1", w.store.tries())
		}
	}
}

// TestAStoreThatFailsLetsNobodyIn takes every call away once. The answer says only
// that something failed; the log holds the reason.
func TestAStoreThatFailsLetsNobodyIn(t *testing.T) {
	for _, tc := range []struct {
		op    string
		wrong bool
		want  error
		peers int
	}{
		{"invite", false, ErrFailedThere, 0},
		{"self", false, ErrFailedThere, 0},
		{"change", true, ErrUnfinished, 0},
		{"peers", false, ErrUnfinished, 0},
		{"admit", false, ErrUnfinished, 0},
		{"announce", false, ErrUnfinished, 1},
	} {
		t.Run(tc.op, func(t *testing.T) {
			w := newWorld(t)
			reason := "disk " + tc.op + " is full"
			w.store.fail[tc.op] = errors.New(reason)
			to := w.to
			if tc.wrong {
				to.Code[0] ^= 1
			}
			laptop := joinerStore(machine(t, "laptop"))
			_, err := w.joinWith(laptop, to)
			if !errors.Is(err, tc.want) || strings.Contains(err.Error(), reason) {
				t.Errorf("err = %v, want %v without the reason", err, tc.want)
			}
			if !strings.Contains(logs.String(), reason) {
				t.Error("the log does not hold the reason")
			}
			if len(laptop.peers) != 0 || len(w.store.peers) != tc.peers {
				t.Errorf("%d peers here and %d there, want 0 and %d", len(laptop.peers), len(w.store.peers), tc.peers)
			}
		})
	}
	t.Run("between the two requests", func(t *testing.T) {
		w := newWorld(t)
		h := w.hand(machine(t, "laptop"))
		h.sayHello()
		w.store.mu.Lock()
		w.store.fail["self"] = errDisk
		w.store.mu.Unlock()
		if got := h.prove(h.request(w.code, w.to.Fingerprint)); got != reasonInternal {
			t.Errorf("refused with %q, want %q", got, reasonInternal)
		}
		w.nobodyJoined(nil)
	})
}

func TestTheJoinersStoreFails(t *testing.T) {
	for op, want := range map[string]struct {
		is       error
		requests int
	}{"self": {errDisk, 0}, "peers": {errDisk, 1}, "save": {ErrUnfinished, 2}} {
		w := newWorld(t)
		laptop := joinerStore(machine(t, "laptop"))
		laptop.fail[op] = errDisk
		_, err := w.join(laptop)
		if !errors.Is(err, want.is) || !errors.Is(err, errDisk) {
			t.Errorf("%s: err = %v, want %v over the disk's", op, err, want.is)
		}
		if len(w.path) != want.requests {
			t.Errorf("%s: %d requests were sent, want %d", op, len(w.path), want.requests)
		}
	}
}

// TestAMachineThatCannotPresentItselfSendsNothing pins that this machine's own
// faults are told here, with the way out, and not as a refusal from there.
func TestAMachineThatCannotPresentItselfSendsNothing(t *testing.T) {
	for name, spoil := range map[string]func(*Self){
		"id":          func(s *Self) { s.ID = "" },
		"name":        func(s *Self) { s.Name = "my laptop" },
		"no key":      func(s *Self) { s.Key = keys.Keypair{} },
		"mixed key":   func(s *Self) { s.Key.Public = fixedKey(6).Public },
		"no version":  func(s *Self) { s.Version = 0 },
		"short trail": func(s *Self) { s.Key.Private = s.Key.Private[:32] },
	} {
		w := newWorld(t)
		laptop := joinerStore(machine(t, "laptop"))
		spoil(&laptop.self)
		_, err := Join(context.Background(), laptop, time.Now, w.to)
		if err == nil || len(w.path) != 0 {
			t.Errorf("%s: err = %v after %d requests, want an error and none", name, err, len(w.path))
		}
		if name == "name" && (err == nil || !strings.Contains(err.Error(), "relevo machine rename")) {
			t.Errorf("the error does not say how to rename: %v", err)
		}
	}
	w := newWorld(t)
	w.store.self.Name = "my server"
	if _, err := w.join(joinerStore(machine(t, "laptop"))); !errors.Is(err, ErrFailedThere) {
		t.Errorf("an inviter with a name that cannot be used answered %v, want ErrFailedThere", err)
	}
}

func TestAnAddressNobodyAnswersIsNamed(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := ln.Addr().String()
	_ = ln.Close()
	to := Invitation{Address: address, Fingerprint: keys.Fingerprint([]byte("abc")), Code: NewInvite(start).Code}
	_, err = Join(context.Background(), joinerStore(machine(t, "laptop")), time.Now, to)
	if err == nil || !strings.Contains(err.Error(), address) || strings.Contains(err.Error(), to.Code.Text()) {
		t.Errorf("err = %v, want it to name %s and not the code", err, address)
	}
}
