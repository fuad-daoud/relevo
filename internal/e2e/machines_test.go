package e2e

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/config"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/git"
	"github.com/fuad-daoud/relevo/internal/keys"
	"github.com/fuad-daoud/relevo/internal/machinesync"
	"github.com/fuad-daoud/relevo/internal/pairing"
	"github.com/fuad-daoud/relevo/internal/relevo"
)

// ownMachine is one computer of the owner: its own state directory, and a daemon that ticks and
// is connected to the owner's other ones.
type ownMachine struct {
	t       *testing.T
	rt      relevo.Runtime
	db      *db.DB
	cfg     *config.Store
	pairing *pairing.Pairing
	key     keys.Keypair
	stop    func()
}

func newOwnMachine(t *testing.T, name, url, fingerprint string) *ownMachine {
	t.Helper()
	m := &ownMachine{t: t}
	m.rt, m.key = newClient(t, url, fingerprint)
	var err error
	if m.db, err = m.rt.Store.DB(); err != nil {
		t.Fatal(err)
	}
	m.cfg = config.Open(m.db)
	m.rt.Config = m.cfg
	m.pairing = pairing.New(m.db, m.rt.Store.Root(), m.cfg)
	if err := m.pairing.Rename(name); err != nil {
		t.Fatal(err)
	}
	shared := m.db.SharedOnly()
	m.pairing.Exchange = machinesync.New(machinesync.Deps{DB: shared, Peers: m.db, Config: config.Open(shared), Now: time.Now}, func() {})
	m.start()
	return m
}

func (m *ownMachine) start() {
	ctx, cancel := context.WithCancel(context.Background())
	var running sync.WaitGroup
	running.Go(func() { m.pairing.Run(ctx) })
	running.Go(func() {
		if err := relevo.NewDaemon(m.rt, 50*time.Millisecond).Run(ctx); err != nil {
			m.t.Errorf("daemon: %v", err)
		}
	})
	m.stop = sync.OnceFunc(func() {
		cancel()
		running.Wait()
	})
	m.t.Cleanup(m.stop)
}

// join pairs m with the machine that invites it, over loopback.
func (m *ownMachine) join(inviter *ownMachine) {
	m.t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		m.t.Fatal(err)
	}
	free := ln.Addr().String()
	_ = ln.Close()
	offered, err := inviter.pairing.Offer(pairing.OfferOptions{Address: free})
	if err != nil {
		m.t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := pairing.Reachable(ctx, offered.Invitation); err != nil {
		m.t.Fatal(err)
	}
	if _, err := m.pairing.Join(ctx, offered.Invitation); err != nil {
		m.t.Fatal(err)
	}
}

func (m *ownMachine) setCandidate(model string) {
	m.t.Helper()
	list := fmt.Sprintf(`[{"name":"worker","harness":"claude","provider":"anthropic","model":%q,"roles":["builder"]}]`, model)
	if _, err := m.cfg.Put(config.Candidates, []byte(list)); err != nil {
		m.t.Fatal(err)
	}
}

func (m *ownMachine) hasCandidate(model string) {
	m.t.Helper()
	tickUntil(m.t, 30*time.Second, func() bool {
		body, _, err := m.cfg.Body(config.Candidates)
		return err == nil && strings.Contains(string(body), fmt.Sprintf("%q", model))
	})
}

// hasRound waits for a closed round of another machine with everything a person reads of it.
func (m *ownMachine) hasRound(binding string, round int) {
	m.t.Helper()
	want := map[relevo.ShowSection]string{
		relevo.ShowPrompt: fmt.Sprintf("Do the work of round %d.", round),
		relevo.ShowReport: fmt.Sprintf("# Round %d Report", round),
		relevo.ShowDiff:   fmt.Sprintf("+hello from round %d", round),
	}
	var missing string
	defer func() {
		if missing != "" {
			m.t.Logf("round %d of %s: %s", round, binding, missing)
		}
	}()
	tickUntil(m.t, 30*time.Second, func() bool {
		for section, text := range want {
			got, err := relevo.Show(context.Background(), m.rt, relevo.ShowOptions{Name: binding, Round: round, Section: section})
			if err != nil || !strings.Contains(got.Text, text) {
				missing = fmt.Sprintf("the %s is %q, %v", section, got.Text, err)
				return false
			}
		}
		missing = ""
		return true
	})
}

// TestTwoMachinesAndAServer is a day of an owner with two computers and a server, all over
// loopback: what one computer does and sets the other has, the server runs a round with what was
// set last, and a computer that lost everything has it again after it was paired.
func TestTwoMachinesAndAServer(t *testing.T) {
	ctx := context.Background()
	srv, url, fp, enroll, srvStore, runner := newServer(t)
	desk, laptop := newOwnMachine(t, "desk", url, fp), newOwnMachine(t, "laptop", url, fp)
	owner := enroll(keys.MarshalPublic(desk.key.Public, "desk"))
	serverRT := relevo.Runtime{DiskFree: plentyDisk, Store: srvStore(owner), Git: git.NewClient("git", 10*time.Second, 0), Runner: runner}

	desk.setCandidate("haiku")
	laptop.join(desk)
	laptop.hasCandidate("haiku")

	// round has the server run the next round of desk's binding and returns the model it ran.
	round := func(n int) string {
		t.Helper()
		prompt := filepath.Join(t.TempDir(), "prompt.md")
		if err := os.WriteFile(prompt, fmt.Appendf(nil, "Do the work of round %d.\n", n), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := relevo.Send(ctx, desk.rt, "api", prompt, relevo.SendOptions{}); err != nil {
			t.Fatal(err)
		}
		started, ok := runner.runningSpec()
		if !ok {
			t.Fatal("the server started nothing")
		}
		finishRound(t, serverRT, "api", n, fmt.Sprintf("round %d", n))
		if err := srv.Tick(ctx); err != nil {
			t.Fatal(err)
		}
		at := slices.Index(started.Argv, "--model")
		if at < 0 {
			t.Fatal("the harness was given no model")
		}
		return started.Argv[at+1]
	}
	if _, err := relevo.Add(ctx, desk.rt, relevo.AddOptions{Name: "api", Server: "zen", Repo: newRepo(t)}); err != nil {
		t.Fatal(err)
	}
	if model := round(1); model != "haiku" {
		t.Fatalf("round 1 ran %s, want haiku", model)
	}
	laptop.hasRound("desk/api", 1)

	laptop.setCandidate("sonnet")
	desk.hasCandidate("sonnet")
	if model := round(2); model != "sonnet" {
		t.Fatalf("round 2 ran %s, want what the laptop set", model)
	}
	laptop.hasRound("desk/api", 2)

	// The laptop is wiped. What comes back in its place is another machine of the same name.
	laptop.stop()
	if _, err := desk.pairing.Remove("laptop"); err != nil {
		t.Fatal(err)
	}
	wiped := newOwnMachine(t, "laptop", url, fp)
	wiped.join(desk)
	wiped.hasCandidate("sonnet")
	wiped.hasRound("desk/api", 1)
	wiped.hasRound("desk/api", 2)
}
