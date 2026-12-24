package pairing

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/changes"
	"github.com/fuad-daoud/relevo/internal/config"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/installation"
	"github.com/fuad-daoud/relevo/internal/machinesync"
	"github.com/fuad-daoud/relevo/internal/remote"
)

// exchanges gives this machine what a daemon has to exchange with.
func (h *home) exchanges() {
	shared := h.db.SharedOnly()
	h.Exchange = machinesync.New(machinesync.Deps{DB: shared, Peers: h.db, Config: config.Open(shared), Now: time.Now}, nil)
}

func (h *home) set(switches int) {
	h.t.Helper()
	if _, err := h.config.As("config set", "").Put(config.Policy, fmt.Appendf(nil, `{"max_switches":%d}`, switches)); err != nil {
		h.t.Fatal(err)
	}
}

func (h *home) has(switches int) func() bool {
	return func() bool {
		body, _, err := h.config.Body(config.Policy)
		return err == nil && string(body) == fmt.Sprintf(`{"max_switches":%d}`, switches)
	}
}

// ending is an exchange that tells when it has let go of the other machine.
type ending struct {
	Exchange
	over chan struct{}
}

func (e ending) Keep(ctx context.Context, machine string, send func(context.Context, string, string, []byte) (*http.Response, error)) {
	defer close(e.over)
	e.Exchange.Keep(ctx, machine, send)
}

// connected is two machines whose daemons run and that have everything of each other.
func connected(t *testing.T) (zen, laptop *home) {
	t.Helper()
	zen, laptop = newHome(t, "zen"), newHome(t, "laptop")
	zen.exchanges()
	laptop.exchanges()
	laptop.Exchange = ending{laptop.Exchange, make(chan struct{})}
	pair(t, zen, laptop)
	laptop.run()
	zen.set(1)
	eventually(t, "the first exchange", laptop.has(1))
	return zen, laptop
}

// TestChangeArrivesWithoutPolling changes a setting on each of two connected machines, over
// loopback. It is on the other one in less time than any interval at which one asks again.
func TestChangeArrivesWithoutPolling(t *testing.T) {
	zen, laptop := connected(t)
	for i, m := range []struct{ from, to *home }{{zen, laptop}, {laptop, zen}, {zen, laptop}} {
		began := time.Now()
		m.from.set(10 + i)
		eventually(t, "the change to arrive", m.to.has(10+i))
		if took := time.Since(began); took > 2*time.Second {
			t.Errorf("change %d took %s, want under 2s", i, took)
		}
	}
}

// TestADaemonThatStartsAgainGoesOn ends the daemon of the machine that connects, as a new version
// of it does, and changes both meanwhile.
func TestADaemonThatStartsAgainGoesOn(t *testing.T) {
	zen, laptop := connected(t)
	laptop.halt()
	zen.set(2)
	laptop.restart()
	laptop.exchanges()
	laptop.run()
	eventually(t, "what changed meanwhile", laptop.has(2))
	laptop.set(3)
	eventually(t, "a change on the new daemon", zen.has(3))
}

// holding is an exchange with one request, which waits until its listener stops or, with an
// until, for that alone.
type holding struct{ held, until chan struct{} }

func (h holding) Answer(_ string, _ http.ResponseWriter, r *http.Request) {
	h.held <- struct{}{}
	if h.until != nil {
		<-h.until
		return
	}
	<-r.Context().Done()
}

func (h holding) Keep(ctx context.Context, _ string, send func(context.Context, string, string, []byte) (*http.Response, error)) {
	if resp, err := send(ctx, http.MethodGet, "/v1/sync/wait", nil); err == nil {
		_ = resp.Body.Close()
	}
	<-ctx.Done()
}

// asking is an exchange with one request, and tells how it went.
type asking struct {
	Exchange
	went chan error
}

func (a asking) Keep(ctx context.Context, _ string, send func(context.Context, string, string, []byte) (*http.Response, error)) {
	resp, err := send(ctx, http.MethodGet, "/v1/sync/wait", nil)
	if err == nil {
		_ = resp.Body.Close()
	}
	a.went <- err
	<-ctx.Done()
}

// TestARequestThatCannotBeMadeIsTold has the exchange send where this machine has no name to
// sign for, and where the other one's address is none. The exchange gets the reason, and
// nothing goes out.
func TestARequestThatCannotBeMadeIsTold(t *testing.T) {
	for name, c := range map[string]struct {
		address string
		damage  func(*home) error
		says    string
	}{
		"no name":    {"127.0.0.1:1", func(h *home) error { return os.Remove(filepath.Join(h.root, installation.FileName)) }, installation.FileName},
		"no address": {"not an address", func(*home) error { return nil }, "invalid character"},
	} {
		t.Run(name, func(t *testing.T) {
			zen := newHome(t, "zen")
			went := make(chan error, 1)
			zen.Exchange = asking{went: went}
			if err := c.damage(zen); err != nil {
				t.Fatal(err)
			}
			on := zen.stayConnected(t.Context(), Peer{ID: "x", Address: c.address})
			t.Cleanup(on.end)
			if err := <-went; err == nil || !strings.Contains(err.Error(), c.says) {
				t.Errorf("error = %v, want %q in it", err, c.says)
			}
		})
	}
}

// TestARequestThatIsHeldDoesNotHoldTheListener stops a daemon that another machine waits on, and
// one that waits. The request ends with it, and takes none of the time for those at work.
func TestARequestThatIsHeldDoesNotHoldTheListener(t *testing.T) {
	for name, first := range map[string]bool{"the one that answers": true, "the one that asks": false} {
		t.Run(name, func(t *testing.T) {
			zen, laptop := newHome(t, "zen"), newHome(t, "laptop")
			held := holding{held: make(chan struct{}, 1)}
			zen.Exchange, laptop.Exchange = held, held
			pair(t, zen, laptop)
			laptop.run()
			<-held.held
			stops := zen
			if !first {
				stops = laptop
			}
			began := time.Now()
			stops.halt()
			if took := time.Since(began); took > drainTime/2 {
				t.Errorf("it stopped after %s, though nobody was at work", took)
			}
		})
	}
}

// TestARemovedMachineGetsNothingMore removes the other machine on either of two that are
// connected. What this one writes after that does not reach it, and the other one's does not come
// here.
func TestARemovedMachineGetsNothingMore(t *testing.T) {
	for name, there := range map[string]bool{"on the machine it connects to": true, "on the machine that connects": false} {
		t.Run(name, func(t *testing.T) {
			zen, laptop := connected(t)
			pair(t, zen, newHome(t, "desk")) // without a peer left, zen would not listen at all
			by, of := laptop, zen
			if there {
				by, of = zen, laptop
			}
			if _, err := by.Remove(of.self().ID); err != nil {
				t.Fatal(err)
			}
			by.set(7)
			of.set(8)
			if there {
				eventually(t, "it is refused", func() bool {
					peers, err := of.db.Peers()
					return err == nil && len(peers) == 1 && peers[0].Error == machinesync.WordRefused
				})
			} else {
				<-laptop.Exchange.(ending).over // it was the only one that asks
			}
			if of.has(7)() || by.has(8)() {
				t.Error("a change still arrived")
			}
		})
	}
}

// TestTheListenerMovesWithoutAGap moves the listener while a request is at work on the old
// address. The new one answers at once, and not after the request had its time.
func TestTheListenerMovesWithoutAGap(t *testing.T) {
	zen, laptop := newHome(t, "zen"), newHome(t, "laptop")
	work := holding{held: make(chan struct{}, 1), until: make(chan struct{})}
	zen.Exchange, laptop.Exchange = work, work
	listen := zen.net.listen
	zen.net.listen = func(address string) (net.Listener, error) {
		// The two can be one port, on all addresses and on one.
		if was := zen.listens(); was != "" && answers(was) {
			t.Error("the old address is not free yet when the new one is taken")
		}
		return listen(address)
	}
	to := zen.offer()
	pair(t, zen, laptop)
	laptop.run()
	<-work.held
	t.Cleanup(func() { close(work.until) }) // before the two stop
	began := time.Now()
	if _, err := zen.Offer(OfferOptions{Address: "127.0.0.1", Listen: "127.0.0.1:7500"}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the new address answers", func() bool { return zen.listens() != to.Address && answers(zen.listens()) })
	if took := time.Since(began); took > drainTime/2 {
		t.Errorf("nothing listened for %s", took)
	}
	if answers(to.Address) {
		t.Error("the old address still answers")
	}
}

// kept records what an Exchange is told to do.
type kept struct {
	mu   sync.Mutex
	on   []string
	ends int
}

func (k *kept) Answer(machine string, w http.ResponseWriter, _ *http.Request) {
	_, _ = io.WriteString(w, machine)
}

func (k *kept) Keep(ctx context.Context, machine string, _ func(ctx context.Context, method, target string, body []byte) (*http.Response, error)) {
	k.mu.Lock()
	k.on = append(k.on, machine)
	k.mu.Unlock()
	<-ctx.Done()
	k.mu.Lock()
	k.ends++
	k.mu.Unlock()
}

func (k *kept) seen() (on []string, ends int) {
	k.mu.Lock()
	defer k.mu.Unlock()
	return slices.Clone(k.on), k.ends
}

// TestAMachineConnectsToThoseItJoined follows the peers of a running daemon: one it joined, the
// same at another address, and one that was removed. It connects neither to a machine that
// connects to it nor to one whose join did not finish.
func TestAMachineConnectsToThoseItJoined(t *testing.T) {
	zen, laptop := newHome(t, "zen"), newHome(t, "laptop")
	k, of := &kept{}, &kept{}
	laptop.Exchange, zen.Exchange = k, of
	laptop.run()
	pair(t, zen, laptop)
	id := zen.self().ID
	eventually(t, "it is connected", func() bool { on, _ := k.seen(); return slices.Equal(on, []string{id}) })
	put := func(p db.Peer) {
		t.Helper()
		if err := laptop.db.Private().Tx(func(tx *db.Tx) error { return tx.PeerPut(p) }); err != nil {
			t.Fatal(err)
		}
	}
	put(db.Peer{Machine: "01HALF", Address: "127.0.0.1:1", Dials: true, PairedAt: time.Now()})
	peer := db.Peer{Machine: id, Address: "127.0.0.1:2", Fingerprint: "other", Dials: true, PairedAt: time.Now()}
	put(peer)
	eventually(t, "it is connected to the new certificate", func() bool { on, ends := k.seen(); return len(on) == 2 && ends == 1 })
	peer.Address = "127.0.0.1:3"
	put(peer)
	eventually(t, "it is connected to the new address", func() bool { on, ends := k.seen(); return len(on) == 3 && ends == 2 })
	if _, err := laptop.Remove(id); err != nil {
		t.Fatal(err)
	}
	eventually(t, "it let go", func() bool { _, ends := k.seen(); return ends == 3 })
	if on, _ := k.seen(); len(on) != 3 || on[1] != id {
		t.Errorf("it connected to %v", on)
	}
	if on, _ := of.seen(); len(on) != 0 {
		t.Errorf("the inviter connected to %v", on)
	}
}

// TestAPairedRequestNamesItsMachine pins that who asks is what the signature says.
func TestAPairedRequestNamesItsMachine(t *testing.T) {
	zen, laptop, desk := newHome(t, "zen"), newHome(t, "laptop"), newHome(t, "desk")
	zen.Exchange = &kept{}
	pair(t, zen, laptop)
	pair(t, zen, desk)
	to := zen.offer()
	for _, h := range []*home{laptop, desk} {
		if status, body := zen.caller(to, h.self().Key).send(http.MethodGet, "/v1/sync/x", nil); status != http.StatusOK || body != h.self().ID {
			t.Errorf("a request of %s = %d %q", h.self().Name, status, body)
		}
	}
}

// deadlines is an answer that remembers until when the rest of its request may be read.
type deadlines struct {
	*httptest.ResponseRecorder
	read []time.Time
}

func (d *deadlines) SetReadDeadline(at time.Time) error {
	d.read = append(d.read, at)
	return nil
}

// TestARequestIsReadForItsTimeOnly pins that a large body gets more time than a small one, and
// that a request which was read has none left that could run out while it waits for news.
func TestARequestIsReadForItsTimeOnly(t *testing.T) {
	zen, laptop := newHome(t, "zen"), newHome(t, "laptop")
	pair(t, zen, laptop)
	for size, want := range map[int]int{0: 1, smallBody: 1, smallBody + 1: 2} {
		r := httptest.NewRequest(http.MethodPost, "/x", bytes.NewReader(make([]byte, size)))
		r.Header.Set(remote.HeaderClient, string(remote.IDOf(laptop.self().Key.Public)))
		w := &deadlines{ResponseRecorder: httptest.NewRecorder()}
		zen.onlyPaired("x", nil).ServeHTTP(w, r)
		if len(w.read) != want || !w.read[len(w.read)-1].IsZero() || want == 2 && time.Until(w.read[0]) > largeBodyTime {
			t.Errorf("a body of %d bytes has the deadlines %v", size, w.read)
		}
	}
}

// TestLargeBodiesAreFew opens requests that say they are large and send nothing, as anyone can
// who knows the client id of a peer. Each machine gets two at once, and another one is not held up.
func TestLargeBodiesAreFew(t *testing.T) {
	zen, laptop, desk := newHome(t, "zen"), newHome(t, "laptop"), newHome(t, "desk")
	zen.Exchange = &kept{}
	pair(t, zen, laptop)
	pair(t, zen, desk)
	to := zen.offer()
	for range largeBodies {
		conn, err := tls.Dial("tcp", to.Address, pinned(to.Fingerprint))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		if _, err := fmt.Fprintf(conn, "POST /x HTTP/1.1\r\nHost: zen\r\n%s: %s\r\nContent-Length: %d\r\nExpect: 100-continue\r\n\r\n", remote.HeaderClient, remote.IDOf(laptop.self().Key.Public), changes.MaxMessage); err != nil {
			t.Fatal(err)
		}
		// The answer comes once the body is read, and so once the request counts.
		if line, err := bufio.NewReader(conn).ReadString('\n'); err != nil || !strings.Contains(line, " 100 ") {
			t.Fatalf("a request that sends nothing got %q, %v", line, err)
		}
	}
	large := make([]byte, smallBody+1)
	mine := zen.caller(to, laptop.self().Key)
	if status, _ := mine.send(http.MethodPost, "/x", large); status != http.StatusServiceUnavailable {
		t.Errorf("a third one = %d", status)
	}
	if status, _ := mine.send(http.MethodPost, "/x", large[1:]); status != http.StatusOK {
		t.Errorf("a small one = %d", status)
	}
	if status, _ := zen.caller(to, desk.self().Key).send(http.MethodPost, "/x", large); status != http.StatusOK {
		t.Errorf("a large one of another machine = %d", status)
	}
}

// TestNoNewKeyOnceAMachineWasLetIn stops a join between the invite that is used and the peer that
// is announced. Another machine with the same key cannot make this one take a new key then,
// whichever listener it reaches: the first one was told the key there is.
func TestNoNewKeyOnceAMachineWasLetIn(t *testing.T) {
	zen, laptop := newHome(t, "zen"), newHome(t, "laptop")
	invite, err := zen.Offer(OfferOptions{Address: "127.0.0.1"})
	if err != nil {
		t.Fatal(err)
	}
	row, _, err := zen.Invite()
	if err != nil || row.Code != invite.Code {
		t.Fatal(row, err)
	}
	key := zen.self().Key
	l := laptop.self()
	if err := zen.Admit(row.ID, Peer{ID: l.ID, Name: l.Name, Key: l.Key.Public, PairedAt: time.Now()}, key.Public); err != nil {
		t.Fatal(err)
	}
	if err := zen.Rekey(key.Public); !errors.Is(err, db.ErrPairedBefore) {
		t.Errorf("Rekey = %v, want ErrPairedBefore", err)
	}
	if !zen.self().Key.Public.Equal(key.Public) {
		t.Error("it has a new key")
	}
}

// TestTheOtherMachineIsReachedByItsCertificate gives the address of a peer to another machine. No
// request is sent there.
func TestTheOtherMachineIsReachedByItsCertificate(t *testing.T) {
	zen, laptop, other := newHome(t, "zen"), newHome(t, "laptop"), newHome(t, "other")
	pair(t, zen, laptop)
	other.Exchange = &kept{}
	at := other.offer().Address
	rows, err := laptop.db.Peers()
	if err != nil {
		t.Fatal(err)
	}
	to := Peer{ID: rows[0].Machine, Address: at, Fingerprint: rows[0].Fingerprint}
	got := make(chan error, 1)
	laptop.Exchange = &sends{got: got}
	c := laptop.stayConnected(t.Context(), to)
	defer c.end()
	if err := <-got; !errors.Is(err, ErrOtherCertificate) || strings.Contains(fmt.Sprint(err), "BEGIN") {
		t.Errorf("the request = %v, want ErrOtherCertificate", err)
	}
}

type sends struct {
	kept
	got chan error
}

func (s *sends) Keep(ctx context.Context, _ string, send func(ctx context.Context, method, target string, body []byte) (*http.Response, error)) {
	r, err := send(ctx, http.MethodGet, "/x", nil)
	if err == nil {
		_ = r.Body.Close()
	}
	s.got <- err
}
