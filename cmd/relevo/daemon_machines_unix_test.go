//go:build unix

package main

import (
	"log"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/config"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/installation"
	"github.com/fuad-daoud/relevo/internal/pairing"
	"github.com/fuad-daoud/relevo/internal/store"
)

// TestADaemonStaysForAnInvitedMachine runs a started daemon with nothing to do but a valid
// invite: it listens and stays, and leaves once the invite is gone.
func TestADaemonStaysForAnInvitedMachine(t *testing.T) {
	root := verbHome(t)
	d, err := openDBDirect(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	// The name of the computer that runs the test may be none for a machine.
	if err := installation.Rename(root, "desk"); err != nil {
		t.Fatal(err)
	}
	if _, err := pairing.New(d, root, config.Open(d)).Offer(pairing.OfferOptions{Address: "127.0.0.1"}); err != nil {
		t.Fatal(err)
	}
	// A port that is free, in the place of the one that was offered.
	if err := d.KVPut("machine.listen", []byte(`{"listen":"127.0.0.1:0","address":"127.0.0.1:7433"}`)); err != nil {
		t.Fatal(err)
	}

	var listening, idle atomic.Bool
	logger, out, flags := slog.Default(), log.Writer(), log.Flags()
	slog.SetDefault(slog.New(onMessage{Handler: slog.DiscardHandler, msg: "listening for other machines", do: func() {
		listening.Store(true)
	}}))
	t.Cleanup(func() {
		slog.SetDefault(logger)
		log.SetOutput(out)
		log.SetFlags(flags)
	})
	done := runTestDaemon(t, time.Millisecond)
	for end := time.Now().Add(30 * time.Second); !listening.Load(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the daemon does not listen")
		}
	}
	select {
	case err := <-done:
		t.Fatalf("the daemon left while an invite is valid: %v", err)
	case <-time.After(40 * idlePoll):
	}

	slog.SetDefault(slog.New(onMessage{Handler: slog.DiscardHandler, msg: daemonIdleMessage, do: func() { idle.Store(true) }}))
	invite, ok, err := d.InviteGet()
	if err != nil || !ok {
		t.Fatalf("the invite: %v, %v", ok, err)
	}
	if err := d.Private().Tx(func(t *db.Tx) error { return t.InviteDelete(invite.ID) }); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil || !idle.Load() {
			t.Errorf("the daemon left with %v, idle %v", err, idle.Load())
		}
	case <-time.After(60 * time.Second):
		t.Fatal("an idle daemon stayed")
	}
}

// TestMachinesKeepTheDaemon covers the sampler: a paired machine counts, one that was taken
// out does not, and a root whose machines cannot be read counts as busy.
func TestMachinesKeepTheDaemon(t *testing.T) {
	zen, laptop := newMachineAt(t, "zen"), newMachineAt(t, "laptop")
	waits := func(m machineAt) bool {
		m.use()
		st := store.New(machineRoot())
		defer func() { _ = st.Close() }()
		a := daemonActivityNow(machineRoot(), nil, st)
		return a.Machines && a.busy()
	}
	if waits(laptop) {
		t.Error("a machine alone keeps its daemon")
	}
	laptop.run(append([]string{"machine", "join", "--yes"}, zen.invites()...)...)
	if !waits(laptop) || !waits(zen) {
		t.Error("two paired machines do not keep their daemons")
	}
	laptop.run("machine", "remove", "zen")
	if waits(laptop) {
		t.Error("a machine that was taken out keeps the daemon")
	}

	zen.use()
	st := store.New(machineRoot())
	if _, err := st.DB(); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	if !machinesWait(machineRoot(), st) {
		t.Error("machines that cannot be read count as none")
	}
}
