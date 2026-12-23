package pairing

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/db/dbtest"
	"github.com/fuad-daoud/relevo/internal/entry"
	"github.com/fuad-daoud/relevo/internal/installation"
	"github.com/fuad-daoud/relevo/internal/keys"
	"github.com/fuad-daoud/relevo/internal/refusal"
	"github.com/fuad-daoud/relevo/internal/remote"
)

// TestTwoHomesPair runs the two commands against real stores: both machines then know each
// other, the code is gone, and joining once more changes nothing but when they were paired.
func TestTwoHomesPair(t *testing.T) {
	zen, laptop := newHome(t, "zen"), newHome(t, "laptop")
	for range 2 {
		to := zen.offer()
		if got, err := laptop.join(to); err != nil || got.Name != "zen" {
			t.Fatalf("join = %+v, %v", got, err)
		}
		zen.trusts(laptop, false)
		laptop.trusts(zen, true)
		if p := laptop.listed()[1]; p.Address != to.Address || p.Fingerprint != to.Fingerprint {
			t.Errorf("the laptop reaches zen at %s with %s, want %+v", p.Address, p.Fingerprint, to)
		}
		if _, err := laptop.join(to); !errors.Is(err, ErrNoInvite) {
			t.Errorf("a code used twice = %v, want ErrNoInvite", err)
		}
	}
	for _, h := range []*home{zen, laptop} {
		if said := dbtest.Entries(t, h.db); len(said) != 2 {
			t.Errorf("%s tells %v, want itself and the other one", h.self().Name, said)
		}
	}
}

// TestTriesAreCountedOverARestart gives five wrong codes to a machine that is restarted after
// each. The right code is of no use after them.
func TestTriesAreCountedOverARestart(t *testing.T) {
	zen, laptop := newHome(t, "zen"), newHome(t, "laptop")
	to := zen.offer()
	wrong := to
	wrong.Code[3] ^= 1
	for try := 1; try <= MaxTries; try++ {
		if _, err := laptop.join(wrong); !errors.Is(err, ErrWrongProof) {
			t.Fatalf("wrong try %d = %v", try, err)
		}
		zen.restart()
		if invite, ok, err := zen.Invite(); err != nil || ok != (try < MaxTries) || ok && invite.Tries != try {
			t.Fatalf("after try %d the invite is %v, %t, %v", try, invite, ok, err)
		}
		zen.giveBackPort(&to, &wrong)
	}
	if _, err := laptop.join(to); !errors.Is(err, ErrNoInvite) {
		t.Errorf("the right code after the fifth wrong one = %v, want ErrNoInvite", err)
	}
	if len(zen.listed()) != 1 || len(laptop.listed()) != 1 {
		t.Error("a machine is trusted after wrong codes")
	}
}

// giveBackPort has a restarted home listen again whatever is stored, and the invitations name
// its new port.
func (h *home) giveBackPort(to ...*Invitation) {
	h.t.Helper()
	ln, err := h.bind("")
	if err != nil {
		h.t.Fatal(err)
	}
	done := make(chan struct{})
	ctx := h.t.Context()
	go func() { defer close(done); _ = ln.serve(ctx) }()
	h.stop = func() { _ = ln.srv.Close(); <-done }
	for _, v := range to {
		v.Address = h.listens()
	}
}

// TestParallelTriesOnTwoHandlesAreFive lets two processes of one machine check proofs of the
// same invite at once, as around a restart: only five are ever compared.
func TestParallelTriesOnTwoHandlesAreFive(t *testing.T) {
	zen := newHome(t, "zen")
	// The fifth try cancels the invite, and the listener would go off while others still ask.
	zen.every = time.Hour
	to := zen.offer()
	second := &home{t: t, root: zen.root}
	second.open()
	second.every = time.Hour
	t.Cleanup(second.close)
	wrong := to
	wrong.Code[0] ^= 1
	addresses := []string{to.Address}
	second.giveBackPort(&wrong)
	addresses = append(addresses, wrong.Address)

	var mu sync.Mutex
	counts := map[error]int{}
	var all sync.WaitGroup
	for n := range 12 {
		guesser := &store{self: machine(t, fmt.Sprintf("m%d", n)), fail: map[string]error{}}
		at := wrong
		at.Address = addresses[n%2]
		all.Go(func() {
			_, err := Join(t.Context(), guesser, time.Now, at)
			mu.Lock()
			defer mu.Unlock()
			for _, is := range []error{ErrWrongProof, ErrNoInvite} {
				if errors.Is(err, is) {
					counts[is]++
					return
				}
			}
			t.Errorf("a wrong code = %v", err)
		})
	}
	all.Wait()
	if counts[ErrWrongProof] != MaxTries || counts[ErrNoInvite] != 12-MaxTries {
		t.Errorf("answers = %v, want five wrong proofs and no invite after", counts)
	}
}

// TestEqualKeysGiveTheInviterANewKey pairs two machines that cloud sync gave one key. The
// second run of the same command works, what zen wrote before is under its new key, and it
// says where that has to be enrolled.
func TestEqualKeysGiveTheInviterANewKey(t *testing.T) {
	zen, laptop := newHome(t, "zen"), newHome(t, "laptop")
	zen.giveServers("contabo", "alpha")
	shared := zen.self().Key
	laptop.giveKey(shared)
	other := &home{t: t, root: zen.root}
	other.open() // a command that runs meanwhile, and has the old key in memory
	t.Cleanup(other.close)

	to := zen.offer()
	_, err := laptop.join(to)
	if !errors.Is(err, ErrStartAgain) || !strings.Contains(err.Error(), "relevo machine list") {
		t.Fatalf("the first join = %v, want ErrStartAgain and what to do on zen", err)
	}
	if len(laptop.listed()) != 1 || len(zen.listed()) != 1 {
		t.Error("a machine is trusted before the second join")
	}
	if zen.self().Key.Public.Equal(shared.Public) || !laptop.self().Key.Public.Equal(shared.Public) {
		t.Fatal("the machine that invited has to take the new key")
	}
	if err := other.db.Tx(func(t *db.Tx) error { return t.InstallationTouch(zen.self().ID, "attic", time.Now()) }); err != nil {
		t.Fatal(err)
	}
	if err := zen.Rename("zen"); err != nil {
		t.Fatal(err)
	}
	if _, err := laptop.join(to); err != nil {
		t.Fatalf("the second join = %v", err)
	}
	zen.trusts(laptop, false)
	laptop.trusts(zen, true)

	zen.keeps(shared)
	zen.restart()
	requireEnroll(t, zen, "alpha", "contabo")
	if err := zen.Enrolled([]string{"contabo", "another"}); err != nil {
		t.Fatal(err)
	}
	requireEnroll(t, zen, "alpha")
	if err := zen.Enrolled([]string{"alpha"}); err != nil {
		t.Fatal(err)
	}
	requireEnroll(t, zen)
}

// TestANewKeyThatStoppedHalfWayIsTheOneItTakes has a new key fail at each thing it does. Running
// the join again, as the refusal says, goes on with the key that is stored by then: a second new
// one would put it where the key is kept that the servers know.
func TestANewKeyThatStoppedHalfWayIsTheOneItTakes(t *testing.T) {
	for what, stored := range map[string]bool{
		"insert secret": false,
		"insert kv":     false,
		// The key is in its place, and the join does what is left.
		"update entry":            true,
		"insert setting_revision": true,
	} {
		t.Run(what, func(t *testing.T) {
			zen, laptop := newHome(t, "zen"), newHome(t, "laptop")
			zen.giveServers("contabo")
			shared := zen.self().Key
			laptop.giveKey(shared)
			to := zen.offer()
			mend := zen.breakIt(what)
			if _, err := laptop.join(to); !errors.Is(err, ErrSameKey) {
				t.Fatalf("the first join = %v, want ErrSameKey", err)
			}
			halfWay := zen.self().Key
			if halfWay.Public.Equal(shared.Public) == stored {
				t.Fatalf("another key is stored: %t, want %t", !stored, stored)
			}
			mend()
			if !stored {
				if _, err := laptop.join(to); !errors.Is(err, ErrStartAgain) {
					t.Fatalf("the second join = %v, want ErrStartAgain", err)
				}
				halfWay = zen.self().Key
			}
			if _, err := laptop.join(to); err != nil {
				t.Fatalf("the last join = %v", err)
			}
			zen.trusts(laptop, false)
			laptop.trusts(zen, true)
			if !zen.self().Key.Public.Equal(halfWay.Public) {
				t.Error("a second new key was made")
			}
			zen.keeps(shared)
			requireEnroll(t, zen, "contabo")
		})
	}
}

// replaced is a machine's store with another process at work in it: the first time the known
// machines are read, which is after the key was read and before the other machine is let in or
// saved, that process gives the machine another key.
type replaced struct {
	*Pairing
	once sync.Once
	err  error
}

func (s *replaced) Peers() ([]Peer, error) {
	s.once.Do(func() { s.err = s.config.SecretDelete(db.ClientKey) })
	if s.err != nil {
		return nil, s.err
	}
	return s.Pairing.Peers()
}

// TestAKeyThatIsReplacedMeanwhileIsNotTheOneItAnswersWith has `relevo config secret rm` run on
// zen while a join is let in. The proof that join is answered with is signed with the key zen
// had when it read it, so the join starts again rather than leave the other machine with a key
// zen no longer has.
func TestAKeyThatIsReplacedMeanwhileIsNotTheOneItAnswersWith(t *testing.T) {
	zen, desk := newHome(t, "zen"), newHome(t, "desk")
	zen.giveServers("contabo")
	old := zen.self().Key
	to := zen.offer()
	zen.halt()
	cert, tlsPair := certificate(t)
	inviter, err := NewInviter(&replaced{Pairing: zen.Pairing}, keys.Fingerprint(cert.DER), time.Now)
	if err != nil {
		t.Fatal(err)
	}
	to.Address, to.Fingerprint = serveTLS(t, tlsPair, inviter.Handler()).Listener.Addr().String(), keys.Fingerprint(cert.DER)
	if _, err := desk.join(to); !errors.Is(err, ErrStartAgain) {
		t.Fatalf("the join let in while the key changed = %v, want ErrStartAgain", err)
	}
	if zen.self().Key.Public.Equal(old.Public) {
		t.Fatal("the other process stored no new key")
	}
	if len(zen.listed()) != 1 || len(desk.listed()) != 1 {
		t.Error("a machine is trusted before the join that starts again")
	}
	if _, err := desk.join(to); err != nil {
		t.Fatalf("the same command again = %v", err)
	}
	zen.trusts(desk, false)
	desk.trusts(zen, true)
}

// TestAKeyThatIsReplacedOnTheJoinerIsNotSaved has the same on the machine that joins, after the
// hello. The other machine lets in the key the hello carried, so this one saves nothing, and
// says what puts both right: it would trust a machine that holds a key it no longer has, and
// that one will take no other key for it.
func TestAKeyThatIsReplacedOnTheJoinerIsNotSaved(t *testing.T) {
	zen, desk := newHome(t, "zen"), newHome(t, "desk")
	desk.giveServers("contabo")
	old := desk.self().Key
	to := zen.offer()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	_, err := Join(ctx, &replaced{Pairing: desk.Pairing}, time.Now, to)
	if !errors.Is(err, refusal.ErrRefused) || !strings.Contains(err.Error(), "run `relevo machine remove desk` there") ||
		!strings.Contains(err.Error(), "relevo machine renew") {
		t.Fatalf("the join whose key changed = %v, want a refusal that says what to do", err)
	}
	if desk.self().Key.Public.Equal(old.Public) {
		t.Fatal("the other process stored no new key")
	}
	if len(desk.listed()) != 1 {
		t.Error("the machine that joined trusts the other one with a key it no longer has")
	}
	for range 2 {
		if _, err := desk.join(zen.offer()); !errors.Is(err, ErrSpentThere) {
			t.Errorf("the id with another key = %v, want ErrSpentThere", err)
		}
		if _, err := zen.Remove("desk"); err != nil {
			t.Fatal(err)
		}
	}
}

// halfReplaced is a machine's store with another process that stored a new key before a join read
// it, and ended before it signed the list again.
type halfReplaced struct {
	*Pairing
	once sync.Once
	err  error
}

func (s *halfReplaced) Self() (Self, error) {
	s.once.Do(func() {
		var raw []byte
		if made, err := keys.Generate(); err != nil {
			s.err = err
		} else if raw, s.err = keys.MarshalPrivate(made); s.err == nil {
			s.err = db.SecretStore{DB: s.db}.SecretPut(db.ClientKey, raw, start)
		}
	})
	if s.err != nil {
		return Self{}, s.err
	}
	return s.Pairing.Self()
}

// TestAJoinWithAKeyThatTheListDoesNotHaveIsNotSaved has a key stored between the look at the list
// and the hello. The other machine lets that key in, so a machine that was saved here and went on
// with the key before would never be believed again. Nothing is saved, and joining again works.
func TestAJoinWithAKeyThatTheListDoesNotHaveIsNotSaved(t *testing.T) {
	zen, desk := newHome(t, "zen"), newHome(t, "desk")
	desk.works("before")
	to := zen.offer()
	if err := desk.ready(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	if _, err := Join(ctx, &halfReplaced{Pairing: desk.Pairing}, time.Now, to); !errors.Is(err, ErrUnfinished) {
		t.Errorf("the join = %v, want ErrUnfinished", err)
	}
	if all := desk.listed(); len(all) != 1 {
		t.Errorf("it knows %+v, want nobody", all)
	}
	pair(t, zen, desk)
	zen.trusts(desk, false)
	desk.trusts(zen, true)
	desk.works("after")
	zen.gets(desk)
}

// TestARemovalThatArrivedCanBeSaidAgain has a machine get the removal of one that it has more of.
// It says which, and the same command there, by name or id, gives the others the rest.
func TestARemovalThatArrivedCanBeSaidAgain(t *testing.T) {
	for _, byID := range []bool{false, true} {
		zen, laptop, tower := newHome(t, "zen"), newHome(t, "laptop"), newHome(t, "tower")
		pair(t, zen, laptop)
		pair(t, tower, zen)
		tower.gets(zen)
		laptop.gets(zen)
		laptop.gets(tower)
		tower.gets(laptop)
		zen.works("late")
		laptop.gets(zen)
		if _, err := tower.Remove("zen"); err != nil {
			t.Fatal(err)
		}
		laptop.gets(tower)
		cut := func(want ...string) {
			t.Helper()
			all, err := laptop.db.MachinesCutOff()
			var got []string
			for _, m := range all {
				got = append(got, m.Name)
			}
			if err != nil || !slices.Equal(got, want) {
				t.Errorf("MachinesCutOff = %v, %v, want %v", got, err, want)
			}
		}
		cut("zen")
		as := "zen"
		if byID {
			as = zen.self().ID
		}
		if _, err := laptop.Remove(as); err != nil {
			t.Fatal(err)
		}
		cut()
		tower.gets(laptop)
		if _, ok, err := tower.db.BindingByID("late"); err != nil || !ok {
			t.Errorf("tower has the late change: %t, %v", ok, err)
		}
		if a, b := dbtest.SharedRows(t, laptop.db), dbtest.SharedRows(t, tower.db); !slices.Equal(a, b) {
			t.Errorf("the rows differ:\n%q\n%q", a, b)
		}
	}
}

// TestAKeyThatWasRemovedIsNotTheOneItAnswersWith has this machine's key gone after it answered.
// Neither side keeps the other: the next command makes another key, and the join starts again.
func TestAKeyThatWasRemovedIsNotTheOneItAnswersWith(t *testing.T) {
	zen := newHome(t, "zen")
	zen.offer()
	zen.halt()
	invite, _, err := zen.Invite()
	if err != nil {
		t.Fatal(err)
	}
	me := zen.self().Key.Public
	if err := (db.SecretStore{DB: zen.db}).SecretDelete(db.ClientKey); err != nil {
		t.Fatal(err)
	}
	other := machine(t, "laptop")
	peer := Peer{ID: other.ID, Name: other.Name, Key: other.Key.Public, PairedAt: start}
	if err := zen.letIn(invite.ID, peer, me); !errors.Is(err, ErrStartAgain) {
		t.Errorf("letting it in = %v, want ErrStartAgain", err)
	}
	if err := zen.SavePeer(peer, me); !errors.Is(err, ErrStartAgain) {
		t.Errorf("saving it = %v, want ErrStartAgain", err)
	}
	if peers, err := zen.db.Peers(); err != nil || len(peers) != 0 {
		t.Errorf("peers = %v, %v, want none", peers, err)
	}
}

// keeps holds h to have put that key aside.
func (h *home) keeps(old keys.Keypair) {
	h.t.Helper()
	raw, ok, err := h.db.SecretGet(oldClientKey)
	if err != nil || !ok {
		h.t.Fatalf("the old key: %t, %v", ok, err)
	}
	if key, err := keys.ParsePrivate(raw); err != nil || !key.Public.Equal(old.Public) {
		h.t.Errorf("the kept key is another one: %v", err)
	}
}

func requireEnroll(t *testing.T, h *home, want ...string) {
	t.Helper()
	servers, line, err := h.ToEnroll()
	if err != nil || !slices.Equal(servers, want) {
		t.Errorf("servers to enroll on = %v, %v, want %v", servers, err, want)
	}
	wantLine := ""
	if len(want) > 0 {
		wantLine = keys.MarshalPublic(h.self().Key.Public, h.self().Name)
	}
	if line != wantLine {
		t.Errorf("the line = %q, want %q", line, wantLine)
	}
}

// TestNoNewKeyAfterAPairing pins that a machine which was paired keeps its key, also once the
// other one was removed: that one has entries under it.
func TestNoNewKeyAfterAPairing(t *testing.T) {
	zen, laptop, desk := newHome(t, "zen"), newHome(t, "laptop"), newHome(t, "desk")
	pair(t, zen, laptop)
	if _, err := zen.Remove("laptop"); err != nil {
		t.Fatal(err)
	}
	was := zen.self().Key
	desk.giveKey(was)
	_, err := desk.join(zen.offer())
	if !errors.Is(err, ErrSameKey) || !strings.Contains(err.Error(), "relevo config secret rm client.key") {
		t.Errorf("join = %v, want ErrSameKey and the command that helps", err)
	}
	if !zen.self().Key.Public.Equal(was.Public) || len(zen.listed()) != 1 {
		t.Error("zen changed")
	}
	zen.verifies()

	// What the refusal says to do: the desk takes the new key, and signs all it wrote with it.
	if err := desk.config.SecretDelete(db.ClientKey); err != nil {
		t.Fatal(err)
	}
	pair(t, zen, desk)
	zen.trusts(desk, false)
	desk.trusts(zen, true)
}

// TestRekeyRefusesWhileAServerWorks pins the refusal, and that it leaves the key alone.
func TestRekeyRefusesWhileAServerWorks(t *testing.T) {
	zen := newHome(t, "zen")
	now := time.Now()
	if err := zen.db.Tx(func(t *db.Tx) error {
		return t.BindingSave(db.BindingWrite{
			Binding: db.Binding{ID: "far", Name: "far", State: "active", Round: 1, Server: "contabo", Doc: "{}", CreatedAt: now},
			Rounds:  []db.Round{{Number: 1, StartedAt: now, Outcome: db.OutcomeOpen}},
			Events:  []db.Event{{Seq: 1, TS: now, Round: 1, Direction: "to_builder", Kind: "prompt", Entry: `{"kind":"prompt"}`}},
		})
	}); err != nil {
		t.Fatal(err)
	}
	was := zen.self().Key
	if err := zen.Rekey(was.Public); !errors.Is(err, db.ErrOpenOnServer) {
		t.Fatalf("Rekey = %v, want ErrOpenOnServer", err)
	}
	if !zen.self().Key.Public.Equal(was.Public) {
		t.Error("the key changed")
	}
	zen.restart()
	zen.verifies()
}

// saying is what a list says of another machine, in order.
func (h *home) saying(id string) (out []string) {
	h.t.Helper()
	for _, e := range dbtest.Entries(h.t, h.db) {
		if e.Kind == entry.KindMachine && e.Key == id {
			out = append(out, string(e.Value))
		}
	}
	return out
}

// TestRemoveAndComeBack pins a removal: told with the last number held, the peer gone, its
// client id and the servers returned, and the same once more when it is asked again. Its name is
// free, and it never comes back, under its id or with its key.
func TestARemovedMachineStaysOut(t *testing.T) {
	zen, laptop := newHome(t, "zen"), newHome(t, "laptop")
	zen.giveServers("contabo")
	pair(t, zen, laptop)
	them := laptop.self()
	want := Gone{ID: them.ID, Name: "laptop", Client: remote.IDOf(them.Key.Public), Servers: []string{"contabo"}}
	for _, by := range []string{"LAPTOP", them.ID} {
		if got, err := zen.Remove(by); err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("Remove(%s) = %+v, %v, want %+v", by, got, err, want)
		}
	}
	if len(zen.listed()) != 1 {
		t.Errorf("zen lists %+v", zen.listed())
	}
	if said := zen.saying(them.ID); len(said) != 2 || !strings.Contains(said[1], `"state":"removed"`) {
		t.Errorf("the list says %v, want it in and then out", said)
	}
	if _, ok, err := zen.Key(them.ID); err != nil || ok {
		t.Errorf("a removed machine has a key: %t, %v", ok, err)
	}

	wiped := newHome(t, "laptop")
	if _, err := wiped.join(zen.offer()); err != nil {
		t.Fatalf("a wiped machine under the old name = %v", err)
	}
	sameKey := newHome(t, "desk")
	sameKey.giveKey(them.Key)
	for name, h := range map[string]*home{"the machine": laptop, "its key under another id": sameKey} {
		for range 2 {
			if _, err := h.join(zen.offer()); !errors.Is(err, ErrSpentThere) || !strings.Contains(err.Error(), "relevo machine renew") {
				t.Errorf("%s joins again = %v, want ErrSpentThere and what to do", name, err)
			}
			h.restart()
		}
	}
	if got, err := zen.Remove("laptop"); err != nil || got.ID != wiped.self().ID {
		t.Errorf("Remove took %+v, %v, want the one that is in", got, err)
	}
	// Nor does this machine join one that it removed.
	if _, err := zen.join(laptop.offer()); !errors.Is(err, ErrSpentHere) {
		t.Errorf("joining a machine that was removed here = %v, want ErrSpentHere", err)
	}
	if len(zen.listed()) != 1 {
		t.Errorf("zen lists %+v, want itself", zen.listed())
	}
}

// TestRemoveNeedsNoKeyAndNoSettings takes a machine out where this one's own key and settings
// cannot be read: it must not stay trusted for that.
func TestRemoveNeedsNoKeyAndNoSettings(t *testing.T) {
	zen, laptop := newHome(t, "zen"), newHome(t, "laptop")
	pair(t, zen, laptop)
	zen.halt()
	client := string(remote.IDOf(laptop.self().Key.Public))
	mendKey, mendSettings := zen.breakIt("read secret"), zen.breakIt("read setting")
	gone, err := zen.Remove("laptop")
	if err == nil || !strings.Contains(err.Error(), "was removed") || !strings.Contains(err.Error(), "relevo serve revoke "+client) {
		t.Errorf("Remove = %v, want that it is done and what is left to run", err)
	}
	if gone.Name != "laptop" || string(gone.Client) != client {
		t.Errorf("Gone = %+v", gone)
	}
	if _, ok, err := zen.Key(gone.ID); err != nil || ok {
		t.Errorf("the machine is still trusted: %t, %v", ok, err)
	}
	mendSettings()
	mendKey()
	if again, err := zen.Remove("laptop"); err != nil || string(again.Client) != client {
		t.Errorf("once more = %+v, %v", again, err)
	}
}

// TestRemoveNamesOneMachine pins what Remove refuses, with what to run instead.
func TestRemoveNamesOneMachine(t *testing.T) {
	zen := newHome(t, "zen")
	for _, id := range []string{"01ONE", "01TWO"} {
		key, err := keys.Generate()
		if err != nil {
			t.Fatal(err)
		}
		if err := zen.SavePeer(Peer{ID: id, Name: "desk", Key: key.Public, PairedAt: start}, zen.self().Key.Public); err != nil {
			t.Fatal(err)
		}
	}
	for arg, want := range map[string]string{
		"nobody": "relevo machine list", "": "relevo machine list",
		"Zen": "is this machine", zen.self().ID: "is this machine",
		"desk": "01ONE, 01TWO",
	} {
		if _, err := zen.Remove(arg); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Remove(%q) = %v, want a refusal with %q", arg, err, want)
		}
	}
	if _, err := zen.Remove("01ONE"); err != nil {
		t.Fatal(err)
	}
	if got, err := zen.Remove("desk"); err != nil || got.ID != "01TWO" {
		t.Errorf("Remove(desk) = %+v, %v, want the one that is left", got, err)
	}
	if _, err := zen.Remove("desk"); err == nil || !strings.Contains(err.Error(), "01ONE, 01TWO") {
		t.Errorf("Remove(desk) with both out = %v, want a refusal", err)
	}
}

// TestMachinesThatAreNotPeers pins the list: a join that did not finish is there without a
// key and can be removed, one another machine brought is there and no peer, one that was
// taken out elsewhere is there until it is removed here too, and one that only wrote rows
// is not there.
func TestMachinesThatAreNotPeers(t *testing.T) {
	zen := newHome(t, "zen")
	key, other, fresh := machine(t, "a").Key, machine(t, "b").Key, machine(t, "c").Key.Public
	half := Peer{ID: "01HALF", Name: "half", Key: machine(t, "d").Key.Public, PairedAt: start}
	if err := errors.Join(
		zen.db.Private().Tx(func(t *db.Tx) error { return t.PeerPut(half.row()) }),
		zen.SavePeer(Peer{ID: "01OUT", Name: "out", Key: key.Public, PairedAt: start}, zen.self().Key.Public),
		zen.db.Tx(func(t *db.Tx) error {
			return errors.Join(
				t.InstallationTouch("01ROWS", "rows", start),
				t.MachinePair(start, "01VIA", "via", keys.MarshalPublic(other.Public, "")),
				t.MachineUnpair(start, "01OUT"),
			)
		}),
	); err != nil {
		t.Fatal(err)
	}
	got := map[string]State{}
	for _, m := range zen.listed() {
		got[m.ID] = m.State
		if _, ok, err := zen.Key(m.ID); err != nil || ok {
			t.Errorf("%s has a key to ask with: %t, %v", m.ID, ok, err)
		}
	}
	want := map[string]State{zen.self().ID: This, "01HALF": JoinAgain, "01OUT": Removed, "01VIA": Through}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("the list = %v, want %v", got, want)
	}
	if waits, err := zen.Waiting(); err != nil || !waits {
		t.Errorf("Waiting = %t, %v, want true: the join of one can still be running", waits, err)
	}
	known, err := zen.Peers()
	if err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		p            Peer
		spent, named bool
	}{
		"a name that is in use":        {Peer{ID: "01NEW", Name: "VIA", Key: fresh}, false, true},
		"the name of a removed one":    {Peer{ID: "01NEW", Name: "out", Key: fresh}, false, false},
		"the key of a removed one":     {Peer{ID: "01NEW", Name: "new", Key: key.Public}, true, false},
		"the id of a removed one":      {Peer{ID: "01OUT", Name: "out", Key: key.Public}, true, false},
		"one that did not finish":      {half, false, false},
		"one that came through others": {Peer{ID: "01VIA", Name: "via", Key: other.Public}, false, false},
	} {
		if spent, named := clash(known, c.p); spent != c.spent || named != c.named {
			t.Errorf("%s: clash = %t, %t, want %t, %t", name, spent, named, c.spent, c.named)
		}
	}
	if got, err := zen.Remove("01HALF"); err != nil || got.Client != "" || got.Servers != nil {
		t.Errorf("Remove(01HALF) = %+v, %v", got, err)
	}
	if waits, err := zen.Waiting(); err != nil || waits {
		t.Errorf("Waiting = %t, %v, want false: nothing is left that connects", waits, err)
	}
	if _, err := zen.Remove("out"); err != nil {
		t.Errorf("Remove(out) = %v", err)
	}
	if left := zen.listed(); len(left) != 2 {
		t.Errorf("left are %+v, want this one and 01VIA", left)
	}
}

// TestRename pins that the name is in the file and told once, what is refused, and that a name
// of another machine is not taken.
func TestRename(t *testing.T) {
	zen, laptop := newHome(t, "zen"), newHome(t, "laptop")
	pair(t, zen, laptop)
	id := zen.self().ID
	for _, name := range []string{"", "a b", "-x", "zen;rm", "LapTop"} {
		if err := zen.Rename(name); err == nil {
			t.Errorf("Rename(%q) is not refused", name)
		}
	}
	if zen.self().Name != "zen" {
		t.Fatalf("a refused name is stored: %s", zen.self().Name)
	}
	before := len(zen.saying(id))
	for range 2 {
		if err := zen.Rename("attic"); err != nil {
			t.Fatal(err)
		}
	}
	if said := zen.saying(id); len(said) != before+1 || !strings.Contains(said[before], `"name":"attic"`) {
		t.Errorf("the list says %v", said)
	}
	if inst, _, err := installation.Read(zen.root); err != nil || inst.ID != id || inst.Label != "attic" {
		t.Errorf("the file has %+v, %v", inst, err)
	}
	if err := installation.Rename(zen.root, "shed"); err != nil { // and the process stopped here
		t.Fatal(err)
	}
	if err := zen.Rename("shed"); err != nil {
		t.Fatal(err)
	}
	if said := zen.saying(id); len(said) != before+2 {
		t.Errorf("the list says %v, want the name the file had", said)
	}
}

// TestAMachineThatCannotSayWhoItIsOffersNothing pins that an invite is not made, and nothing
// listens, where this machine has no name, key or id it can present.
func TestAMachineThatCannotSayWhoItIsOffersNothing(t *testing.T) {
	file := func(h *home) string { return filepath.Join(h.root, installation.FileName) }
	for name, c := range map[string]struct {
		spoil func(h *home) error
		says  string
	}{
		"a name that is none": {func(h *home) error {
			raw, err := os.ReadFile(file(h))
			if err != nil {
				return err
			}
			return os.WriteFile(file(h), bytes.ReplaceAll(raw, []byte(`"zen"`), []byte(`"z n"`)), 0o600)
		}, "relevo machine rename"},
		"no file":     {func(h *home) error { return os.Remove(file(h)) }, installation.FileName},
		"half a file": {func(h *home) error { return os.WriteFile(file(h), []byte("{"), 0o600) }, installation.FileName},
		"no key": {func(h *home) error {
			return h.db.Private().Tx(func(t *db.Tx) error { return t.SecretDelete(db.ClientKey) })
		}, "was removed"},
		"half a key": {func(h *home) error {
			return db.SecretStore{DB: h.db}.SecretPut(db.ClientKey, []byte("half a private key"), start)
		}, "cannot be read"},
	} {
		t.Run(name, func(t *testing.T) {
			zen := newHome(t, "zen")
			if err := c.spoil(zen); err != nil {
				t.Fatal(err)
			}
			if _, err := zen.Offer(OfferOptions{Address: "127.0.0.1"}); err == nil || !strings.Contains(err.Error(), c.says) {
				t.Errorf("Offer = %v, want %q in it", err, c.says)
			}
		})
	}
}

// TestAnInviteThatWasReplacedIsNotChanged pins the stored half of one invite taking the place
// of another: a try or a right proof for the old one touches nothing of the new one.
func TestAnInviteThatWasReplacedIsNotChanged(t *testing.T) {
	zen := newHome(t, "zen")
	zen.offer()
	old, _, err := zen.Invite()
	if err != nil {
		t.Fatal(err)
	}
	zen.offer()
	drop := func(Invite) (Invite, bool) { return Invite{}, false }
	if err := zen.ChangeInvite(old.ID, drop); !errors.Is(err, ErrNoInvite) {
		t.Errorf("ChangeInvite of the old one = %v, want ErrNoInvite", err)
	}
	if err := zen.Admit(old.ID, Peer{ID: "x", PairedAt: start}, zen.self().Key.Public); !errors.Is(err, ErrNoInvite) {
		t.Errorf("Admit for the old one = %v, want ErrNoInvite", err)
	}
	if left, ok, err := zen.Invite(); err != nil || !ok || left.ID == old.ID || left.Tries != 0 {
		t.Errorf("the new invite = %v, %t, %v, want it untouched", left, ok, err)
	}
	// With no listener to delete it once its time is over, it still keeps nobody waiting.
	zen.halt()
	zen.now = func() time.Time { return time.Now().Add(Life) }
	if waits, err := zen.Waiting(); err != nil || waits {
		t.Errorf("Waiting = %t, %v for an invite that has run out", waits, err)
	}
	if peers, err := zen.Peers(); err != nil || len(peers) != 0 {
		t.Errorf("Peers = %v, %v, want none", peers, err)
	}
}

// TestAStoredCodeThatIsNoneLetsNobodyIn pins an invite whose code is not whole: a short one
// would be a code that is easier to find.
func TestAStoredCodeThatIsNoneLetsNobodyIn(t *testing.T) {
	zen := newHome(t, "zen")
	for _, code := range [][]byte{{}, []byte("short"), make([]byte, 17)} {
		if err := zen.db.Private().Tx(func(t *db.Tx) error {
			return t.InvitePut(db.Invite{ID: "i", Code: code, ExpiresAt: time.Now().Add(Life)})
		}); err != nil {
			t.Fatal(err)
		}
		if _, ok, err := zen.Invite(); err == nil || ok {
			t.Errorf("a code of %d bytes is an invite", len(code))
		}
		if err := zen.Admit("i", Peer{ID: "x", PairedAt: start}, zen.self().Key.Public); err == nil {
			t.Errorf("a code of %d bytes lets a machine in", len(code))
		}
		if err := zen.db.Private().Tx(func(t *db.Tx) error { return t.InviteDelete("i") }); err != nil {
			t.Fatal(err)
		}
	}
}
