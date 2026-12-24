package pairing

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/changes"
	"github.com/fuad-daoud/relevo/internal/config"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/installation"
	"github.com/fuad-daoud/relevo/internal/keys"
	"github.com/fuad-daoud/relevo/internal/remote"
)

// home is a machine with real stores. Whatever it is told to listen on, it listens on
// loopback, on a port that is free.
type home struct {
	t    *testing.T
	root string
	*Pairing

	mu sync.Mutex
	// asked is every address it was told to listen on, and bound where it listens.
	asked []string
	bound string
	stop  func()
}

func newHome(t *testing.T, name string) *home {
	t.Helper()
	h := &home{t: t, root: t.TempDir()}
	if _, err := installation.Load(h.root); err != nil {
		t.Fatal(err)
	}
	if err := installation.Rename(h.root, name); err != nil {
		t.Fatal(err)
	}
	h.open()
	t.Cleanup(h.close)
	t.Cleanup(h.noSecretOutside)
	return h
}

func (h *home) open() {
	h.t.Helper()
	inst, err := installation.Load(h.root)
	if err != nil {
		h.t.Fatal(err)
	}
	d, err := db.Open(db.StoresDir(h.root), db.Options{Machine: inst.ID, Label: inst.Label})
	if err != nil {
		h.t.Fatal(err)
	}
	h.Pairing = New(d, h.root, config.Open(d))
	h.every = 5 * time.Millisecond
	h.net = network{
		addresses: func() ([]netip.Addr, error) { return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil },
		listen: func(address string) (net.Listener, error) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err == nil {
				h.mu.Lock()
				h.asked, h.bound = append(h.asked, address), ln.Addr().String()
				h.mu.Unlock()
			}
			return ln, err
		},
	}
}

func (h *home) close() {
	h.halt()
	_ = h.db.Close()
}

// restart is the machine after its processes ended, at whatever point they were.
func (h *home) restart() {
	h.t.Helper()
	h.close()
	h.open()
}

// run starts the listener's part of the daemon.
func (h *home) run() {
	ctx, cancel := context.WithCancel(h.t.Context())
	done := make(chan struct{})
	p := h.Pairing
	go func() { defer close(done); p.Run(ctx) }()
	h.stop = func() { cancel(); <-done }
}

func (h *home) halt() {
	if h.stop != nil {
		h.stop()
		h.stop = nil
	}
	h.mu.Lock()
	h.bound = ""
	h.mu.Unlock()
}

func (h *home) listens() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.bound
}

func eventually(t *testing.T, what string, is func() bool) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); !is(); time.Sleep(2 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("it is never so: %s", what)
		}
	}
}

func answers(address string) bool {
	conn, err := net.Dial("tcp", address)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// offer makes an invite as `relevo machine invite` does, and waits for the listener. A
// listener's part that runs already is kept, as the daemon is.
func (h *home) offer() Invitation {
	h.t.Helper()
	made, err := h.Offer(OfferOptions{Address: "127.0.0.1"})
	if err != nil {
		h.t.Fatalf("Offer: %v", err)
	}
	if h.stop == nil {
		h.run()
	}
	to := made.Invitation
	eventually(h.t, "the listener is on", func() bool {
		to.Address = h.listens()
		return to.Address != "" && answers(to.Address)
	})
	return to
}

func (h *home) join(to Invitation) (Peer, error) {
	ctx, cancel := context.WithTimeout(h.t.Context(), 30*time.Second)
	defer cancel()
	return h.Join(ctx, to)
}

// pair makes h the machine that joins zen.
func pair(t *testing.T, zen, h *home) {
	t.Helper()
	if _, err := h.join(zen.offer()); err != nil {
		t.Fatalf("join: %v", err)
	}
}

func (h *home) self() Self {
	h.t.Helper()
	self, err := h.Self()
	if err != nil {
		h.t.Fatal(err)
	}
	return self
}

func (h *home) giveKey(key keys.Keypair) {
	h.t.Helper()
	raw, err := keys.MarshalPrivate(key)
	if err == nil {
		err = h.config.PutSecret(db.ClientKey, raw)
	}
	if err != nil {
		h.t.Fatal(err)
	}
	h.restart()
}

func (h *home) giveServers(names ...string) {
	h.t.Helper()
	servers := map[string]remote.ServerEntry{}
	for _, name := range names {
		servers[name] = remote.ServerEntry{URL: "https://" + name + ".example:7777", CA: "system"}
	}
	if _, err := h.config.PutDoc(config.Doc{config.Servers: mustJSON(servers)}); err != nil {
		h.t.Fatal(err)
	}
}

func (h *home) listed() []Machine {
	h.t.Helper()
	all, err := h.Machines()
	if err != nil {
		h.t.Fatal(err)
	}
	return all
}

// trusts holds h to exactly one other machine, with the key it has now, and both to lists
// that machine can check with it from their first entry.
func (h *home) trusts(other *home, dials bool) {
	h.t.Helper()
	all, them := h.listed(), other.self()
	if len(all) != 2 || all[1].State != Paired || all[1].ID != them.ID || all[1].Name != them.Name ||
		!all[1].Key.Equal(them.Key.Public) || all[1].Dials != dials {
		h.t.Errorf("%s knows %+v, want only %v", h.self().Name, all, them)
	}
	if key, ok, err := h.Key(them.ID); err != nil || !ok || key != keys.MarshalPublic(them.Key.Public, "") {
		h.t.Errorf("the key of %v = %q, %t, %v", them, key, ok, err)
	}
	h.verifies()
}

func (h *home) verifies() {
	h.t.Helper()
	heads, err := changes.Heads(h.db)
	if err != nil || len(heads) == 0 {
		h.t.Fatalf("heads of %s = %v, %v", h.self().Name, heads, err)
	}
	for _, head := range heads {
		if head.PublicKey != keys.MarshalPublic(h.self().Key.Public, "") {
			h.t.Errorf("a list of %s has another key than it", h.self().Name)
		}
		all, err := changes.Read(h.db, head.List, 0, 1<<30)
		if err != nil || int64(len(all)) != head.Number {
			h.t.Fatalf("list of %s: %d of %d entries, %v", h.self().Name, len(all), head.Number, err)
		}
		var prev [32]byte
		for _, e := range all {
			if err := changes.Verify(head.PublicKey, prev, e); err != nil {
				h.t.Fatal(err)
			}
			prev = e.Hash
		}
	}
}

// noSecretOutside holds every test that uses a home to the same rule: no log line and no byte
// of the shared database has a secret of the private one.
func (h *home) noSecretOutside() {
	h.t.Helper()
	var secrets []string
	names, err := h.db.SecretNames()
	if err != nil {
		h.t.Fatal(err)
	}
	for _, name := range names {
		raw, _, err := h.db.SecretGet(name)
		if err != nil {
			h.t.Fatal(err)
		}
		if name == tlsCertSecret {
			continue
		}
		if key, err := keys.ParsePrivate(raw); err == nil {
			secrets = append(secrets, keySpellings(key)...)
		}
		for line := range strings.Lines(string(raw)) {
			if line = strings.TrimSpace(line); !strings.HasPrefix(line, "-----") {
				secrets = append(secrets, line)
			}
		}
	}
	if invite, ok, err := h.Invite(); err != nil {
		h.t.Fatal(err)
	} else if ok {
		secrets = append(secrets, spellings(invite.Code[:])...)
	}
	texts := map[string]string{"the log": logs.String()}
	shared := db.SharedPath(h.db.Dir())
	for _, file := range []string{shared, shared + "-wal"} {
		raw, err := os.ReadFile(file)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			h.t.Fatal(err)
		}
		texts[file] = string(raw)
	}
	for where, text := range texts {
		for _, secret := range secrets {
			if strings.Contains(text, secret) {
				h.t.Errorf("a secret is in %s", where)
			}
		}
	}
}
