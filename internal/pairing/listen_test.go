package pairing

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/changes"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/keys"
	"github.com/fuad-daoud/relevo/internal/remote"
	"github.com/fuad-daoud/relevo/internal/remote/client"
)

// caller sends requests to a listener, signed as it is told, over connections it keeps.
type caller struct {
	t        *testing.T
	to       Invitation
	client   *http.Client
	key      keys.Keypair
	audience string
	at       time.Time
	nonce    string
	// header changes the headers after they were signed.
	header func(http.Header)
	reused bool
}

func (h *home) caller(to Invitation, key keys.Keypair) *caller {
	c := &caller{t: h.t, to: to, client: pinnedClient(to.Fingerprint), key: key, audience: Audience(h.self().ID)}
	h.t.Cleanup(c.client.CloseIdleConnections)
	return c
}

func (c *caller) send(method, path string, body []byte) (int, string) {
	c.t.Helper()
	trace := &httptrace.ClientTrace{GotConn: func(i httptrace.GotConnInfo) { c.reused = i.Reused }}
	req, err := http.NewRequestWithContext(httptrace.WithClientTrace(c.t.Context(), trace), method, "https://"+c.to.Address+path, bytes.NewReader(body))
	if err != nil {
		c.t.Fatal(err)
	}
	if c.key.Private != nil {
		nonce, at := c.nonce, c.at
		if nonce == "" {
			if nonce, err = remote.NewNonce(); err != nil {
				c.t.Fatal(err)
			}
		}
		if at.IsZero() {
			at = time.Now()
		}
		sum := sha256.Sum256(body)
		req.Header = remote.Sign(c.key, c.audience, method, path, sum[:], at, nonce)
	}
	if c.header != nil {
		c.header(req.Header)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		c.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		c.t.Fatal(err)
	}
	return resp.StatusCode, string(raw)
}

const unknownAnswer = `{"error":"not_enrolled","message":"not a paired machine"}`

func (c *caller) requireUnknown(what string) {
	c.t.Helper()
	if status, body := c.send(http.MethodGet, "/v1/sync?x=1", nil); status != http.StatusUnauthorized || body != unknownAnswer {
		c.t.Errorf("%s: %d %s, want the answer every stranger gets", what, status, body)
	}
}

// TestUnpairedMachineGets401Everywhere asks for paths that are there, will be there and are
// not, signed and not, while an invite is valid. All get one answer, the paths of joining
// with another method among them. The paired machine is told that there is nothing.
func TestUnpairedMachineGets401Everywhere(t *testing.T) {
	zen, laptop := newHome(t, "zen"), newHome(t, "laptop")
	pair(t, zen, laptop)
	to := zen.offer()
	nobody, stranger := zen.caller(to, keys.Keypair{}), zen.caller(to, machine(t, "stranger").Key)
	paired := zen.caller(to, laptop.self().Key)
	for _, path := range []string{"/", "/v1/sync", "/v1/whoami", "/v1/join", "/v1/join/hello", "/v1/join/prove", "/v1/join/hello/", "/v1/join/../sync", "/v1/file/abc?x=1"} {
		for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodDelete} {
			if method == http.MethodPost && (path == HelloPath || path == ProvePath) {
				continue
			}
			for who, c := range map[string]*caller{"nobody": nobody, "a stranger": stranger} {
				if status, body := c.send(method, path, []byte("x")); status != http.StatusUnauthorized || body != unknownAnswer {
					t.Errorf("%s %s by %s = %d %s", method, path, who, status, body)
				}
			}
			if status, _ := paired.send(method, path, []byte("x")); status != http.StatusNotFound {
				t.Errorf("%s %s by a paired machine = %d, want 404", method, path, status)
			}
		}
	}
}

// TestServerKeyIsNotAMachineKey pins that the two trusts are apart though the keys are of one
// kind: a client of this host's server is no machine, a paired machine's request to a server is
// none to a machine, and its request to a machine is none to a server.
func TestServerKeyIsNotAMachineKey(t *testing.T) {
	zen, laptop := newHome(t, "zen"), newHome(t, "laptop")
	pair(t, zen, laptop)
	to := zen.offer()
	laptopKey := laptop.self().Key

	client := machine(t, "client").Key
	// As `relevo serve enroll` stores them, in the same database as the peers.
	enrolled := `[{"id":"` + string(remote.IDOf(client.Public)) + `","label":"c","pubkey":"` + keys.MarshalPublic(client.Public, "") + `","enrolled_at":"2026-12-01T08:00:00Z"}]`
	if err := zen.db.KVPut("serve.clients", []byte(enrolled)); err != nil {
		t.Fatal(err)
	}
	zen.caller(to, client).requireUnknown("a client of the server here")
	server := zen.caller(to, laptopKey)
	for _, audience := range []string{"", to.Fingerprint, remote.HostAudience(to.Address), "machine:", zen.self().ID, to.Address, Audience(laptop.self().ID)} {
		server.audience = audience
		server.requireUnknown("a paired machine that signs for " + audience)
	}
	server.audience, server.header = to.Fingerprint, func(h http.Header) { h.Set(remote.HeaderAudience, Audience(zen.self().ID)) }
	server.requireUnknown("a request whose audience was changed on its way")

	nonce, err := remote.NewNonce()
	if err != nil {
		t.Fatal(err)
	}
	signed := remote.Sign(laptopKey, Audience(zen.self().ID), "GET", "/", nil, time.Now(), nonce)
	// The machine can be a client of the server here too.
	lookup := func(remote.ClientID) (ed25519.PublicKey, remote.KeyStatus) { return laptopKey.Public, remote.KeyActive }
	if _, err := remote.Verify(signed, "GET", "/", nil, time.Now(), lookup, nil, []string{to.Fingerprint, remote.HostAudience("zen")}); !errors.Is(err, remote.ErrWrongAudience) {
		t.Errorf("a server takes a request to a machine: %v", err)
	}
}

// TestARemovedMachineIsRefusedOnItsOpenConnection sends on one connection before and after the
// removal, by this machine and by another one.
func TestARemovedMachineIsRefusedOnItsOpenConnection(t *testing.T) {
	for name, remove := range map[string]func(zen *home, id string) error{
		"here": func(zen *home, id string) error { _, err := zen.Remove(id); return err },
		"by another machine": func(zen *home, id string) error {
			return zen.db.Tx(func(t *db.Tx) error { return t.MachineUnpair(start, id) })
		},
	} {
		t.Run(name, func(t *testing.T) {
			zen, laptop := newHome(t, "zen"), newHome(t, "laptop")
			pair(t, zen, laptop)
			c := zen.caller(zen.offer(), laptop.self().Key) // the new invite keeps the listener on
			if status, _ := c.send(http.MethodGet, "/v1/sync", nil); status != http.StatusNotFound {
				t.Fatalf("a paired machine = %d", status)
			}
			if err := remove(zen, laptop.self().ID); err != nil {
				t.Fatal(err)
			}
			c.requireUnknown("a removed machine")
			if !c.reused {
				t.Error("it was another connection")
			}
		})
	}
}

// TestOnlyAPairedMachineReadsHistory pins who comes to the old rounds that are kept here, and
// that nothing else goes the same way. The paired machine reads them with the client that it
// asks a server with.
func TestOnlyAPairedMachineReadsHistory(t *testing.T) {
	zen, laptop := newHome(t, "zen"), newHome(t, "laptop")
	var asked []string
	zen.History = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.URL.RequestURI())
		_, _ = io.WriteString(w, "{}")
	})
	pair(t, zen, laptop)
	to := zen.offer()
	path := remote.HistoryRoundPath("01ROUND", 1, "manifest")
	for who, key := range map[string]keys.Keypair{"nobody": {}, "a stranger": machine(t, "stranger").Key} {
		if status, body := zen.caller(to, key).send(http.MethodGet, path, nil); status != http.StatusUnauthorized || body != unknownAnswer {
			t.Errorf("%s = %d %s", who, status, body)
		}
	}
	entry := remote.ServerEntry{URL: "https://" + to.Address, Fingerprint: to.Fingerprint, Audience: Audience(zen.self().ID)}
	c := client.History{Client: client.New(remote.Servers{"zen": entry}, laptop.self().Key, time.Now)}
	if _, err := c.RoundManifest(t.Context(), "zen", "01ROUND", 1); err != nil {
		t.Errorf("the paired machine: %v", err)
	}
	if rounds, err := c.Unconfirmed(t.Context(), "zen"); err != nil || len(rounds) != 0 {
		t.Errorf("the paired machine: %v, %v", rounds, err)
	}
	if want := []string{path, remote.HistoryPath + "?after="}; !slices.Equal(asked, want) {
		t.Errorf("the history is asked %q, want %q", asked, want)
	}
	if status, _ := zen.caller(to, laptop.self().Key).send(http.MethodGet, remote.HistoryPath+"s", nil); status != http.StatusNotFound || len(asked) != 2 {
		t.Errorf("another path = %d, and the history was asked %q", status, asked)
	}
	if _, err := zen.Remove(laptop.self().ID); err != nil {
		t.Fatal(err)
	}
	var refused *client.HTTPError
	if _, err := c.Unconfirmed(t.Context(), "zen"); !errors.As(err, &refused) || refused.Status != http.StatusUnauthorized || len(asked) != 2 {
		t.Errorf("the removed machine: %v, and the history was asked %q", err, asked)
	}
}

// TestAHalfPairedMachineIsRefused pins one whose join stopped before its key was saved, and one
// that only a third machine trusts.
func TestAHalfPairedMachineIsRefused(t *testing.T) {
	zen := newHome(t, "zen")
	to := zen.offer()
	half, via := machine(t, "half"), machine(t, "via")
	if err := errors.Join(
		zen.db.Private().Tx(func(t *db.Tx) error { return t.PeerPut(db.Peer{Machine: half.ID, PairedAt: start}) }),
		zen.db.Tx(func(t *db.Tx) error {
			return t.MachinePair(start, via.ID, via.Name, keys.MarshalPublic(via.Key.Public, ""))
		}),
	); err != nil {
		t.Fatal(err)
	}
	zen.caller(to, half.Key).requireUnknown("a machine without a key here")
	zen.caller(to, via.Key).requireUnknown("a machine another one trusts")
}

// TestTheListenerStaysBetweenTheInviteAndTheKey stops a join where the invite is used and the
// key of the machine is not saved yet. The request that does both still runs then.
func TestTheListenerStaysBetweenTheInviteAndTheKey(t *testing.T) {
	zen, half := newHome(t, "zen"), machine(t, "half")
	zen.offer()
	zen.halt()
	invite, _, err := zen.Invite()
	if err == nil {
		err = zen.Admit(invite.ID, Peer{ID: half.ID, PairedAt: start}, zen.self().Key.Public)
	}
	if err != nil {
		t.Fatal(err)
	}
	if at, _, err := zen.wanted(); err != nil || at == "" {
		t.Errorf("wanted = %q, %v, want the listener on", at, err)
	}
	if waits, err := zen.Waiting(); err != nil || !waits {
		t.Errorf("Waiting = %t, %v, want the daemon to stay", waits, err)
	}
	if _, err := zen.Remove(half.ID); err != nil {
		t.Fatal(err)
	}
	if at, _, err := zen.wanted(); err != nil || at != "" {
		t.Errorf("wanted after the removal = %q, %v, want the listener off", at, err)
	}
}

// TestListenServesUntilItIsToldToStop runs the listener alone, where a joining machine finds it.
func TestListenServesUntilItIsToldToStop(t *testing.T) {
	zen, laptop := newHome(t, "zen"), newHome(t, "laptop")
	made, err := zen.Offer(OfferOptions{Address: "127.0.0.1"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	ended := make(chan error, 1)
	go func() { ended <- zen.Listen(ctx, "127.0.0.1:0") }()
	to := made.Invitation
	eventually(t, "it listens", func() bool { to.Address = zen.listens(); return to.Address != "" })
	if _, err := laptop.join(to); err != nil {
		t.Errorf("join: %v", err)
	}
	cancel()
	if err := <-ended; err != nil || answers(to.Address) {
		t.Errorf("Listen = %v, want it to have ended and to answer no more", err)
	}
}

// TestARequestThatHangsDoesNotHoldTheListener starts a join and never ends it.
func TestARequestThatHangsDoesNotHoldTheListener(t *testing.T) {
	zen := newHome(t, "zen")
	to := zen.offer()
	conn, err := tls.Dial("tcp", to.Address, pinned(to.Fingerprint))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if _, err := io.WriteString(conn, "POST "+HelloPath+" HTTP/1.1\r\nHost: zen\r\nContent-Length: 100\r\n\r\n{"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond) // until the request is being read
	began := time.Now()
	zen.halt()
	if took := time.Since(began); took < drainTime || took > 2*drainTime {
		t.Errorf("it stopped after %s, want about %s", took, drainTime)
	}
	if _, err := io.ReadAll(conn); err == nil && answers(to.Address) {
		t.Error("the listener is still on")
	}
}

// TestAPairedMachinesRequestIsChecked pins what a signature does not cover alone: the body,
// the time, and that it is used once. Only whoever holds the key is told about the time.
func TestAPairedMachinesRequestIsChecked(t *testing.T) {
	zen, laptop := newHome(t, "zen"), newHome(t, "laptop")
	pair(t, zen, laptop)
	c := zen.caller(zen.offer(), laptop.self().Key)

	c.nonce = "once"
	if status, _ := c.send(http.MethodPost, "/v1/sync", nil); status != http.StatusNotFound {
		t.Fatalf("a right request = %d", status)
	}
	if status, body := c.send(http.MethodPost, "/v1/sync", nil); status != http.StatusUnauthorized || !strings.Contains(body, `"stale"`) {
		t.Errorf("the same request again = %d %s", status, body)
	}
	c.nonce, c.at = "", time.Now().Add(-remote.MaxClockSkew-time.Minute)
	if status, body := c.send(http.MethodPost, "/v1/sync", nil); status != http.StatusUnauthorized || !strings.Contains(body, `"stale"`) {
		t.Errorf("an old request = %d %s", status, body)
	}
	c.header = func(h http.Header) { h.Set(remote.HeaderTimestamp, "1") }
	c.requireUnknown("an old request that was not signed")
	c.header, c.at = nil, time.Time{}

	if status, _ := c.send(http.MethodPost, "/v1/sync", make([]byte, changes.MaxMessage)); status != http.StatusNotFound {
		t.Errorf("the largest body = %d", status)
	}
	if status, _ := c.send(http.MethodPost, "/v1/sync", make([]byte, changes.MaxMessage+1)); status != http.StatusRequestEntityTooLarge {
		t.Errorf("a larger body = %d", status)
	}
}

// TestAReplayFromAheadIsRefused holds back a request of a machine whose clock is ahead. Its
// time is still good when the window of an ordinary one has passed.
func TestAReplayFromAheadIsRefused(t *testing.T) {
	zen, laptop := newHome(t, "zen"), newHome(t, "laptop")
	pair(t, zen, laptop)
	zen.halt()
	c := clock{at: time.Now()}
	zen.now = c.now
	caller := zen.caller(zen.offer(), laptop.self().Key)
	caller.nonce, caller.at = "once", c.now().Add(remote.MaxClockSkew-time.Second)
	if status, _ := caller.send(http.MethodGet, "/", nil); status != http.StatusNotFound {
		t.Fatalf("a right request = %d", status)
	}
	c.add(remote.MaxClockSkew + time.Second)
	if status, _ := caller.send(http.MethodGet, "/", nil); status != http.StatusUnauthorized {
		t.Errorf("the same request later = %d", status)
	}
}

// TestNothingIsReadForAStranger sends a head that promises a body and never sends it. The
// answer comes at once.
func TestNothingIsReadForAStranger(t *testing.T) {
	zen := newHome(t, "zen")
	to := zen.offer()
	conn, err := tls.Dial("tcp", to.Address, pinned(to.Fingerprint))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if _, err := io.WriteString(conn, "POST /v1/sync HTTP/1.1\r\nHost: zen\r\nContent-Length: 1000\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	answer := make([]byte, 12)
	if _, err := io.ReadFull(conn, answer); err != nil || string(answer) != "HTTP/1.1 401" {
		t.Errorf("answer = %q, %v", answer, err)
	}
}

func TestTheListenerRefusesOlderTLS(t *testing.T) {
	zen := newHome(t, "zen")
	to := zen.offer()
	config := pinned(to.Fingerprint)
	config.MinVersion, config.MaxVersion = tls.VersionTLS12, tls.VersionTLS12
	if conn, err := tls.Dial("tcp", to.Address, config); err == nil {
		_ = conn.Close()
		t.Error("TLS 1.2 is spoken")
	}
}

// TestListenerIsOffBeforeTheFirstInvite follows the daemon's part over the life of a pairing:
// nothing listens before the first invite, the listener is on while one is valid and while a
// machine that connects here is paired, and off again after. It asks for the one address the
// invite named.
func TestListenerIsOffBeforeTheFirstInvite(t *testing.T) {
	zen, laptop := newHome(t, "zen"), newHome(t, "laptop")
	c := clock{at: time.Now()}
	zen.now = c.now
	requireWaiting := func(want bool) {
		t.Helper()
		if waits, err := zen.Waiting(); err != nil || waits != want {
			t.Errorf("Waiting = %t, %v, want %t", waits, err, want)
		}
	}
	if err := zen.Listen(t.Context(), "127.0.0.1:0"); err == nil {
		t.Error("it listens without a certificate")
	}
	zen.run()
	time.Sleep(20 * zen.every)
	if at := zen.listens(); at != "" {
		t.Fatalf("it listens on %s before the first invite", at)
	}
	requireWaiting(false)

	to := zen.offer()
	requireWaiting(true)
	if !slices.Equal(zen.asked, []string{"127.0.0.1:7433"}) {
		t.Errorf("it was told to listen on %v", zen.asked)
	}
	c.add(Life)
	eventually(t, "the listener is off after the invite", func() bool { return !answers(to.Address) })
	requireWaiting(false)
	if _, ok, err := zen.Invite(); err != nil || ok {
		t.Errorf("the code is kept after its time: %t, %v", ok, err)
	}

	pair(t, zen, laptop)
	at := zen.listens()
	c.add(Life)
	time.Sleep(20 * zen.every)
	if !answers(at) {
		t.Error("the listener is off while a machine is paired")
	}
	requireWaiting(true)
	if waits, err := laptop.Waiting(); err != nil || !waits {
		t.Errorf("the machine that joined: Waiting = %t, %v", waits, err)
	}
	laptop.run()
	time.Sleep(20 * laptop.every)
	if laptop.listens() != "" {
		t.Error("the machine that joined listens too")
	}
	if _, err := zen.Remove("laptop"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the listener is off after the last removal", func() bool { return !answers(at) })
	requireWaiting(false)
}

// TestTheListenerIsOffWhenThisMachineOnlyConnectsItself has a machine that invited before, and
// so has a place to listen, be left with one that never connects to it.
func TestTheListenerIsOffWhenThisMachineOnlyConnectsItself(t *testing.T) {
	zen, laptop, desk := newHome(t, "zen"), newHome(t, "laptop"), newHome(t, "desk")
	pair(t, zen, laptop)
	at := zen.listens()
	if _, err := zen.Remove("laptop"); err != nil {
		t.Fatal(err)
	}
	pair(t, desk, zen)
	zen.trusts(desk, true)
	if to, _, err := zen.wanted(); err != nil || to != "" {
		t.Errorf("wanted = %q, %v, want the listener off", to, err)
	}
	eventually(t, "the listener is off", func() bool { return !answers(at) })
	if waits, err := zen.Waiting(); err != nil || !waits {
		t.Errorf("Waiting = %t, %v, want the daemon to stay", waits, err)
	}
}

// TestTheListenerGoesWhereTheLastInviteSays moves it, and ends it with its context.
func TestTheListenerGoesWhereTheLastInviteSays(t *testing.T) {
	zen := newHome(t, "zen")
	first := zen.offer()
	if _, err := zen.Offer(OfferOptions{Address: "zen.example", Listen: ":9000"}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "it listens somewhere else", func() bool { return zen.listens() != first.Address })
	if !slices.Equal(zen.asked, []string{"127.0.0.1:7433", ":9000"}) {
		t.Errorf("it was told to listen on %v", zen.asked)
	}
	if answers(first.Address) {
		t.Error("the first listener is still on")
	}
	second := zen.listens()
	zen.halt()
	if answers(second) {
		t.Error("a listener outlives the daemon")
	}
}

// TestAPlaceThatIsTakenIsToldOnceAndTriedAgain pins a bind that fails for a while.
func TestAPlaceThatIsTakenIsToldOnceAndTriedAgain(t *testing.T) {
	zen := newHome(t, "zen")
	bind, tries := zen.net.listen, 0
	zen.net.listen = func(address string) (net.Listener, error) {
		if tries++; tries < 10 {
			return nil, errors.New("the place is taken")
		}
		return bind(address)
	}
	before := strings.Count(logs.String(), "the place is taken")
	zen.offer()
	if got := strings.Count(logs.String(), "the place is taken") - before; got != 1 {
		t.Errorf("it was told %d times, want once", got)
	}
}

// TestAListenerThatBreaksStartsAgain closes the socket under a listener.
func TestAListenerThatBreaksStartsAgain(t *testing.T) {
	zen := newHome(t, "zen")
	var last net.Listener
	bind := zen.net.listen
	opened := make(chan net.Listener, 8)
	zen.net.listen = func(address string) (net.Listener, error) {
		ln, err := bind(address)
		opened <- ln
		return ln, err
	}
	first := zen.offer()
	last = <-opened
	if err := last.Close(); err != nil {
		t.Fatal(err)
	}
	eventually(t, "another one listens", func() bool { return zen.listens() != first.Address && answers(zen.listens()) })
}

// TestAStoreThatCannotBeReadLetsNobodyThrough closes the stores under the listener.
func TestAStoreThatCannotBeReadLetsNobodyThrough(t *testing.T) {
	zen, laptop := newHome(t, "zen"), newHome(t, "laptop")
	pair(t, zen, laptop)
	c := zen.caller(Invitation{Address: zen.listens(), Fingerprint: laptop.listed()[1].Fingerprint}, laptop.self().Key)
	if err := zen.db.Close(); err != nil {
		t.Fatal(err)
	}
	c.requireUnknown("a machine that cannot be looked up")
	zen.restart()
}

func TestReachable(t *testing.T) {
	zen := newHome(t, "zen")
	to := zen.offer()
	if err := Reachable(t.Context(), to); err != nil {
		t.Errorf("Reachable = %v", err)
	}
	other := to
	other.Fingerprint = keys.Fingerprint([]byte("another"))
	if err := Reachable(t.Context(), other); !errors.Is(err, ErrOtherCertificate) {
		t.Errorf("Reachable of another certificate = %v", err)
	}
	zen.halt()
	ctx, cancel := context.WithTimeout(t.Context(), 2*reachableEvery)
	defer cancel()
	if err := Reachable(ctx, to); err == nil {
		t.Error("a listener that is off is reachable")
	}
}

// TestChoosePlace pins where the listener goes: on the address it names and no other, unless
// it is told to.
func TestChoosePlace(t *testing.T) {
	lan := []netip.Addr{netip.MustParseAddr("127.0.0.1"), netip.MustParseAddr("fd00::5"), netip.MustParseAddr("203.0.113.9"), netip.MustParseAddr("192.168.1.5"), netip.MustParseAddr("10.0.0.5")}
	last := place{Listen: "10.0.0.5:7433", Address: "10.0.0.5:7433"}
	moved := place{Listen: "192.168.1.77:7433", Address: "192.168.1.77:7433"}
	both := func(a string) place { return place{Listen: a, Address: a} }
	for name, c := range map[string]struct {
		o     OfferOptions
		own   []netip.Addr
		last  place
		inUse bool
		want  place
		err   string
	}{
		"the first private address":          {own: lan, last: last, want: both("192.168.1.5:7433")},
		"an IPv6 one where there is no IPv4": {own: lan[:3], want: both("[fd00::5]:7433")},
		"no private one":                     {own: lan[2:3], err: "--address"},
		"the place that is in use":           {own: lan, last: last, inUse: true, want: last},
		"a place that is gone":               {own: lan, last: moved, inUse: true, want: both("192.168.1.5:7433")},
		"another place than the one in use":  {o: OfferOptions{Address: "192.168.1.5"}, own: lan, last: last, inUse: true, want: both("192.168.1.5:7433")},
		"a port":                             {o: OfferOptions{Address: "10.0.0.5:9000"}, own: lan, want: both("10.0.0.5:9000")},
		"IPv6":                               {o: OfferOptions{Address: "fd00::5"}, own: lan, want: both("[fd00::5]:7433")},
		"a name needs --listen":              {o: OfferOptions{Address: "zen.local"}, own: lan, err: "--listen"},
		"another machine's address":          {o: OfferOptions{Address: "192.168.1.6"}, own: lan, err: "--listen"},
		"all addresses":                      {o: OfferOptions{Address: "0.0.0.0"}, own: lan, want: both("0.0.0.0:7433")},
		"a name and where to listen":         {o: OfferOptions{Address: "zen.local", Listen: ":9000"}, own: lan, want: place{Listen: ":9000", Address: "zen.local:9000"}},
		"a forwarded port":                   {o: OfferOptions{Address: "203.0.113.9:443", Listen: "10.0.0.5:9000"}, own: lan, want: place{Listen: "10.0.0.5:9000", Address: "203.0.113.9:443"}},
		"where to listen alone":              {o: OfferOptions{Listen: "10.0.0.5:9000"}, own: lan, want: both("10.0.0.5:9000")},
		"everywhere":                         {o: OfferOptions{Listen: "0.0.0.0:9000"}, own: lan, want: place{Listen: "0.0.0.0:9000", Address: "192.168.1.5:9000"}},
		"listening without a port":           {o: OfferOptions{Listen: "10.0.0.5"}, own: lan, err: "--listen"},
		"listening on a name":                {o: OfferOptions{Listen: "zen.local:9000"}, own: lan, err: "--listen"},
		"listening on port 0":                {o: OfferOptions{Listen: ":0"}, own: lan, err: "--listen"},
		"listening on another's address":     {o: OfferOptions{Listen: "10.0.0.6:9000"}, own: lan, err: "--listen"},
		"an address that is none":            {o: OfferOptions{Address: "a b"}, own: lan, err: "--address"},
	} {
		t.Run(name, func(t *testing.T) {
			p := &Pairing{net: network{addresses: func() ([]netip.Addr, error) { return c.own, nil }}}
			got, err := p.choosePlace(c.o, c.last, c.inUse)
			if c.err != "" {
				if err == nil || !strings.Contains(err.Error(), c.err) {
					t.Errorf("err = %v, want one with %s", err, c.err)
				}
				return
			}
			if err != nil || got != c.want {
				t.Errorf("got %+v, %v, want %+v", got, err, c.want)
			}
		})
	}
}

// TestOfferSaysWhoLosesTheirWay pins the machines that know another address, and that the
// certificate they know stays.
func TestOfferSaysWhoLosesTheirWay(t *testing.T) {
	zen, laptop := newHome(t, "zen"), newHome(t, "laptop")
	pair(t, zen, laptop)
	same, err := zen.Offer(OfferOptions{})
	if err != nil || same.Moved != nil || same.Address != "127.0.0.1:7433" {
		t.Errorf("Offer = %+v, %v, want the place that is in use", same, err)
	}
	moved, err := zen.Offer(OfferOptions{Address: "127.0.0.1:9000"})
	if err != nil || !slices.Equal(moved.Moved, []string{"laptop"}) || moved.Fingerprint != same.Fingerprint {
		t.Errorf("Offer = %+v, %v, want the laptop and the same certificate", moved, err)
	}
	if err := zen.Rename("z"); err != nil {
		t.Fatal(err)
	}
	zen.net.addresses = func() ([]netip.Addr, error) { return nil, errDisk }
	if _, err := zen.Offer(OfferOptions{}); !errors.Is(err, errDisk) {
		t.Errorf("Offer without addresses = %v", err)
	}
}

// TestThisMachineHasAddresses asks the real one, as every invite does.
func TestThisMachineHasAddresses(t *testing.T) {
	own, err := realNetwork.addresses()
	if err != nil || !slices.Contains(own, netip.MustParseAddr("127.0.0.1")) {
		t.Errorf("addresses = %v, %v, want loopback among them", own, err)
	}
	ln, err := realNetwork.listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_ = ln.Close()

}

// TestTwoInvitesAtOnceMakeOneCertificate has another process make the certificate between the
// look for one and the save. The machines that join know this one by it, so there is one.
func TestTwoInvitesAtOnceMakeOneCertificate(t *testing.T) {
	zen := newHome(t, "zen")
	other := &home{t: t, root: zen.root}
	other.open()
	t.Cleanup(other.close)
	first := ""
	zen.now = func() time.Time {
		if first == "" {
			var err error
			if first, err = other.certificate(); err != nil {
				t.Errorf("the other process: %v", err)
			}
		}
		return time.Now()
	}
	if got, err := zen.certificate(); err != nil || first == "" || got != first {
		t.Errorf("certificate = %q, %v, want the one of the other process, %q", got, err, first)
	}
}

// TestWhatThisMachineCanListenOn covers a stored place too, which may be of an address that
// this machine had and has no more.
func TestWhatThisMachineCanListenOn(t *testing.T) {
	own := []netip.Addr{netip.MustParseAddr("10.0.0.2"), netip.MustParseAddr("fe80::1%eth0")}
	for address, want := range map[string]bool{
		"10.0.0.2:7433": true, ":7433": true, "0.0.0.0:7433": true, "[::]:7433": true, "[fe80::1]:7433": true,
		"": false, "10.0.0.2": false, "10.0.0.2:0": false, "10.0.0.2:http": false, "10.0.0.2:70000": false,
		"10.0.0.3:7433": false, "zen:7433": false,
	} {
		if got := binds(address, own); got != want {
			t.Errorf("binds(%q) = %t, want %t", address, got, want)
		}
	}
}
