package machinesync

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/changes"
	"github.com/fuad-daoud/relevo/internal/config"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/db/dbtest"
	"github.com/fuad-daoud/relevo/internal/entry"
	"github.com/fuad-daoud/relevo/internal/hlc"
)

const (
	serverOne = `{"zen":{"url":"https://zen:1111","fingerprint":"sha256:abcd"}}`
	serverTwo = `{"zen":{"url":"https://zen:2222","fingerprint":"sha256:abcd"}}`
)

// livesALittle makes one change of every kind.
func (m *machine) livesALittle() {
	m.t.Helper()
	m.set(config.Servers, serverOne)
	b, c := m.name+"-b", m.name+"-c"
	m.write(func(t *db.Tx) error {
		_, err := t.ProjectSeen("https://example.com/a/"+m.name, "/"+m.name, startedAt)
		if err != nil {
			return err
		}
		_, err = t.LimitPut(db.Limit{Subject: "anthropic", Value: []byte(`[{"kind":"` + m.name + `"}]`), Stamp: hlc.At(m.now), UpdatedAt: m.now})
		return errors.Join(err, t.ChainPut(db.ChainRow{
			ID: c, Name: c, Status: "done", Phase: "finished", Step: "x", Plan: 1, Plans: 1, Repo: "/" + m.name, CreatedAt: startedAt, UpdatedAt: m.now,
		}))
	})
	m.bind(b, b, 1, sent(1))
	m.closes(b, b, 1, "the report of "+m.name)
	m.finishes(b, 2)
}

// refused fails unless the entry is refused and leaves nothing.
func (m *machine) refuses(e changes.Entry, why string) {
	m.t.Helper()
	before := dbtest.SharedRows(m.t, m.db)
	heads := m.heads()
	out, err := Receive(m.deps(), e)
	if err != nil || out.State != Refused || !strings.Contains(out.Reason, why) {
		m.t.Errorf("%s %s/%d: %+v, %v, want it refused for %q", e.Kind, e.List, e.Number, out, err, why)
	}
	if after := dbtest.SharedRows(m.t, m.db); !slices.Equal(before, after) || !slices.Equal(heads, m.heads()) {
		m.t.Errorf("a refused entry left something:\n%s", difference("before", before, "after", after))
	}
}

// sign makes an entry of any list with any key, as a thief or another version could.
func (m *machine) sign(list string, after changes.Head, kind entry.Kind, key, value string) changes.Entry {
	m.t.Helper()
	e := changes.Entry{List: list, Number: after.Number + 1, At: m.now, Kind: kind, Key: key, Value: []byte(value)}
	entry.Sign(m.key(), after.Hash, &e)
	return e
}

// TestSameEntryTwiceChangesNothing sends a whole list a second time.
func TestSameEntryTwiceChangesNothing(t *testing.T) {
	t.Parallel()
	a, b := newPair(t)
	a.livesALittle()
	exchange(a, b)
	equal(a, b)
	before, heads := dbtest.SharedRows(t, b.db), b.heads()
	version, err := b.cfg.Version()
	b.must(err)
	for _, e := range a.entries(a.own().List, 0) {
		if out, err := Receive(b.deps(), e); err != nil || out.State != Had {
			t.Errorf("entry %d again = %+v, %v, want Had", e.Number, out, err)
		}
	}
	if diff := difference("before", before, "after", dbtest.SharedRows(t, b.db)); diff != "" || !slices.Equal(heads, b.heads()) {
		t.Errorf("the same list again changed\n%s", diff)
	}
	if v, err := b.cfg.Version(); err != nil || v != version {
		t.Errorf("the settings are at version %d, %v, want %d still", v, err, version)
	}
	// Another entry under a number that is here is no entry to have: the list was forked.
	last := a.own()
	other := a.sign(last.List, changes.Head{Number: 1, Hash: a.entries(last.List, 0)[0].Hash}, entry.KindSetting, "policy", `{"value":{},"stamp":"1"}`)
	if _, err := Receive(b.deps(), other); !errors.Is(err, ErrForked) {
		t.Errorf("another entry 2 = %v, want ErrForked", err)
	}
}

// TestGapStopsOnlyThatList leaves one entry out of one of two lists.
func TestGapStopsOnlyThatList(t *testing.T) {
	t.Parallel()
	a, b := newPair(t)
	c := newMachine(t, "tower")
	pair(c, b)
	for _, m := range []*machine{a, c} {
		m.livesALittle()
	}
	list := a.entries(a.own().List, 0)
	for _, e := range slices.Delete(slices.Clone(list), 2, 3) {
		out := b.receive(a, e)
		if want := map[bool]State{true: Applied, false: Gap}[e.Number < 3]; out.State != want {
			t.Errorf("entry %d = %+v, want %s", e.Number, out, want)
		}
	}
	for _, e := range c.entries(c.own().List, 0) {
		if out := b.receive(c, e); out.State != Applied {
			t.Errorf("entry %d of the other list = %+v", e.Number, out)
		}
	}
	for _, e := range list[2:] {
		if out := b.receive(a, e); out.State != Applied {
			t.Errorf("entry %d with the gap filled = %+v", e.Number, out)
		}
	}
}

// TestUnknownKindIsKeptPassedOnAndAppliedLater follows an entry that a machine in the middle
// can do nothing with.
func TestUnknownKindIsKeptPassedOnAndAppliedLater(t *testing.T) {
	t.Parallel()
	a, b := newPair(t)
	c := newMachine(t, "tower")
	pair(b, c)
	exchange(a, b)
	f := a.put("a drawing")
	a.write(func(t *db.Tx) error {
		_, err := changes.Append(t, a.now, "drawing", "d1", map[string]string{"file": f.Hash}, []string{f.Hash})
		return err
	})
	a.livesALittle()
	for _, hop := range [][2]*machine{{a, b}, {b, c}} {
		from, to := hop[0], hop[1]
		for deliver(from, to) > 0 {
		}
		waiting, err := to.db.EntriesUnapplied()
		if err != nil || len(waiting) != 1 || waiting[0].Kind != "drawing" || !slices.Contains(to.saved(), f.Hash) {
			t.Fatalf("%s keeps %+v, %v", to.name, waiting, err)
		}
		// No row names the file, and a clean-up must leave it.
		if used, err := to.db.FileUsed(f.Hash); err != nil || !used {
			t.Errorf("%s would clean the file away: %t, %v", to.name, used, err)
		}
		if wrong := dbtest.Miscopied(t, to.db); len(wrong) > 0 {
			t.Errorf("what came after it is not applied on %s: %v", to.name, wrong)
		}
	}
	// A setting that this version cannot read is kept the same way. An upgrade is played by
	// making it readable: the row of the entry is the one thing no version rewrites.
	a.write(func(t *db.Tx) error {
		_, err := changes.Append(t, a.now, entry.KindSetting, "weather", entry.Setting{Value: `{"rain":1}`, Stamp: hlc.At(a.now)}, nil)
		return err
	})
	a.bind("late", "late", 1, nil)
	deliver(a, b)
	if n := len(b.waiting()); n != 2 {
		t.Fatalf("%d entries wait, want the drawing and the setting", n)
	}
	b.must(Resume(b.deps()))
	if n := len(b.waiting()); n != 2 {
		t.Errorf("%d entries wait after a start of the same version, want both still", n)
	}
	b.write(func(t *db.Tx) error {
		for _, e := range a.entries(a.own().List, 0) {
			if e.Kind == entry.KindBinding && e.Key == "late" {
				return t.EntryApplied(e.List, e.Number, false)
			}
		}
		return errors.New("no such entry")
	})
	raw := dbtest.RawOpen(t, db.SharedPath(b.dir))
	if _, err := raw.Exec(`DELETE FROM binding WHERE id = 'late'`); err != nil {
		t.Fatal(err)
	}
	b.must(Resume(b.deps()))
	if n := len(b.waiting()); n != 2 {
		t.Errorf("%d entries wait, want the binding applied: %+v", n, b.waiting())
	}
	if wrong := dbtest.Miscopied(t, b.db); len(wrong) > 0 {
		t.Errorf("after the upgrade: %v", wrong)
	}
}

func (m *machine) waiting() []db.MadeEntry {
	m.t.Helper()
	out, err := m.db.EntriesUnapplied()
	m.must(err)
	return out
}

// TestRemovedMachineIsRefusedThroughAThird removes a machine whose later entries another one
// passes on.
func TestRemovedMachineIsRefusedThroughAThird(t *testing.T) {
	t.Parallel()
	a, b := newPair(t)
	c := newMachine(t, "tower")
	pair(b, c)
	a.livesALittle()
	exchange(a, b)
	exchange(b, c)
	equal(a, b, c)
	last := a.own()
	c.says(a.id(), entry.Machine{Name: a.name, PublicKey: last.PublicKey, State: entry.MachineRemoved, Through: map[string]int64{last.List: last.Number}})

	// b does not know of it yet, and takes what a does next.
	a.bind("after", "after", 1, nil)
	exchange(a, b)
	next := b.entries(last.List, last.Number)
	if len(next) != 1 {
		t.Fatalf("b has %d entries after the removal, want one", len(next))
	}
	c.refuses(next[0], "the machine laptop was removed")
	exchange(b, c)
	a.bind("later", "later", 1, nil)
	b.refuses(a.entries(last.List, last.Number+1)[0], "the machine laptop was removed")

	// Someone who joins now still gets what was there before.
	d := newMachine(t, "attic")
	pair(c, d)
	exchange(c, d)
	exchange(c, d)
	if got, _, err := d.db.ListOf(last.List); err != nil || got.Number != last.Number {
		t.Errorf("a new machine has the list up to %d, %v, want %d", got.Number, err, last.Number)
	}
}

const becomesNew = "it has to become a new machine, with `relevo machine renew` there"

// TestAMachineHasOneIDAndOneKeyForLife sends what a machine would say that came back with another
// key, after it was removed, or under another id. Each is refused, straight and through a third
// machine, with one sentence that says what to do, and changes nothing here.
func TestAMachineHasOneIDAndOneKeyForLife(t *testing.T) {
	t.Parallel()
	a, b := newPair(t)
	c, gone := newMachine(t, "tower"), newMachine(t, "attic")
	pair(b, c)
	pair(c, gone)
	pair(b, gone)
	for _, m := range []*machine{a, gone} {
		m.works("w", 1)
		exchange(m, b)
	}
	c.removes(gone.id())
	exchange(b, c)
	present := func(name, key string) entry.Machine {
		return entry.Machine{Name: name, PublicKey: key, State: entry.MachinePresent, Through: map[string]int64{}}
	}
	begins := func(signer *machine, id, name string) changes.Entry {
		value, err := entry.Encode(present(name, signer.own().PublicKey))
		signer.must(err)
		return signer.sign("01LATER", changes.Head{}, entry.KindMachine, id, string(value))
	}
	other := newMachine(t, "desk")
	for name, c := range map[string]struct {
		first changes.Entry
		why   string
	}{
		"a known id with another key":   {begins(other, a.id(), a.name), "the machine 01LAPTOP: it is known here by another key; "},
		"a removed id":                  {begins(gone, gone.id(), gone.name), "the machine attic was removed; "},
		"a removed id with another key": {begins(other, gone.id(), gone.name), "it was removed; "},
		"a removed key under a new id":  {begins(gone, "01NEW", "loft"), "its key is that of the machine 01ATTIC; "},
		"a known key under a new id":    {begins(a, "01NEW", "loft"), "its key is that of the machine 01LAPTOP; "},
	} {
		t.Log(name)
		b.refuses(c.first, strings.TrimPrefix(c.why, "the machine 01LAPTOP: ")+becomesNew)
	}

	// The same through a machine that is trusted here.
	before := dbtest.SharedRows(t, b.db)
	for _, says := range []struct {
		id, key, why string
	}{
		{a.id(), other.own().PublicKey, "it is known here by another key; "},
		{"01NEW", gone.own().PublicKey, "its key is that of the machine 01ATTIC; "},
		{"01NEW", a.own().PublicKey, "its key is that of the machine 01LAPTOP; "},
	} {
		value, err := entry.Encode(present("loft", says.key))
		c.must(err)
		e := c.sign(c.own().List, c.own(), entry.KindMachine, says.id, string(value))
		c.copies(e)
		if out := b.receive(c, e); out.State != Kept || !strings.Contains(out.Reason, says.why+becomesNew) {
			t.Errorf("%s with the key %s = %+v, want it kept without effect for %q", says.id, says.key, out, says.why)
		}
	}
	// One that has not heard of the removal yet may still say that the machine is in.
	for _, key := range []string{gone.own().PublicKey, other.own().PublicKey} {
		value, err := entry.Encode(present(gone.name, key))
		c.must(err)
		e := c.sign(c.own().List, c.own(), entry.KindMachine, gone.id(), string(value))
		c.copies(e)
		b.receive(c, e)
	}
	if diff := difference("before", before, "after", dbtest.SharedRows(t, b.db)); diff != "" {
		t.Errorf("what is known of the machines changed:\n%s", diff)
	}
	a.works("later", 1)
	exchange(a, b)
	if l, _, err := b.db.ListOf(a.own().List); err != nil || l.Number != a.own().Number {
		t.Errorf("the list of laptop came to %d, %v, want %d", l.Number, err, a.own().Number)
	}
}

// TestAMachineThatJoinsLateGetsEveryList joins a fourth machine after one was removed. It gets the
// whole list of every machine in whichever order they come, and of the removed one what the
// removal names, also from a machine that took more of it before it heard of that.
func TestAMachineThatJoinsLateGetsEveryList(t *testing.T) {
	t.Parallel()
	a, b := newPair(t)
	c := newMachine(t, "tower")
	pair(b, c)
	a.livesALittle()
	c.livesALittle()
	exchange(a, b)
	exchange(b, c)
	last := a.own()
	c.removes(a.id())
	a.bind("after", "after", 1, nil)
	exchange(a, b)
	exchange(b, c)
	b.livesALittle()
	exchange(b, c)
	la, lb, lc := last.List, b.own().List, c.own().List
	for from, orders := range map[*machine][][]string{
		c: {{la, lb, lc}, {la, lc, lb}, {lb, la, lc}, {lb, lc, la}, {lc, la, lb}, {lc, lb, la}},
		b: {{lc, lb, la}, {lc, la, lb}},
	} {
		for _, order := range orders {
			d := newMachine(t, "attic")
			d.knows(from)
			for range order {
				for _, list := range order {
					has, _, err := d.db.ListOf(list)
					d.must(err)
					for _, e := range from.entries(list, has.Number) {
						if d.receive(from, e).State == Refused {
							break
						}
					}
				}
			}
			d.must(Settle(d.deps()))
			for _, h := range []changes.Head{last, b.own(), c.own()} {
				if got, _, err := d.db.ListOf(h.List); err != nil || got.Number != h.Number {
					t.Errorf("from %s in the order %v it has the list of %s up to %d, %v, want %d", from.name, order, h.Machine, got.Number, err, h.Number)
				}
			}
			if m, _, err := d.db.KnownMachine(a.id()); err != nil || !m.Removed {
				t.Errorf("from %s in the order %v the removed machine is %+v, %v", from.name, order, m, err)
			}
			rows := slices.DeleteFunc(dbtest.SharedRows(t, d.db), func(r string) bool { return strings.HasPrefix(r, "machine id="+d.id()) })
			if diff := difference("tower", dbtest.SharedRows(t, c.db), "attic", rows); diff != "" {
				t.Errorf("from %s in the order %v the rows differ:\n%s", from.name, order, diff)
			}
		}
	}
}

// TestWhatWaitedChangesNoLaterWord gives a machine a list of which it can do nothing with some
// entries, as an older version of relevo, and then all of it. The rows are those of a machine
// that could do everything in order.
func TestWhatWaitedChangesNoLaterWord(t *testing.T) {
	t.Parallel()
	why, url := "a question", siteURL
	a := newMachine(t, "laptop")
	a.bind("held", "shop", 1, sent(1))
	a.closes("held", "shop", 1, "first")
	a.write(func(t *db.Tx) error {
		return errors.Join(t.BindingRemove("held", a.now), t.ChainPut(someChain("c1", "shop", "running", a.now)))
	})
	a.bind("again", "again", 1, sent(1))
	a.finishes("again", 1)
	a.write(func(t *db.Tx) error { return t.ChainDelete("", "shop") })
	a.now = a.now.Add(time.Hour)
	// The name goes to others, and a binding that was done goes on in its round and ends again.
	a.bind("holds", "shop", 1, sent(1))
	a.write(func(t *db.Tx) error { return t.ChainPut(someChain("c2", "shop", "running", a.now)) })
	a.bind("again", "again", 1, func(w *db.BindingWrite) {
		w.Binding.State = "needs_you"
		w.Rounds = []db.Round{{Number: 1, StartedAt: startedAt, Outcome: "open", NeedsOwner: &why}}
	})
	a.closes("again", "again", 1, "the last word")
	a.finishes("again", 2)
	for i := range 2 {
		a.set(config.Servers, []string{serverOne, serverTwo}[i])
		a.write(func(t *db.Tx) error {
			_, err := t.LimitPut(db.Limit{Subject: "anthropic", Value: fmt.Appendf(nil, "[%d]", i), Stamp: hlc.At(a.now), UpdatedAt: a.now})
			return errors.Join(err, t.InstallationTouch(a.id(), fmt.Sprint("name", i), a.now))
		})
		answer := []db.Consent{db.ConsentYes, db.ConsentNo}[i]
		_, err := a.db.SetRepoConsent(db.Repo{OriginURL: &url}, answer, a.now)
		a.must(err)
		a.now = a.now.Add(time.Minute)
	}
	list := a.entries(a.own().List, 0)

	gives := func(what string, waits func(i int) bool) []string {
		m := newMachine(t, "tower")
		m.knows(a)
		m.now = a.now
		for i, e := range list {
			if i > 0 && waits(i) {
				for _, hash := range e.Files {
					m.give(a, hash)
				}
				m.write(func(t *db.Tx) error { return t.EntryPut(e, false) })
				continue
			}
			// What is said of a binding that is not here yet waits for it.
			if out := m.receive(a, e); out.State != Applied && out.State != Kept {
				t.Fatalf("%s: entry %d = %+v", what, e.Number, out)
			}
		}
		m.must(Settle(m.deps()))
		if left := m.waiting(); len(left) > 0 {
			t.Errorf("%s: %d entries wait still, the first is %s %s", what, len(left), left[0].Kind, left[0].Key)
		}
		if wrong := dbtest.Miscopied(t, m.db); len(wrong) > 0 {
			t.Errorf("%s: %s", what, strings.Join(wrong, "\n"))
		}
		wantLog(m, "again", 1, "1 prompt, 2 report, 001-report.md: the last word")
		rows := slices.DeleteFunc(dbtest.SharedRows(t, m.db), func(r string) bool { return strings.Contains(r, m.id()) })
		m.close()
		return rows
	}
	want := gives("in order", func(int) bool { return false })
	check := func(what string, waits func(i int) bool) {
		if rows := gives(what, waits); !slices.Equal(rows, want) {
			t.Errorf("%s:\n%s", what, difference("in order", want, "after waiting", rows))
		}
	}
	for n := range list {
		check(fmt.Sprintf("entry %d, %s %s, waits", n+1, list[n].Kind, list[n].Key), func(i int) bool { return i == n })
		check(fmt.Sprintf("the first %d wait", n+1), func(i int) bool { return i <= n })
		check(fmt.Sprintf("entry %d waits and every third one", n+1), func(i int) bool { return i == n || i%3 == n%3 })
	}
}

// TestNobodyWritesInAnothersName tries every way to be somebody else.
func TestNobodyWritesInAnothersName(t *testing.T) {
	t.Parallel()
	a, b := newPair(t)
	thief := newMachine(t, "thief")
	a.livesALittle()
	exchange(a, b)
	last := a.own()
	binding := string(a.entries(last.List, 0)[last.Number-1].Value)

	// Without the key of the list.
	b.refuses(thief.sign(last.List, last, entry.KindBinding, "x", binding), entry.ErrSignature.Error())
	changed := a.sign(last.List, last, entry.KindBinding, "x", binding)
	changed.Value = []byte(strings.Replace(binding, "laptop", "lapdog", 1))
	b.refuses(changed, entry.ErrHash.Error())
	// With a list of its own that says it is somebody else.
	says := func(machine, key string) string {
		return fmt.Sprintf(`{"name":%q,"public_key":%q,"state":"present","through":{}}`, machine, key)
	}
	own := thief.own().PublicKey
	for who, why := range map[string]string{a.id(): "it is known here by another key", b.id(): "it is known here by another key", thief.id(): "no machine here knows"} {
		b.refuses(thief.sign("01NEW"+who, changes.Head{}, entry.KindMachine, who, says("laptop", own)), why)
	}
	b.refuses(thief.sign("01NEW", changes.Head{}, entry.KindMachine, a.id(), says("laptop", last.PublicKey)), entry.ErrSignature.Error())
	b.refuses(a.sign("01NEW", changes.Head{}, entry.KindBinding, "x", binding), "does not begin with its machine")

	// A machine that is known here writes only its own rows, with its own list and key.
	b.livesALittle()
	before := dbtest.SharedRows(t, b.db)
	for kind, key := range map[entry.Kind]string{entry.KindBinding: "zen-b", entry.KindRound: "zen-b/1", entry.KindChain: "zen-c", entry.KindMachine: thief.id()} {
		last := a.own()
		var value string
		if kind != entry.KindMachine {
			for _, e := range b.entries(b.own().List, 0) {
				if e.Kind == kind && e.Key == key {
					value = string(e.Value)
				}
			}
		}
		e := a.sign(last.List, last, kind, key, value)
		e.Files = nil
		if out := b.receive(a, e); out.State != Kept || out.Reason == "" {
			t.Errorf("an entry of the other's %s = %+v, want it kept and not applied", kind, out)
		}
		// The thief's list goes on from there, so the next try needs the same end on a.
		a.copies(e)
	}
	if diff := difference("before", before, "after", dbtest.SharedRows(t, b.db)); diff != "" {
		t.Errorf("rows of another were written:\n%s", diff)
	}
}

// copies puts an entry that was made by hand at the end of this machine's own list.
func (m *machine) copies(e changes.Entry) {
	m.t.Helper()
	// Its rows are not what such a list says, and opening the file by hand tells the watch of
	// every closed database so.
	dbtest.RawOpen(m.t, db.SharedPath(m.dir))
	m.write(func(t *db.Tx) error { return t.EntryPut(e, true) })
}

// TestAStampFarAheadNeverMovesTheClock pins that a value from a clock days ahead is told of
// and not taken, and that this machine's own stamps do not follow it.
func TestAStampFarAheadNeverMovesTheClock(t *testing.T) {
	t.Parallel()
	a, b := newPair(t)
	a.now = startedAt.Add(48 * time.Hour)
	a.livesALittle()
	a.write(func(tx *db.Tx) error {
		_, err := changes.Append(tx, a.now, entry.KindSetting, "policy", entry.Setting{Value: `{"max_switches":1}`, Stamp: math.MaxUint64}, nil)
		return err
	})
	exchange(a, b)
	if got := b.body(config.Servers); got != "" {
		t.Errorf("the servers are %s, want none", got)
	}
	var why []string
	revs, err := b.cfg.Log(0)
	b.must(err)
	for _, r := range revs {
		why = append(why, r.Source+": "+r.Message)
	}
	if want := []string{"sync-superseded:laptop: the clock of laptop is ahead", "sync-superseded:laptop: the clock of laptop is ahead"}; !slices.Equal(why, want) {
		t.Errorf("the history says %q, want %q", why, want)
	}
	if limits, err := b.db.Limits(""); err != nil || len(limits) != 0 {
		t.Errorf("limits = %+v, %v, want none", limits, err)
	}
	b.set(config.Servers, serverTwo)
	b.write(func(t *db.Tx) error {
		s, _, err := t.Setting("servers/zen")
		if got := s.Stamp.Time(); err == nil && !got.Equal(startedAt) {
			err = fmt.Errorf("this machine stamps at %s, want %s", got, startedAt)
		}
		return err
	})
	// Its own machine has those values, so the others take them when the time has come. The
	// one at the end of all time waits for good.
	b.now = a.now
	b.must(Resume(b.deps()))
	b.must(Settle(b.deps()))
	if got := b.body(config.Servers); got != serverOne {
		t.Errorf("two days later the servers are %s, want the newest edit", got)
	}
	wantConflicts(b, "2222 of 01ZEN for 01LAPTOP")
	if n := len(b.waiting()); n != 1 {
		t.Errorf("%d entries wait, want one", n)
	}
	// Half a day is within what clocks do.
	a, b = newPair(t)
	a.now = startedAt.Add(12 * time.Hour)
	a.livesALittle()
	exchange(a, b)
	equal(a, b)
}

// TestAValueFromAheadIsTakenWhenItsTimeHasCome lets days go by on two machines that are never
// started again, and only exchange what they have.
func TestAValueFromAheadIsTakenWhenItsTimeHasCome(t *testing.T) {
	t.Parallel()
	a, b := newPair(t)
	a.edits(1111, 48*time.Hour)
	exchange(a, b)
	if got, n := b.body(config.Servers), len(b.waiting()); got != "" || n != 1 {
		t.Fatalf("the servers are %s and %d entries wait, want none and one", got, n)
	}
	log, err := b.cfg.Log(0)
	b.must(err)
	b.now = a.now
	exchange(a, b)
	if n := len(b.waiting()); n != 0 {
		t.Errorf("%d entries wait, want none", n)
	}
	if after, err := b.cfg.Log(0); err != nil || len(after) != len(log)+1 {
		t.Errorf("the history has %d lines after %d, %v, want one more", len(after), len(log), err)
	}
	equal(a, b)
}

// TestAValueThatFitsNoRowStopsNothing sends values that no version writes between good ones.
func TestAValueThatFitsNoRowStopsNothing(t *testing.T) {
	t.Parallel()
	a, b := newPair(t)
	bad := map[string]string{
		"setting policy":    `{"value":{"max_switches":"many"},"stamp":"5"}`,
		"setting servers/x": `{"value":null,"removed":false,"stamp":"5"}`,
		"setting gone/x":    `{"value":{},"stamp":"5"}`,
		"setting actors":    `7`,
		"limit /x":          `{"stamp":"one"}`,
		"project x":         `[]`,
		"machine x":         `"x"`,
		"binding b":         `{"name":"../x","created_at":"2026-12-01T08:00:00.000Z","doc":{}}`,
		"chain c":           `{"name":"zen/x","created_at":"2026-12-01T08:00:00.000Z","updated_at":"2026-12-01T08:00:00.000Z"}`,
		"round laptop-b/0":  `{}`,
		"round laptop-b/01": `{}`,
		"round laptop-b":    `{}`,
		"round laptop-b/7":  `{"phase":"finished","row":{"started_at":"2026-12-01T08:00:00.000Z","outcome":"open"},"events":[{"seq":1,"entry":"x"}]}`,
		"round laptop-b/8":  `{"phase":"finished","row":{"started_at":"2026-12-01T08:00:00.000Z","outcome":"open"},"files":[{"name":"008-report.md","hash":"` + strings.Repeat("a", 64) + `","bytes":1,"mtime":"2026-12-01T08:00:00Z"}]}`,
		"round laptop-b/10": `{"phase":"finished","row":{"started_at":"2026-12-01T08:00:00.000Z","outcome":"open"},"files":[{"name":"010-report.md","hash":"` + strings.Repeat("a", 64) + `","bytes":1,"mtime":"soon"}]}`,
		"round laptop-b/11": `{"phase":"finished","row":{"started_at":"2026-12-01T08:00:00.000Z","outcome":"nice"}}`,
	}
	a.livesALittle()
	for what, value := range bad {
		kind, key, _ := strings.Cut(what, " ")
		a.copies(a.sign(a.own().List, a.own(), entry.Kind(kind), key, value))
	}
	badFile := a.sign(a.own().List, a.own(), entry.KindBinding, "y", `{}`)
	badFile.Files = []string{"../../etc/passwd"}
	entry.Sign(a.key(), a.own().Hash, &badFile)
	a.copies(badFile)
	// Their entries name the file, which is here: only the name is wrong.
	report := a.put("a report")
	paths := []string{"../report.md", "/report.md", `009-report.md\u0000`}
	for i, name := range paths {
		badName := a.sign(a.own().List, a.own(), entry.KindRound, fmt.Sprint("laptop-b/", 12+i), `{"phase":"finished","row":{"started_at":"2026-12-01T08:00:00.000Z","outcome":"open"},"files":[{"name":"`+
			name+`","hash":"`+report.Hash+`","bytes":8,"mtime":"2026-12-01T08:00:00Z"}]}`)
		badName.Files = []string{report.Hash}
		entry.Sign(a.key(), a.own().Hash, &badName)
		a.copies(badName)
	}
	a.bind("last", "last", 1, nil)
	deliver(a, b)
	if has, want := func() int64 { l, _, _ := b.db.ListOf(a.own().List); return l.Number }(), a.own().Number; has != want {
		t.Errorf("the list came to %d, want %d", has, want)
	}
	if n, want := len(b.waiting()), len(bad)+1+len(paths); n != want {
		t.Errorf("%d entries are kept without rows, want %d", n, want)
	}
	rows := strings.Join(dbtest.SharedRows(t, b.db), "\n")
	if !strings.Contains(rows, "id=last") || strings.Contains(rows, "name=../x") {
		t.Errorf("the rows are\n%s", rows)
	}
}

// TestAFileIsHeldUntilItsRowIsCommitted removes unused files as fast as it can while rounds
// with files arrive. A file that is found must not go before the row that names it is there.
func TestAFileIsHeldUntilItsRowIsCommitted(t *testing.T) {
	t.Parallel()
	a, b := newPair(t)
	a.bind("b1", "webshop", 1, sent(1))
	for n := range 40 {
		a.closes("b1", "webshop", n+1, fmt.Sprint("report ", n))
	}
	a.finishes("b1", 41)
	stop, stopped := make(chan struct{}), make(chan error, 1)
	go func() {
		for {
			select {
			case <-stop:
				stopped <- nil
				return
			default:
				if _, err := b.files.Collect(b.db.FileUsed); err != nil {
					stopped <- err
					return
				}
			}
		}
	}()
	deliver(a, b)
	close(stop)
	if err := <-stopped; err != nil {
		t.Fatal(err)
	}
	b.whole(a)
	if got := b.saved(); len(got) != 40 {
		t.Errorf("%d files are here, want the 40 of the rounds", len(got))
	}
}

// TestAFileNobodyHasAnyMoreIsDoneWithout receives a round of which one file is nowhere. Its
// row is there and names it, and the other file was still asked for.
func TestAFileNobodyHasAnyMoreIsDoneWithout(t *testing.T) {
	t.Parallel()
	a, b := newPair(t)
	kept, lost := a.put("a report"), a.put("a drawing")
	a.bind("b1", "webshop", 2, func(w *db.BindingWrite) {
		kept.Name, kept.Round, lost.Name, lost.Round = "001-report.md", 1, "001-builder/drawing.svg", 1
		w.Rounds = []db.Round{{Number: 1, StartedAt: startedAt, ClosedAt: &startedAt, Outcome: "reported"}}
		w.Files = []db.RoundFile{kept, lost}
	})
	for _, e := range a.entries(a.own().List, 0) {
		out, err := ReceiveWithout(b.deps(), e, []string{lost.Hash})
		b.must(err)
		if len(e.Files) > 0 {
			if out.State != NeedsFiles || !slices.Equal(out.Files, []string{kept.Hash}) {
				t.Errorf("the round = %+v, want only %s asked for", out, kept.Hash)
			}
			b.give(a, kept.Hash)
			out, err = ReceiveWithout(b.deps(), e, []string{lost.Hash})
			b.must(err)
		}
		if out.State != Applied {
			t.Errorf("%s %s = %+v", e.Kind, e.Key, out)
		}
	}
	if rows, err := b.db.RoundFileList("b1"); err != nil || len(rows) != 2 {
		t.Errorf("the files of the round = %+v, %v, want both named", rows, err)
	}
}

// TestAnEntryThatCannotBeKeptIsRefused sends text that the database would change, after which
// no machine could check the entry. That is said, and is no failure of this machine.
func TestAnEntryThatCannotBeKeptIsRefused(t *testing.T) {
	t.Parallel()
	a, b := newPair(t)
	exchange(a, b)
	b.refuses(a.sign(a.own().List, a.own(), "weather", "\xff", `{}`), "not UTF-8")
}
