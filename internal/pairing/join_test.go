package pairing

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/keys"
)

// nobodyJoined holds a refusal to what it must leave behind: no peer, nothing
// announced.
func (w *world) nobodyJoined(joiner *store) {
	w.t.Helper()
	if len(w.store.peerList()) != 0 || len(w.store.announced) != 0 {
		w.t.Errorf("the inviter saved %v and announced %v after a refusal", w.store.peerList(), w.store.announced)
	}
	if joiner != nil && len(joiner.peerList()) != 0 {
		w.t.Errorf("the joiner saved %v after a refusal", joiner.peerList())
	}
}

func TestJoinPairsTwoMachines(t *testing.T) {
	w := newWorld(t)
	laptop := joinerStore(machine(t, "laptop"))
	w.clock.add(Life - 1)
	got, err := w.join(laptop)
	if err != nil {
		t.Fatal(err)
	}
	zen := Peer{
		ID: w.store.self.ID, Name: "zen", Key: w.store.self.Key.Public,
		Address: w.to.Address, Fingerprint: w.to.Fingerprint, Dials: true, PairedAt: w.clock.now(),
	}
	if !samePeer(got, zen) || len(laptop.peers) != 1 || !samePeer(laptop.peers[0], zen) {
		t.Errorf("the joiner returned %+v and saved %+v, want %+v", got, laptop.peers, zen)
	}
	want := Peer{ID: laptop.self.ID, Name: "laptop", Key: laptop.self.Key.Public, PairedAt: w.clock.now()}
	if len(w.store.peers) != 1 || !samePeer(w.store.peers[0], want) || len(w.store.announced) != 1 || !samePeer(w.store.announced[0], want) {
		t.Errorf("the inviter saved %+v and announced %+v, want %+v", w.store.peers, w.store.announced, want)
	}
	if wrote := w.store.wrote(); !slices.Equal(wrote, []string{"admit", "announce"}) {
		t.Errorf("the inviter wrote %v, want the peer and then its announcement", wrote)
	}
	if w.store.invite != nil {
		t.Error("the invite is still there after a join")
	}
}

func TestJoinRefusals(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, w *world, laptop *store, to *Invitation)
		want  error
		// tries on the invite afterwards, or -1 when it is gone.
		tries int
	}{
		{"wrong code", func(_ *testing.T, _ *world, _ *store, to *Invitation) { to.Code[0] ^= 1 }, ErrWrongProof, 1},
		{"used code", func(t *testing.T, w *world, _ *store, _ *Invitation) {
			if _, err := w.join(joinerStore(machine(t, "desk"))); err != nil {
				t.Fatal(err)
			}
			w.store.peers, w.store.announced = nil, nil
		}, ErrNoInvite, -1},
		{"expired code", func(_ *testing.T, w *world, _ *store, _ *Invitation) { w.clock.add(Life) }, ErrNoInvite, 0},
		{"right code after the fifth wrong try", func(_ *testing.T, w *world, laptop *store, to *Invitation) {
			wrong := *to
			wrong.Code[15] ^= 1
			for try := 1; try <= 5; try++ {
				if _, err := w.joinWith(laptop, wrong); !errors.Is(err, ErrWrongProof) {
					w.t.Errorf("wrong try %d: %v", try, err)
				}
			}
		}, ErrNoInvite, -1},
		{"right code after four wrong tries joins", func(_ *testing.T, w *world, laptop *store, to *Invitation) {
			wrong := *to
			wrong.Code[15] ^= 1
			for range 4 {
				_, _ = w.joinWith(laptop, wrong)
			}
		}, nil, -1},
		{"a certificate the command does not name", func(_ *testing.T, _ *world, _ *store, to *Invitation) {
			to.Fingerprint = keys.Fingerprint([]byte("another"))
		}, ErrOtherCertificate, 0},
		// A machine in between with its own certificate, named by a changed command.
		{"a certificate the inviter does not have", func(_ *testing.T, w *world, _ *store, _ *Invitation) {
			w.inviter.fingerprint = keys.Fingerprint([]byte("another"))
		}, ErrWrongProof, 1},
		{"older version", func(_ *testing.T, w *world, _ *store, _ *Invitation) { w.store.self.Version = 2 }, ErrVersion, 0},
		{"newer version", func(_ *testing.T, _ *world, laptop *store, _ *Invitation) { laptop.self.Version = 2 }, ErrVersion, 0},
		{"a name changed on its way to the inviter", func(_ *testing.T, w *world, _ *store, _ *Invitation) {
			w.around = changeRequest(`"name":"laptop"`, `"name":"desk"`)
		}, ErrWrongProof, 1},
		{"a name changed on its way to the joiner", func(_ *testing.T, w *world, _ *store, _ *Invitation) {
			w.around = changeAnswer(`"name":"zen"`, `"name":"attic"`)
		}, ErrWrongProof, 1},
		{"a copy of the inviter", func(_ *testing.T, w *world, laptop *store, _ *Invitation) { laptop.self = w.store.self }, ErrSameMachine, 0},
		{"the same id", func(_ *testing.T, w *world, laptop *store, _ *Invitation) { laptop.self.ID = w.store.self.ID }, ErrSameMachine, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(t)
			laptop := joinerStore(machine(t, "laptop"))
			to := w.to
			tc.setup(t, w, laptop, &to)
			if _, err := w.joinWith(laptop, to); !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if tc.want != nil {
				w.nobodyJoined(laptop)
			}
			if got := w.store.tries(); got != tc.tries {
				t.Errorf("tries = %d, want %d", got, tc.tries)
			}
		})
	}
}

// TestAnAddressThatIsNoneIsTold joins an address that no request can be made to. The error is
// about the address, and does not send the owner to look at the network.
func TestAnAddressThatIsNoneIsTold(t *testing.T) {
	laptop := newHome(t, "laptop")
	_, err := laptop.join(Invitation{Address: "not an address:1"})
	if err == nil || !strings.Contains(err.Error(), "not%20an%20address") || strings.Contains(err.Error(), "reach the other machine") {
		t.Errorf("Join = %v, want the address named", err)
	}
	if peers, err := laptop.db.Peers(); err != nil || len(peers) != 0 {
		t.Errorf("peers = %v, %v, want none", peers, err)
	}
}

// TestARefusalNamesTheCommandToRun pins the reasons that only the owner can put right.
func TestARefusalNamesTheCommandToRun(t *testing.T) {
	for want, refusals := range map[string][]error{
		"`relevo machine invite`":              {ErrNoInvite, ErrUnfinished, ErrSameMachine},
		"`relevo machine join`":                {ErrSameMachine},
		"`relevo machine rename <name>`":       {ErrSameName},
		"`relevo machine remove <name>`":       {ErrKnownThere, ErrKnownHere},
		"relevo machine renew":                 {ErrSpentThere, ErrSpentHere},
		"`relevo config secret rm client.key`": {ErrSameKey},
	} {
		for _, err := range refusals {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%q does not name %s", err, want)
			}
		}
	}
}

func changeRequest(from, to string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			raw = bytes.Replace(raw, []byte(from), []byte(to), 1)
			r.Body, r.ContentLength = io.NopCloser(bytes.NewReader(raw)), int64(len(raw))
			next.ServeHTTP(w, r)
		})
	}
}

type changedWriter struct {
	http.ResponseWriter
	from, to string
}

func (w changedWriter) Write(p []byte) (int, error) {
	_, err := w.ResponseWriter.Write([]byte(strings.Replace(string(p), w.from, w.to, 1)))
	return len(p), err
}

func changeAnswer(from, to string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { next.ServeHTTP(changedWriter{w, from, to}, r) })
	}
}

func TestTheVersionRefusalNamesTheOlderMachine(t *testing.T) {
	for _, tc := range []struct {
		zen, laptop int
		want        string
	}{{2, 1, "zen speaks 2, this machine 1; upgrade this machine"}, {1, 2, "zen speaks 1, this machine 2; upgrade zen"}} {
		w := newWorld(t)
		laptop := joinerStore(machine(t, "laptop"))
		w.store.self.Version, laptop.self.Version = tc.zen, tc.laptop
		if _, err := w.join(laptop); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("err = %v, want it to say %q", err, tc.want)
		}
	}
}

// TestAReplayedProofIsRefused sends a recorded right proof again while the invite
// is still valid, once the reason that kept its machine out is gone.
func TestAReplayedProofIsRefused(t *testing.T) {
	w := newWorld(t)
	w.store.peers = []Peer{{ID: "01JOLD", Name: "laptop", Key: fixedKey(6).Public}}
	h := w.hand(machine(t, "laptop"))
	h.sayHello()
	recorded := h.request(w.code, w.to.Fingerprint)
	if got := h.prove(recorded); got != "known" {
		t.Fatalf("the first proof = %q, want known", got)
	}
	w.store.mu.Lock()
	w.store.peers = nil
	w.store.mu.Unlock()
	if got := h.prove(recorded); got != "start_again" {
		t.Errorf("the same proof again = %q, want start_again", got)
	}
	w.nobodyJoined(nil)
	// The same proof under a new hello is over another nonce.
	old := *h
	h.sayHello()
	replayed := bytes.Replace(recorded, mustJSON(old.them.Nonce), mustJSON(h.them.Nonce), 1)
	if bytes.Equal(replayed, recorded) {
		t.Fatal("the nonce of the replayed proof did not change")
	}
	if got := h.prove(replayed); got != "wrong_proof" {
		t.Errorf("the same proof for a new hello = %q, want wrong_proof", got)
	}
	w.nobodyJoined(nil)
	if got := w.store.tries(); got != 1 {
		t.Errorf("tries = %d, want 1: a proof nothing was compared with is no guess", got)
	}
}

func TestEqualNamesAreRefused(t *testing.T) {
	for _, name := range []string{"zen", "Zen"} {
		w := newWorld(t)
		other := joinerStore(machine(t, "laptop"))
		other.self.Name = name
		if _, err := w.join(other); !errors.Is(err, ErrSameName) {
			t.Errorf("joining as %s = %v, want ErrSameName", name, err)
		}
		w.nobodyJoined(other)
		other.self.Name = "laptop"
		if _, err := w.join(other); err != nil {
			t.Errorf("the same code after the rename: %v", err)
		}
	}
}

func TestEqualKeysGiveTheInviterANewOne(t *testing.T) {
	w := newWorld(t)
	laptop := joinerStore(machine(t, "laptop"))
	laptop.self.Key = w.store.self.Key
	fresh := fixedKey(5)
	w.store.newKey = &fresh
	if _, err := w.join(laptop); !errors.Is(err, ErrStartAgain) {
		t.Fatalf("err = %v, want ErrStartAgain", err)
	}
	w.nobodyJoined(laptop)
	if got := w.store.wrote(); !slices.Equal(got, []string{"rekey"}) || w.store.tries() != 0 {
		t.Errorf("wrote %v with %d tries, want one new key and a code that stays valid", got, w.store.tries())
	}
	got, err := w.join(laptop)
	if err != nil {
		t.Fatalf("the same code after the new key: %v", err)
	}
	if !got.Key.Equal(fresh.Public) {
		t.Error("the joiner saved another key than the inviter's new one")
	}
}

// TestTwoMachinesWithTheInvitersKeyMakeItTakeOneNewKey pins that a hello answered
// with the old key is void once there is a new one.
func TestTwoMachinesWithTheInvitersKeyMakeItTakeOneNewKey(t *testing.T) {
	w := newWorld(t)
	fresh := fixedKey(5)
	w.store.newKey = &fresh
	var hands []*hand
	for _, name := range []string{"laptop", "desk"} {
		self := machine(t, name)
		self.Key = w.store.self.Key
		h := w.hand(self)
		h.sayHello()
		hands = append(hands, h)
	}
	var wg sync.WaitGroup
	for _, h := range hands {
		body := h.request(w.code, w.to.Fingerprint)
		wg.Go(func() {
			if got := h.prove(body); got != "start_again" {
				t.Errorf("refused with %q, want start_again", got)
			}
		})
	}
	wg.Wait()
	if got := w.store.wrote(); !slices.Equal(got, []string{"rekey"}) {
		t.Errorf("wrote %v, want one new key", got)
	}
}

func TestEqualKeysAreRefusedWhenNoNewOneCanBeMade(t *testing.T) {
	w := newWorld(t)
	laptop := joinerStore(machine(t, "laptop"))
	laptop.self.Key = w.store.self.Key
	w.store.fail["rekey"] = errors.New("a round is open on contabo")
	_, err := w.join(laptop)
	if !errors.Is(err, ErrSameKey) {
		t.Fatalf("err = %v, want ErrSameKey", err)
	}
	if strings.Contains(err.Error(), "contabo") {
		t.Errorf("the joiner is told what the inviter's store said: %v", err)
	}
	if !strings.Contains(logs.String(), "a round is open on contabo") {
		t.Error("the inviter's log does not say why no key was made")
	}
	w.nobodyJoined(laptop)
}

// TestTheRefusalsAfterARightProofComeInOrder takes away one reason at a time.
func TestTheRefusalsAfterARightProofComeInOrder(t *testing.T) {
	w := newWorld(t)
	fresh := fixedKey(5)
	w.store.newKey = &fresh
	other := joinerStore(w.store.self)
	other.self.Version = 2
	laptop := machine(t, "laptop")
	w.store.peers = []Peer{{ID: "01JOLD", Name: "laptop", Key: fixedKey(6).Public}}
	for _, step := range []struct {
		want error
		fix  func()
	}{
		{ErrVersion, func() { other.self.Version = 1 }},
		{ErrSameMachine, func() { other.self.ID = laptop.ID }},
		{ErrSameName, func() { other.self.Name = laptop.Name }},
		{ErrStartAgain, func() {}},
		{ErrKnownThere, func() { w.store.peers = nil }},
		{nil, nil},
	} {
		if _, err := w.join(other); !errors.Is(err, step.want) {
			t.Fatalf("err = %v, want %v", err, step.want)
		}
		if step.fix != nil {
			step.fix()
		}
	}
}

// TestAMachineThatLooksLikeAKnownOneIsRefused tells a name, which either of the two can change,
// from an id and a key, which are used up.
func TestAMachineThatLooksLikeAKnownOneIsRefused(t *testing.T) {
	laptop := machine(t, "laptop")
	for name, c := range map[string]struct {
		known Peer
		want  error
	}{
		"the id with another key":  {Peer{ID: laptop.ID, Name: "attic", Key: fixedKey(6).Public}, ErrSpentThere},
		"the key with another id":  {Peer{ID: "01JATTIC", Name: "attic", Key: laptop.Key.Public}, ErrSpentThere},
		"the same, removed":        {Peer{ID: laptop.ID, Key: laptop.Key.Public, Removed: true}, ErrSpentThere},
		"a removed id without key": {Peer{ID: laptop.ID, Removed: true}, ErrSpentThere},
		"a removed one's key":      {Peer{ID: "01JATTIC", Key: laptop.Key.Public, Removed: true}, ErrSpentThere},
		"the name":                 {Peer{ID: "01JATTIC", Name: "LAPTOP", Key: fixedKey(6).Public}, ErrKnownThere},
	} {
		w, known := newWorld(t), c.known
		w.store.peers = []Peer{known}
		s := joinerStore(laptop)
		if _, err := w.join(s); !errors.Is(err, c.want) {
			t.Errorf("%s: err = %v, want %v", name, err, c.want)
		}
		if len(s.peers) != 0 || len(w.store.peers) != 1 || !samePeer(w.store.peers[0], known) || w.store.tries() != 0 {
			t.Errorf("%s: the refusal changed something", name)
		}
	}
}

// TestTheJoinerKnowsAnotherMachineByThatName pins that the joiner decides before
// it proves anything, since the proof makes the other machine save it.
func TestTheJoinerKnowsAnotherMachineByThatName(t *testing.T) {
	w := newWorld(t)
	laptop := joinerStore(machine(t, "laptop"))
	laptop.peers = []Peer{{ID: "01JOLD", Name: "zen", Key: fixedKey(6).Public}}
	if _, err := w.join(laptop); !errors.Is(err, ErrKnownHere) {
		t.Fatalf("err = %v, want ErrKnownHere", err)
	}
	if !slices.Equal(w.path, []string{HelloPath}) || len(w.store.peers) != 0 {
		t.Errorf("the joiner asked for %v and the inviter saved %v", w.path, w.store.peers)
	}
}

// TestTheJoinerRefusesAMachineThatIsUsedUp pins the same for what the joiner knows of the other
// machine's id and key.
func TestTheJoinerRefusesAMachineThatIsUsedUp(t *testing.T) {
	for name, known := range map[string]func(zen Self) Peer{
		"removed":                 func(zen Self) Peer { return Peer{ID: zen.ID, Key: zen.Key.Public, Removed: true} },
		"the id with another key": func(zen Self) Peer { return Peer{ID: zen.ID, Name: "zen", Key: fixedKey(6).Public} },
	} {
		w := newWorld(t)
		laptop := joinerStore(machine(t, "laptop"))
		laptop.peers = []Peer{known(w.store.self)}
		if _, err := w.join(laptop); !errors.Is(err, ErrSpentHere) {
			t.Errorf("%s: err = %v, want ErrSpentHere", name, err)
		}
		if !slices.Equal(w.path, []string{HelloPath}) || len(w.store.peers) != 0 {
			t.Errorf("%s: the joiner asked for %v and the inviter saved %v", name, w.path, w.store.peers)
		}
	}
}

// TestALostAnswerIsMendedByJoiningAgain loses the answer that lets the joiner in.
func TestALostAnswerIsMendedByJoiningAgain(t *testing.T) {
	w := newWorld(t)
	laptop := joinerStore(machine(t, "laptop"))
	w.around = func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
			if r.URL.Path != ProvePath {
				next.ServeHTTP(rw, r)
				return
			}
			next.ServeHTTP(discard{http.Header{}}, r)
			panic(http.ErrAbortHandler)
		})
	}
	if _, err := w.join(laptop); !errors.Is(err, ErrUnfinished) {
		t.Fatalf("err = %v, want ErrUnfinished", err)
	}
	if len(laptop.peers) != 0 || len(w.store.peers) != 1 {
		t.Fatalf("after a lost answer the joiner has %d peers and the inviter %d, want 0 and 1", len(laptop.peers), len(w.store.peers))
	}
	w.around = nil
	again := NewInvite(w.clock.now())
	w.store.invite, w.to.Code = &again, again.Code
	laptop.self.Name = "laptop2"
	if _, err := w.join(laptop); err != nil {
		t.Fatalf("joining again: %v", err)
	}
	if len(laptop.peers) != 1 || len(w.store.peers) != 1 || w.store.peers[0].Name != "laptop2" {
		t.Errorf("joining again left %+v there and %+v here, want each other once", w.store.peers, laptop.peers)
	}
}

// TestAMachineThatWasNotAnnouncedCanJoinAgain fails between the two writes of a
// join, in a store where only the second one holds the name and the key.
func TestAMachineThatWasNotAnnouncedCanJoinAgain(t *testing.T) {
	w := newWorld(t)
	w.store.apart = true
	w.store.fail["announce"] = errDisk
	laptop := joinerStore(machine(t, "laptop"))
	if _, err := w.join(laptop); !errors.Is(err, ErrUnfinished) {
		t.Fatalf("err = %v, want ErrUnfinished", err)
	}
	if half, _ := w.store.Peers(); len(half) != 1 || half[0].ID != laptop.self.ID || half[0].Name != "" || half[0].Key != nil {
		t.Fatalf("peers = %+v, want the laptop by its id alone", half)
	}
	w.store.fail = nil
	again := NewInvite(w.clock.now())
	w.store.invite, w.to.Code = &again, again.Code
	if _, err := w.join(laptop); err != nil {
		t.Fatalf("joining again: %v", err)
	}
	want := Peer{ID: laptop.self.ID, Name: "laptop", Key: laptop.self.Key.Public, PairedAt: w.clock.now()}
	if got, _ := w.store.Peers(); len(got) != 1 || !samePeer(got[0], want) || len(w.store.announced) != 1 {
		t.Errorf("joining again left %+v and %d announcements, want %+v and one", got, len(w.store.announced), want)
	}
}

// TestAHalfSavedMachineHidesNoOtherOne pins that knowing a machine by its id alone
// excuses that one entry and not the ones after it.
func TestAHalfSavedMachineHidesNoOtherOne(t *testing.T) {
	laptop := machine(t, "laptop")
	p := Peer{ID: laptop.ID, Name: laptop.Name, Key: laptop.Key.Public}
	for name, other := range map[string]Peer{
		"its key":             {ID: "01JATTIC", Name: "attic", Key: laptop.Key.Public},
		"its name":            {ID: "01JATTIC", Name: "laptop", Key: fixedKey(6).Public},
		"its name and no key": {ID: "01JATTIC", Name: "laptop"},
	} {
		if spent, named := clash([]Peer{{ID: laptop.ID}, other}, p); !spent && !named {
			t.Errorf("another machine with %s is overlooked", name)
		}
	}
	if spent, named := clash([]Peer{{ID: "01JATTIC"}}, p); spent || named {
		t.Error("a half-saved machine with another id keeps this one out")
	}
}

type discard struct{ header http.Header }

func (d discard) Header() http.Header         { return d.header }
func (d discard) Write(p []byte) (int, error) { return len(p), nil }
func (d discard) WriteHeader(int)             {}

func TestTwoJoinsAtOnceLetOneIn(t *testing.T) {
	w := newWorld(t)
	const machines = 8
	bodies := make([][]byte, machines)
	hands := make([]*hand, machines)
	for i := range machines {
		hands[i] = w.hand(machine(t, "laptop"+strconv.Itoa(i)))
		hands[i].sayHello()
		bodies[i] = hands[i].request(w.code, w.to.Fingerprint)
	}
	words := make([]string, machines)
	var wg sync.WaitGroup
	for i := range machines {
		wg.Go(func() { words[i] = hands[i].prove(bodies[i]) })
	}
	wg.Wait()
	slices.Sort(words)
	if words[0] != "" || words[1] != "no_invite" || words[machines-1] != "no_invite" {
		t.Errorf("answers = %q, want one machine in and the rest without an invite", words)
	}
	if len(w.store.peers) != 1 || len(w.store.announced) != 1 {
		t.Errorf("%d machines were saved and %d announced, want 1", len(w.store.peers), len(w.store.announced))
	}
}

// TestAnInviteReplacedMeanwhileLetsNobodyIn pins that the store has the last word:
// the owner's command writes the invite from another process.
func TestAnInviteReplacedMeanwhileLetsNobodyIn(t *testing.T) {
	for _, op := range []string{"admit", "change"} {
		w := newWorld(t)
		w.store.fail[op] = ErrNoInvite
		to := w.to
		if op == "change" {
			to.Code[0] ^= 1
		}
		laptop := joinerStore(machine(t, "laptop"))
		if _, err := w.joinWith(laptop, to); !errors.Is(err, ErrNoInvite) {
			t.Errorf("%s: err = %v, want ErrNoInvite", op, err)
		}
		w.nobodyJoined(laptop)
	}
}

func TestManyWrongProofsAtOnceGetFiveAnswers(t *testing.T) {
	w := newWorld(t)
	const guesses = 20
	wrong := w.code
	wrong[3] ^= 1
	hands, bodies := make([]*hand, guesses), make([][]byte, guesses)
	for i := range guesses {
		hands[i] = w.hand(machine(t, "laptop"))
		hands[i].sayHello()
		bodies[i] = hands[i].request(wrong, w.to.Fingerprint)
	}
	words := make([]string, guesses)
	var wg sync.WaitGroup
	for i := range guesses {
		wg.Go(func() { words[i] = hands[i].prove(bodies[i]) })
	}
	wg.Wait()
	count := map[string]int{}
	for _, word := range words {
		count[word]++
	}
	if count["wrong_proof"] != MaxTries || count["no_invite"] != guesses-MaxTries {
		t.Errorf("answers = %v, want %d wrong proofs and no invite for the rest", count, MaxTries)
	}
	if w.store.invite != nil {
		t.Error("the invite is still there after the fifth wrong proof")
	}
}

func TestAProofLongAfterItsHelloStartsAgain(t *testing.T) {
	w := newWorld(t)
	h := w.hand(machine(t, "laptop"))
	h.sayHello()
	w.clock.add(pendingLife)
	if got := h.prove(h.request(w.code, w.to.Fingerprint)); got != "start_again" {
		t.Errorf("refused with %q, want start_again", got)
	}
	if w.store.tries() != 0 {
		t.Error("a late proof cost a try")
	}
}

func TestAnotherIdentityBetweenTheRequestsStartsAgain(t *testing.T) {
	for name, change := range map[string]func(*Self){
		"name": func(s *Self) { s.Name = "attic" },
		"id":   func(s *Self) { s.ID = "01JATTIC" },
		"key":  func(s *Self) { s.Key = fixedKey(5) },
	} {
		w := newWorld(t)
		h := w.hand(machine(t, "laptop"))
		h.sayHello()
		w.store.mu.Lock()
		change(&w.store.self)
		w.store.mu.Unlock()
		if got := h.prove(h.request(w.code, w.to.Fingerprint)); got != "start_again" {
			t.Errorf("another %s: refused with %q, want start_again", name, got)
		}
		w.nobodyJoined(nil)
	}
}

func TestAFloodOfHellosDropsTheOldest(t *testing.T) {
	w := newWorld(t)
	first := w.hand(machine(t, "laptop"))
	first.sayHello()
	for range maxPending - 1 {
		if _, err := w.inviter.hello(first.hello); err != nil {
			t.Fatal(err)
		}
	}
	last := w.hand(machine(t, "desk"))
	last.sayHello()
	if n := len(w.inviter.pending); n != maxPending {
		t.Errorf("%d hellos are kept, want %d", n, maxPending)
	}
	if got := first.prove(first.request(w.code, w.to.Fingerprint)); got != "start_again" {
		t.Errorf("the oldest hello = %q, want start_again", got)
	}
	if got := last.prove(last.request(w.code, w.to.Fingerprint)); got != "" {
		t.Errorf("the newest hello was refused with %q", got)
	}
}

func TestAWrongFingerprintMakesNoInviter(t *testing.T) {
	if _, err := NewInviter(&store{}, "sha256:abc", time.Now); err == nil {
		t.Error("an inviter was made for a certificate that cannot be one")
	}
}
