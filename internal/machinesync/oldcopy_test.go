package machinesync

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/changes"
	"github.com/fuad-daoud/relevo/internal/config"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/db/dbtest"
	"github.com/fuad-daoud/relevo/internal/entry"
	"github.com/fuad-daoud/relevo/internal/keys"
)

// works sends and closes one round of each of n bindings, and ends them.
func (m *machine) works(tag string, n int) {
	m.t.Helper()
	for i := range n {
		m.now = m.now.Add(time.Minute)
		id := fmt.Sprint(tag, i)
		m.bind(id, id, 1, sent(1))
		m.closes(id, id, 1, "report of "+id)
		m.finishes(id, 2)
	}
}

// oldCopy is whether this machine remembers that its data is an old copy.
func (m *machine) oldCopy() bool {
	m.t.Helper()
	n, err := m.db.SyncNotes()
	m.must(err)
	return n.OldCopy != nil
}

// refusesToMeet wants both machines, each alone, to find that the data of old is an old copy,
// and nothing to change on either.
func refusesToMeet(old, peer *machine) {
	old.t.Helper()
	before := [][]string{old.everything(), peer.everything()}
	for _, side := range [][2]*machine{{old, peer}, {peer, old}} {
		_, _, err := side[0].compares(side[1])
		if !errors.Is(err, ErrOldCopy) || !strings.Contains(err.Error(), old.name) {
			old.t.Errorf("%s compares with %s: %v, want ErrOldCopy of %s", side[0].name, side[1].name, err, old.name)
		}
	}
	for i, m := range []*machine{old, peer} {
		if diff := difference("before", before[i], "after", m.everything()); diff != "" {
			old.t.Errorf("the comparison changed %s:\n%s", m.name, diff)
		}
	}
	if !old.oldCopy() || peer.oldCopy() {
		old.t.Errorf("%s remembers an old copy: %v, and %s: %v; want it of the first alone", old.name, old.oldCopy(), peer.name, peer.oldCopy())
	}
}

// TestAnOldCopyIsFoundBeforeAnythingIsExchanged restores a machine in every plain way. original
// is what the data was copied from, and it is gone in all but the clone.
func TestAnOldCopyIsFoundBeforeAnythingIsExchanged(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		// play returns the data in question and the machine that it meets.
		play func(original, peer *machine) (data, meets *machine)
		old  bool
	}{
		"only behind": {func(original, peer *machine) (*machine, *machine) {
			data := original.copyOf()
			original.works("later", 2)
			exchange(original, peer)
			return data, peer
		}, true},
		"behind and with changes of its own": {func(original, peer *machine) (*machine, *machine) {
			data := original.copyOf()
			original.works("later", 3)
			exchange(original, peer)
			data.works("mine", 1)
			return data, peer
		}, true},
		"more entries than the peer but different ones": {func(original, peer *machine) (*machine, *machine) {
			data := original.copyOf()
			original.works("later", 1)
			exchange(original, peer)
			data.works("mine", 4)
			return data, peer
		}, true},
		"a clone where both live": {func(original, peer *machine) (*machine, *machine) {
			data := original.copyOf()
			for i := range 2 {
				original.works(fmt.Sprint("one", i), 1)
				data.works(fmt.Sprint("other", i), 1)
			}
			exchange(original, peer)
			return data, peer
		}, true},
		"its own entries by way of a third machine": {func(original, peer *machine) (*machine, *machine) {
			third := newMachine(original.t, "tower")
			pair(peer, third)
			pair(original, third)
			data := original.copyOf()
			original.works("later", 2)
			exchange(original, peer)
			exchange(peer, third)
			return data, third
		}, true},
		"a list of its own that it does not know": {func(original, peer *machine) (*machine, *machine) {
			data := original.withoutShared()
			data.works("mine", 1)
			return data, peer
		}, true},
		"from before its first pairing, when it had another key": {func(first, _ *machine) (*machine, *machine) {
			original, peer := newMachine(first.t, "laptop"), newMachine(first.t, "zen")
			original.works("a", 2)
			data := original.copyOf()
			original.must(original.takesKey())
			pair(original, peer)
			exchange(original, peer)
			return data, peer
		}, true},
		"an equal list": {func(original, peer *machine) (*machine, *machine) {
			return original.copyOf(), peer
		}, false},
		"a peer that is merely behind": {func(original, peer *machine) (*machine, *machine) {
			data := original.copyOf()
			data.works("mine", 2)
			return data, peer
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			original, peer := newPair(t)
			original.works("a", 2)
			peer.works("p", 1)
			exchange(original, peer)
			data, meets := c.play(original, peer)
			if !c.old {
				exchange(data, meets)
				if equal(data, meets); data.oldCopy() {
					t.Error("the data is remembered as an old copy")
				}
				return
			}
			refusesToMeet(data, meets)
			data.worksOnAlone(meets)
			refusesToMeet(data, meets)
			// Also with a machine that has nothing better: its changes since would spread from there.
			other := newMachine(t, "attic")
			if _, _, err := data.compares(other); !errors.Is(err, ErrOldCopy) {
				t.Errorf("the old copy compares with another machine: %v, want ErrOldCopy", err)
			}
		})
	}
}

// withoutShared is the machine again where its shared database is lost and its private one is
// not: it has its key, and begins a list with it.
func (m *machine) withoutShared() *machine {
	m.t.Helper()
	m.close()
	raw, err := os.ReadFile(db.PrivatePath(m.dir))
	m.must(err)
	m.open()
	dir := filepath.Join(m.t.TempDir(), "stores")
	m.must(os.MkdirAll(dir, 0o700))
	m.must(os.WriteFile(db.PrivatePath(dir), raw, 0o600))
	c := machineAt(m.t, m.name, dir)
	c.now = m.now
	return c
}

// takesKey gives a machine another key as `relevo config secret set` does.
func (m *machine) takesKey() error {
	m.t.Helper()
	made, err := keys.Generate()
	m.must(err)
	return m.db.ClientKeyPut(m.now, made, nil)
}

// worksOnAlone wants an old copy to work as any machine that meets nobody, and every entry of
// its own list that a peer has to change nothing here, whichever way it comes. One of a list
// that this data does not know the key of is a stranger's to it.
func (m *machine) worksOnAlone(peer *machine) {
	m.t.Helper()
	before, head := m.everything(), m.own()
	for _, h := range peer.heads() {
		if h.Machine != m.id() {
			continue
		}
		for _, e := range peer.entries(h.List, 0) {
			hash, ok, err := m.db.EntryHash(e.List, e.Number)
			m.must(err)
			out, err := Receive(m.deps(), e)
			switch {
			case ok && hash == e.Hash && (err != nil || out.State != Had):
				m.t.Errorf("entry %d, which is here, is %+v, %v, want Had", e.Number, out, err)
			case (!ok || hash != e.Hash) && !errors.Is(err, ErrOldCopy) && h.List == head.List:
				m.t.Errorf("entry %d, which is not here, is %+v, %v, want ErrOldCopy", e.Number, out, err)
			}
		}
	}
	if diff := difference("before", before, "after", m.everything()); diff != "" {
		m.t.Errorf("entries of its own list changed %s:\n%s", m.name, diff)
	}
	for n := 1; n <= 3; n++ {
		m.now = m.now.Add(time.Minute)
		m.bind("alone", "alone", n, sent(n))
		m.closes("alone", "alone", n, fmt.Sprint("report ", n))
	}
	row, _, err := m.db.BindingByID("alone")
	if m.must(err); row.Round != 4 || m.own().List != head.List || m.own().Number <= head.Number {
		m.t.Errorf("after three rounds it is on round %d with %+v, want round 4 and more of the list %+v", row.Round, m.own(), head)
	}
}

// TestNoListOfThisMachineIsBegunByAnEntry gives a machine the first entry of a list that it
// signed itself and does not have, as after a copy that was made before its first change.
func TestNoListOfThisMachineIsBegunByAnEntry(t *testing.T) {
	t.Parallel()
	a, _ := newPair(t)
	before := a.everything()
	value := fmt.Sprintf(`{"name":"laptop","public_key":%q,"state":"present"}`, a.own().PublicKey)
	if out, err := Receive(a.deps(), a.sign("01NEW", changes.Head{}, entry.KindMachine, a.id(), value)); !errors.Is(err, ErrOldCopy) {
		t.Errorf("Receive = %+v, %v, want ErrOldCopy", out, err)
	}
	if diff := difference("before", before, "after", a.everything()); diff != "" {
		t.Errorf("it changed\n%s", diff)
	}
}

// TestDataThatIsWholeAgainIsNoOldCopy puts the newest shared database back on a machine that
// found out that it had an old one. The next comparison finds the list in order.
func TestDataThatIsWholeAgainIsNoOldCopy(t *testing.T) {
	t.Parallel()
	original, peer := newPair(t)
	original.works("a", 1)
	old := original.copyOf()
	original.works("later", 1)
	exchange(original, peer)
	refusesToMeet(old, peer)

	newest := original.copyOf()
	for _, m := range []*machine{old, newest} {
		m.close()
	}
	raw, err := os.ReadFile(db.PrivatePath(old.dir))
	newest.must(err)
	newest.must(os.WriteFile(db.PrivatePath(newest.dir), raw, 0o600))
	newest.open()
	if !newest.oldCopy() {
		t.Fatal("the note did not come with the private database")
	}
	exchange(newest, peer)
	if equal(newest, peer); newest.oldCopy() {
		t.Error("the data is whole and still remembered as an old copy")
	}
}

// twoVersions gives b and c the list of a in two versions: c met a copy of a that went on by
// itself, before anybody could tell.
func twoVersions(t *testing.T) (a, b, c *machine) {
	a, b = newPair(t)
	c = newMachine(t, "tower")
	pair(a, c)
	pair(b, c)
	a.works("a", 1)
	exchange(a, b)
	exchange(a, c)
	exchange(b, c)
	clone := a.copyOf()
	a.works("one", 2)
	clone.works("other", 1)
	exchange(a, b)
	exchange(clone, c)
	return a, b, c
}

// TestAListInTwoVersionsStopsBetweenTheTwoOnly has two machines hold the list of a third in two
// versions. They keep what they have of it, go on with the others, and tell of it once.
func TestAListInTwoVersionsStopsBetweenTheTwoOnly(t *testing.T) {
	t.Parallel()
	a, b, c := twoVersions(t)
	list := a.own().List
	versions := [][]changes.Entry{b.entries(list, 0), c.entries(list, 0)}
	for i := range 3 {
		b.works(fmt.Sprint("b", i), 1)
		c.works(fmt.Sprint("c", i), 1)
		for _, side := range [][2]*machine{{b, c}, {c, b}} {
			stopped, news, err := side[0].compares(side[1])
			if err != nil || !slices.Equal(stopped, []string{list}) {
				t.Errorf("%s stops %v with %s, %v; want the list of a alone", side[0].name, stopped, side[1].name, err)
			}
			if want := map[bool]int{true: 1, false: 0}[i == 0]; len(news) != want || (want == 1 && !strings.Contains(news[0], a.name)) {
				t.Errorf("time %d: %s tells %q, want %d sentence about %s", i+1, side[0].name, news, want, a.name)
			}
		}
		exchange(b, c)
		if got, want := b.heads(), c.heads(); len(got) != 3 || !slices.EqualFunc(got, want, func(x, y changes.Head) bool { return x == y || x.List == list }) {
			t.Errorf("the other lists did not go on: %+v and %+v", got, want)
		}
	}
	for i, m := range []*machine{b, c} {
		if got := m.entries(list, 0); !slices.EqualFunc(got, versions[i], func(x, y changes.Entry) bool { return x.Hash == y.Hash }) {
			t.Errorf("%s has %d entries of the list, want the %d it had", m.name, len(got), len(versions[i]))
		}
		if wrong := dbtest.Miscopied(t, m.db); len(wrong) > 0 {
			t.Errorf("%s: %s", m.name, strings.Join(wrong, "\n"))
		}
	}
	// Whoever sends one all the same changes nothing with it.
	before := b.everything()
	theirs := versions[1][len(versions[1])-1]
	if _, err := Receive(b.deps(), theirs); !errors.Is(err, ErrForked) {
		t.Errorf("entry %d of the other version = %v, want ErrForked", theirs.Number, err)
	}
	if diff := difference("before", before, "after", b.everything()); diff != "" {
		t.Errorf("it changed\n%s", diff)
	}
	// Between a and b nothing ever stopped.
	exchange(a, b)
	if last, _, err := b.db.ListOf(list); err != nil || last.Number != a.own().Number {
		t.Errorf("b has the list of a up to %d, %v, want %d", last.Number, err, a.own().Number)
	}
}

// TestAMachineThatBeganAgainHasItsFirstList has a machine lose its shared database, and with it
// that it was paired, and meet one that has nothing of it yet. The two lists of it are never put
// together: they stop between the machines that have one each.
func TestAMachineThatBeganAgainHasItsFirstList(t *testing.T) {
	t.Parallel()
	a, b := newPair(t)
	c := newMachine(t, "tower")
	pair(b, c)
	a.works("a", 1)
	exchange(a, b)
	again := a.withoutShared()
	again.works("again", 1)
	c.knows(again)
	again.knows(c)
	exchange(again, c)
	lists := []string{a.own().List, again.own().List}
	slices.Sort(lists)
	for i := range 2 {
		for _, side := range [][2]*machine{{b, c}, {c, b}} {
			stopped, news, err := side[0].compares(side[1])
			if want := map[bool]int{true: 1, false: 0}[i == 0]; err != nil || !slices.Equal(stopped, lists) || len(news) != want {
				t.Errorf("time %d: %s stops %v with %s and tells %q, %v; want %v and %d sentence", i+1, side[0].name, stopped, side[1].name, news, err, lists, want)
			}
		}
	}
	b.works("b", 1)
	exchange(b, c)
	if l, _, err := c.db.ListOf(b.own().List); err != nil || l.Number != b.own().Number {
		t.Errorf("the list of zen is on tower up to %d, %v, want %d", l.Number, err, b.own().Number)
	}
	c.refuses(b.entries(a.own().List, 0)[0], "has another one here; it has to become a new machine")
	refusesToMeet(again, b)
}

// TestAPeerThatIsMetWhileItWorksIsNoOldCopy has a peer make changes after it said where its list
// ends, which come here by another machine before the two lists are compared. It is asked for the
// last of them, and only one that has not made it is an old copy.
func TestAPeerThatIsMetWhileItWorksIsNoOldCopy(t *testing.T) {
	t.Parallel()
	a, b := newPair(t)
	c := newMachine(t, "tower")
	pair(a, c)
	pair(b, c)
	b.works("b", 1)
	exchange(a, b)
	exchange(b, c)
	exchange(a, c)
	said, old := b.heads(), b.copyOf()
	b.works("later", 1)
	exchange(b, c)
	exchange(c, a)
	d := a.deps()
	d.Peer = b.id()
	if stopped, news, err := Compare(d, said, b.db.EntryHash); err != nil || len(stopped)+len(news) > 0 {
		t.Errorf("Compare = %v, %q, %v, want nothing to stop", stopped, news, err)
	}
	if _, _, err := Compare(d, said, old.db.EntryHash); !errors.Is(err, ErrOldCopy) {
		t.Errorf("without the entry: Compare = %v, want ErrOldCopy", err)
	}
	old.works("other", 1)
	if _, _, err := Compare(d, said, old.db.EntryHash); !errors.Is(err, ErrOldCopy) {
		t.Errorf("with another entry: Compare = %v, want ErrOldCopy", err)
	}
}

// TestAMachineWithoutItsKeyExchangesNothing takes the key from a machine that was paired. It finds
// that at the next comparison with whomever, tells it as it tells of an old copy, and goes on when
// it has its key again before it made a change without it.
func TestAMachineWithoutItsKeyExchangesNothing(t *testing.T) {
	t.Parallel()
	a, b := newPair(t)
	c := newMachine(t, "tower")
	pair(a, c)
	a.works("a", 1)
	exchange(a, b)
	if err := a.takesKey(); !errors.Is(err, db.ErrPairedBefore) {
		t.Errorf("another key after a pairing = %v, want ErrPairedBefore", err)
	}
	raw, _, err := a.db.SecretGet(config.SecretClientKey)
	a.must(err)
	a.must(db.SecretStore{DB: a.db}.SecretDelete(config.SecretClientKey))
	a.close()
	a.open()
	finds := func() {
		t.Helper()
		before := [][]string{a.everything(), b.everything()}
		for _, peer := range []*machine{b, c} {
			if _, _, err := a.compares(peer); !errors.Is(err, ErrOldCopy) || !strings.Contains(err.Error(), a.name) {
				t.Errorf("it compares with %s: %v, want ErrOldCopy of itself", peer.name, err)
			}
		}
		if old, err := a.db.OldCopy(); err != nil || !old {
			t.Errorf("OldCopy = %t, %v", old, err)
		}
		if diff := difference("before", slices.Concat(before...), "after", append(a.everything(), b.everything()...)); diff != "" {
			t.Errorf("the comparison changed\n%s", diff)
		}
	}
	finds()
	a.must(db.SecretStore{DB: a.db}.SecretPut(config.SecretClientKey, raw, a.now))
	exchange(a, b)
	equal(a, b)

	a.must(db.SecretStore{DB: a.db}.SecretDelete(config.SecretClientKey))
	a.close()
	a.open()
	last := a.own()
	// What it does now is in no list, and opening the file by hand tells the watch of every closed
	// database so.
	dbtest.RawOpen(t, db.SharedPath(a.dir))
	a.works("alone", 1)
	if row, _, err := a.db.BindingByID("alone0"); err != nil || row.Round != 2 || a.own() != last {
		t.Errorf("it works on round %d, %v, and its list went from %+v to %+v", row.Round, err, last, a.own())
	}
	finds()
	a.must(db.SecretStore{DB: a.db}.SecretPut(config.SecretClientKey, raw, a.now))
	finds() // its list has a gap, and nobody else could tell
}

// TestALaterListInTwoVersionsIsToldAlone has a second list stop beside one that the owner was
// told of, and then no list any more, as when one of the two got the other's data.
func TestALaterListInTwoVersionsIsToldAlone(t *testing.T) {
	t.Parallel()
	a, b, c := twoVersions(t)
	if _, news, err := b.compares(c); err != nil || len(news) != 1 {
		t.Fatalf("Compare = %q, %v, want the list of a told", news, err)
	}
	d := newMachine(t, "desk")
	pair(b, d)
	pair(c, d)
	d.works("d", 1)
	exchange(d, b)
	exchange(d, c)
	clone := d.copyOf()
	d.works("desk", 2)
	clone.works("copy", 1)
	exchange(d, b)
	exchange(clone, c)
	stopped, news, err := b.compares(c)
	if err != nil || !slices.Equal(stopped, slices.Sorted(slices.Values([]string{a.own().List, d.own().List}))) {
		t.Errorf("it stops %v, %v, want the lists of a and d", stopped, err)
	}
	if len(news) != 1 || !strings.Contains(news[0], d.name) {
		t.Errorf("it tells %q, want the list of d alone", news)
	}
	if all, err := Stopped(b.db); err != nil || len(all) != 2 || !slices.Contains(all, news[0]) || !strings.Contains(strings.Join(all, "\n"), "other changes of "+a.name) {
		t.Errorf("Stopped = %q, %v, want the lists of a and d", all, err)
	}

	x, y := newPair(t)
	exchange(x, y)
	if err := x.NoteSync(func(n *db.SyncNotes) { n.Stopped = map[string][]string{y.id(): {"01GONE"}, "01FAR": {"01OTHER"}} }); err != nil {
		t.Fatal(err)
	}
	if all, err := Stopped(b.db); err != nil || len(all) != 2 {
		t.Errorf("Stopped = %q, %v before c is removed", all, err)
	}
	b.removes(c.id())
	if all, err := Stopped(b.db); err != nil || len(all) > 0 {
		t.Errorf("Stopped = %q, %v, want nothing of a machine that is not exchanged with any more", all, err)
	}
	if notes, err := b.db.SyncNotes(); err != nil || len(notes.Stopped) > 0 {
		t.Errorf("the notes are %+v, %v, so conflicts would not wait for those lists", notes, err)
	}

	if all, err := Stopped(x.db); err != nil || len(all) > 0 {
		t.Errorf("Stopped = %q, %v of lists that are not here", all, err)
	}
	if stopped, news, err := x.compares(y); err != nil || len(stopped)+len(news) > 0 {
		t.Errorf("Compare = %v, %q, %v, want nothing to stop", stopped, news, err)
	}
	if n, err := x.SyncNotes(); err != nil || len(n.Stopped) != 1 || len(n.Stopped["01FAR"]) != 1 {
		t.Errorf("the notes are %+v, %v, want only what is of another machine", n, err)
	}
}

// TestAComparisonThatFailsIsNoOldCopy lets the peer go away in the middle.
func TestAComparisonThatFailsIsNoOldCopy(t *testing.T) {
	t.Parallel()
	a, b := newPair(t)
	exchange(a, b)
	b.works("b", 1)
	gone := errors.New("gone away")
	d := a.deps()
	d.Peer = b.id()
	said := b.heads()
	deliver(b, a) // so it is asked for the entry it just made
	c := newMachine(t, "tower")
	pair(a, c)
	exchange(a, c)
	c.works("c", 1)
	for _, theirs := range [][]changes.Head{said[:0], c.heads()} {
		_, _, err := Compare(d, theirs, func(string, int64) ([32]byte, bool, error) { return [32]byte{}, false, gone })
		if !errors.Is(err, gone) || errors.Is(err, ErrOldCopy) || a.oldCopy() {
			t.Errorf("Compare = %v and an old copy: %v, want the failure alone", err, a.oldCopy())
		}
	}
}

func someChain(id, name, status string, at time.Time) db.ChainRow {
	return db.ChainRow{ID: id, Name: name, Status: status, Phase: "building", Step: "x", Plan: 1, Plans: 1, CreatedAt: startedAt, UpdatedAt: at}
}

// log is what a machine has of a round: the kinds of its events with their numbers, and its
// files with their contents.
func (m *machine) log(id string, round int) string {
	m.t.Helper()
	events, err := m.db.Events(id, round)
	m.must(err)
	var out []string
	for _, e := range events {
		out = append(out, fmt.Sprint(e.Seq, " ", e.Kind))
	}
	files, err := m.db.RoundFilesOf(id, round)
	m.must(err)
	for _, f := range files {
		r, err := m.files.Open(f.Hash)
		m.must(err)
		text := make([]byte, f.Bytes)
		_, err = r.Read(text)
		m.must(err)
		m.must(r.Close())
		out = append(out, f.Name+": "+string(text))
	}
	return strings.Join(out, ", ")
}

func wantLog(m *machine, id string, round int, want string) {
	m.t.Helper()
	if got := m.log(id, round); got != want {
		m.t.Errorf("%s has of round %d: %s\nwant %s", m.name, round, got, want)
	}
}
