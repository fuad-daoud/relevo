package pairing

import (
	"context"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// told is every address h was told to listen on.
func (h *home) told() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.asked)
}

// quietNow has the loop decide on a listener that is on whether it is to go.
func (h *home) quietNow() error {
	h.t.Helper()
	sock, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { _ = sock.Close() })
	_, err = h.quiet(&listening{cancel: func() {}, sock: sock})
	return err
}

// TestARunningLoopListensForAnInviteStoredLater is `relevo machine invite` on a machine whose
// daemon is up for other work. Its loop has seen that there is nothing to listen for, and the
// invite stored then is answered at the address it names.
func TestARunningLoopListensForAnInviteStoredLater(t *testing.T) {
	zen, laptop := newHome(t, "zen"), newHome(t, "laptop")
	c := clock{at: time.Now()}
	zen.now = c.now
	if _, err := zen.Offer(OfferOptions{Address: "127.0.0.1"}); err != nil {
		t.Fatal(err)
	}
	c.add(Life)
	zen.run()
	eventually(t, "the loop drops the invite that ran out", func() bool {
		_, ok, err := zen.db.InviteGet()
		return err == nil && !ok
	})
	if asked := zen.told(); len(asked) != 0 {
		t.Fatalf("it listened on %v for an invite that ran out", asked)
	}
	made, err := zen.Offer(OfferOptions{Address: "127.0.0.1"})
	if err != nil {
		t.Fatal(err)
	}
	to := made.Invitation
	eventually(t, "the loop listens for the new invite", func() bool {
		to.Address = zen.listens()
		return to.Address != ""
	})
	if asked := zen.told(); !slices.Equal(asked, []string{made.Address}) {
		t.Errorf("it was told to listen on %v, want only %s", asked, made.Address)
	}
	if _, err := laptop.join(to); err != nil {
		t.Fatalf("join: %v", err)
	}
	zen.trusts(laptop, false)
}

// TestAnInviteStoredAsTheListenerIsToGoKeepsIt stores an invite after the loop read that the
// one before ran out, and before it stopped the listener of that one. The listener that
// answered stays, so a join at its address goes through.
func TestAnInviteStoredAsTheListenerIsToGoKeepsIt(t *testing.T) {
	zen, laptop := newHome(t, "zen"), newHome(t, "laptop")
	c := clock{at: time.Now()}
	var armed, fired atomic.Bool
	var calls atomic.Int64
	offered := make(chan error, 1)
	var made Offered
	// The loop reads the time once it has read the invite, so the one it read runs out here,
	// and the next one is stored before it decides.
	zen.now = func() time.Time {
		calls.Add(1)
		if armed.Load() && fired.CompareAndSwap(false, true) {
			c.add(Life)
			var err error
			made, err = zen.Offer(OfferOptions{Address: "127.0.0.1"})
			offered <- err
		}
		return c.now()
	}
	at := zen.offer().Address
	armed.Store(true)
	if err := <-offered; err != nil {
		t.Fatal(err)
	}
	// Three more readings are a loop that went on past the one that read the old invite.
	after := calls.Load()
	eventually(t, "the loop goes on", func() bool { return calls.Load() >= after+3 })
	if asked := zen.told(); len(asked) != 1 {
		t.Errorf("it was told to listen on %v: the listener was stopped and bound again", asked)
	}
	to := made.Invitation
	to.Address = at
	if _, err := laptop.join(to); err != nil {
		t.Fatalf("a join at the address that answered = %v", err)
	}
	zen.trusts(laptop, false)
}

// slowClose is a socket whose first close runs first and then takes a while. Every close
// returns only once the socket is closed, as one that is already closing does.
type slowClose struct {
	net.Listener
	first func()
	once  sync.Once
	err   error
}

func (s *slowClose) Close() error {
	s.once.Do(func() {
		s.first()
		time.Sleep(400 * time.Millisecond)
		s.err = s.Listener.Close()
	})
	return s.err
}

// TestAnInviteStoredOnceTheListenerIsLetGoFindsItClosed stores an invite as the loop starts to
// close the listener of one that ran out. `relevo machine invite` waits for its invite to be
// answered, so the socket that was going away must not answer it: the loop binds again.
func TestAnInviteStoredOnceTheListenerIsLetGoFindsItClosed(t *testing.T) {
	zen := newHome(t, "zen")
	c := clock{at: time.Now()}
	zen.now = c.now
	offered := make(chan error, 1)
	var made Offered
	listen, wrapped := zen.net.listen, false
	zen.net.listen = func(address string) (net.Listener, error) {
		ln, err := listen(address)
		if err != nil || wrapped {
			return ln, err
		}
		wrapped = true
		return &slowClose{Listener: ln, first: func() {
			go func() {
				var err error
				made, err = zen.Offer(OfferOptions{Address: "127.0.0.1"})
				offered <- err
			}()
		}}, nil
	}
	at := zen.offer().Address
	c.add(Life)
	if err := <-offered; err != nil {
		t.Fatal(err)
	}
	old := made.Invitation
	old.Address = at
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if err := Reachable(ctx, old); err == nil {
		t.Fatal("the listener that was going away answered an invite stored after it was let go")
	}
	eventually(t, "the loop binds again for the new invite", func() bool { return len(zen.told()) == 2 })
	to := made.Invitation
	eventually(t, "the new listener is on", func() bool {
		to.Address = zen.listens()
		return to.Address != at && answers(to.Address)
	})
	if err := Reachable(t.Context(), to); err != nil {
		t.Errorf("the new listener = %v", err)
	}
}
