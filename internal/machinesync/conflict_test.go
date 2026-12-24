package machinesync

import (
	"encoding/json"
	"fmt"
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

func server(port int) string {
	return fmt.Sprintf(`{"zen":{"url":"https://zen:%d","fingerprint":"sha256:abcd"}}`, port)
}

// edits sets the one server a moment after everything before.
func (m *machine) edits(port int, after time.Duration) {
	m.t.Helper()
	m.now = startedAt.Add(after)
	m.set(config.Servers, server(port))
}

// conflicts is what the owner is told here, as "lost on machine, kept on machine".
func (m *machine) conflicts() (out []string) {
	m.t.Helper()
	list, err := m.db.Conflicts()
	m.must(err)
	for _, c := range list {
		row, err := m.cfg.Revision(c.LostRev)
		m.must(err)
		var lost []config.Change
		m.must(json.Unmarshal(row.Changes, &lost))
		if len(lost) != 1 || lost[0].Path != c.Key {
			m.t.Errorf("revision %d is of %s, want it of %s", c.LostRev, row.Changes, c.Key)
		}
		port := "removed"
		if _, rest, ok := strings.Cut(string(lost[0].After), "https://zen:"); ok {
			port = rest[:4]
		}
		out = append(out, port+" of "+c.Lost.Machine+" for "+c.Kept.Machine)
	}
	return out
}

func wantConflicts(m *machine, want ...string) {
	m.t.Helper()
	if got := m.conflicts(); !slices.Equal(got, want) {
		m.t.Errorf("%s tells %q, want %q", m.name, got, want)
	}
}

// TestConflictIsToldOnBothMachinesOnce edits one item on two machines that do not know of
// each other's edit.
func TestConflictIsToldOnBothMachinesOnce(t *testing.T) {
	t.Parallel()
	a, b := newPair(t)
	a.edits(1000, 0)
	exchange(a, b)
	a.edits(1111, time.Minute)
	b.edits(2222, 2*time.Minute)
	for range 3 {
		exchange(a, b)
		equal(a, b)
		for _, m := range []*machine{a, b} {
			wantConflicts(m, "1111 of 01LAPTOP for 01ZEN")
			if got := m.body(config.Servers); got != server(2222) {
				t.Errorf("%s has the server %s, want the newer edit", m.name, got)
			}
		}
	}
	told, err := a.db.Conflicts()
	a.must(err)
	a.must(a.db.ConflictsSeen(told, a.now))
	a.must(Conflicts(a.deps(), []string{"servers/zen"}))
	wantConflicts(a)
	wantConflicts(b, "1111 of 01LAPTOP for 01ZEN")

	// A machine that joins later had no part in it.
	c := newMachine(t, "tower")
	pair(b, c)
	exchange(b, c)
	exchange(a, b)
	equal(a, b, c)
	wantConflicts(c)

	// A removal is an edit like any other.
	a.edits(3333, time.Hour)
	b.now = startedAt.Add(2 * time.Hour)
	b.set(config.Servers, `{}`)
	exchange(a, b)
	wantConflicts(a, "3333 of 01LAPTOP for 01ZEN")
	a.now = startedAt.Add(3 * time.Hour)
	a.edits(4444, 4*time.Hour)
	exchange(a, b)
	a.set(config.Servers, `{}`)
	b.edits(5555, 5*time.Hour)
	exchange(a, b)
	wantConflicts(a, "3333 of 01LAPTOP for 01ZEN", "removed of 01LAPTOP for 01ZEN")
}

// TestAnEditMadeKnowingTheOtherIsNoConflict pins what is told to nobody: an edit over the
// other one, also over one that came from a third machine, and two edits that say the same.
func TestAnEditMadeKnowingTheOtherIsNoConflict(t *testing.T) {
	t.Parallel()
	a, b := newPair(t)
	c := newMachine(t, "tower")
	pair(b, c)
	for i, m := range []*machine{a, b, c, a, c} {
		m.edits(1000+i, time.Duration(i)*time.Minute)
		exchange(a, b)
		exchange(b, c)
		exchange(a, b)
	}
	a.edits(7777, time.Hour)
	c.edits(7777, 2*time.Hour)
	exchange(a, b)
	exchange(b, c)
	exchange(a, b)
	for _, m := range []*machine{a, b, c} {
		wantConflicts(m)
	}
	equal(a, b, c)
}

// TestAnEditOnItsWayIsWaitedFor gives a machine the newest edit before the one that it was
// made over: what looks lost until then was known to its author.
func TestAnEditOnItsWayIsWaitedFor(t *testing.T) {
	t.Parallel()
	b, c, d := newMachine(t, "zen"), newMachine(t, "tower"), newMachine(t, "attic")
	pair(b, c)
	pair(b, d)
	d.edits(1111, time.Minute) // it would be told that this one is lost
	exchange(b, d)
	b.edits(2222, 2*time.Minute)
	d.knows(c)
	exchange(b, c)
	c.edits(3333, 3*time.Minute)
	// c's list comes to d, and not yet that of b which has the edit in between.
	for _, e := range c.entries(c.own().List, 0) {
		if out := d.receive(c, e); out.State != Applied {
			t.Fatalf("entry %d = %+v", e.Number, out)
		}
	}
	d.must(Settle(d.deps()))
	if got := d.conflicts(); len(got) > 0 {
		t.Errorf("told of %q before the edit between them is here", got)
	}
	deliver(b, d)
	d.must(Settle(d.deps()))
	wantConflicts(d)
	if keys, err := touched(d.db); err != nil || len(keys) != 0 {
		t.Errorf("still to look at: %v, %v", keys, err)
	}
}

// TestTheSameEditMadeTwiceIsNoLoss has two machines say the same of an item, and one change it
// after they met. Nobody lost a thing, and neither machine may be told otherwise: the one that
// gets both at once, as little as the one that saw them one by one.
func TestTheSameEditMadeTwiceIsNoLoss(t *testing.T) {
	t.Parallel()
	a, b := newPair(t)
	b.edits(1111, time.Minute)
	a.edits(1111, 2*time.Minute)
	deliver(a, b)
	b.must(Settle(b.deps()))
	b.edits(2222, 3*time.Minute)
	exchange(a, b)
	wantConflicts(a)
	wantConflicts(b)
	if a.body(config.Servers) != b.body(config.Servers) || !strings.Contains(a.body(config.Servers), "2222") {
		t.Errorf("the servers are %s and %s", a.body(config.Servers), b.body(config.Servers))
	}
}

// TestAnEditMadeOverALaterOneIsToldOf has a machine whose clock went back change what is in
// force. What was there stays, by the order of the times, and its edit is told of as lost.
func TestAnEditMadeOverALaterOneIsToldOf(t *testing.T) {
	t.Parallel()
	a, b := newPair(t)
	a.edits(1111, time.Hour)
	exchange(a, b)
	b.write(func(tx *db.Tx) error {
		row, _, err := tx.Setting("servers/zen")
		if err != nil {
			return err
		}
		_, err = changes.Append(tx, b.now, entry.KindSetting, "servers/zen", entry.Setting{
			Value: `{"url":"https://zen:2222","fingerprint":"sha256:abcd"}`, Stamp: hlc.At(startedAt), Replaced: &entry.Edit{Stamp: row.Stamp, Machine: row.Machine},
		}, nil)
		return err
	})
	exchange(a, b)
	wantConflicts(a, "2222 of 01ZEN for 01LAPTOP")
}

// TestAnEditFromBeforeTheListsIsNotWaitedFor makes both edits over one that no list has: it
// is from before either machine had a list.
func TestAnEditFromBeforeTheListsIsNotWaitedFor(t *testing.T) {
	t.Parallel()
	a, b := newPair(t)
	for i, m := range []*machine{a, b} {
		m.write(func(tx *db.Tx) error {
			_, err := changes.Append(tx, m.now, entry.KindSetting, "servers/zen", entry.Setting{
				Value: entry.Text(`{"url":"https://zen:` + fmt.Sprint(1111*(i+1)) + `","fingerprint":"sha256:abcd"}`),
				Stamp: hlc.At(startedAt.Add(time.Duration(i) * time.Minute)), Replaced: &entry.Edit{Stamp: 7, Machine: "01GONE"},
			}, nil)
			return err
		})
	}
	// The rows of it, which the entries above were made without.
	for _, m := range []*machine{a, b} {
		m.copiesRow("servers/zen")
	}
	exchange(a, b)
	for _, m := range []*machine{a, b} {
		wantConflicts(m, "1111 of 01LAPTOP for 01ZEN")
	}
}

// TestAnEditFromBeforeTheListOfItsMachineIsNotWaitedFor makes an edit over one of a machine whose
// list is here and began after it, so it never comes.
func TestAnEditFromBeforeTheListOfItsMachineIsNotWaitedFor(t *testing.T) {
	t.Parallel()
	a, b := newPair(t)
	a.edits(1111, time.Minute)
	b.write(func(tx *db.Tx) error {
		_, err := changes.Append(tx, b.now, entry.KindSetting, "servers/zen", entry.Setting{
			Value: `{"url":"https://zen:2222","fingerprint":"sha256:abcd"}`, Stamp: hlc.At(startedAt.Add(time.Hour)),
			Replaced: &entry.Edit{Stamp: hlc.At(startedAt.Add(-time.Hour)), Machine: a.id()},
		}, nil)
		return err
	})
	b.copiesRow("servers/zen")
	exchange(a, b)
	for _, m := range []*machine{a, b} {
		wantConflicts(m, "1111 of 01LAPTOP for 01ZEN")
	}
}

// TestAnEditFromBeforeItsReadersListIsWaitedFor has a machine build on an edit that was made
// before its own list began, and come to a third one before that edit does. What that looks like
// is a conflict, and it is none: whoever made the edit between them knew the first.
func TestAnEditFromBeforeItsReadersListIsWaitedFor(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		listed bool
		// after is how long after its list began zen makes its edit.
		after time.Duration
	}{{true, time.Minute}, {false, time.Minute}, {true, 0}} {
		attic, zen, listed := newMachine(t, "attic"), newMachine(t, "zen"), c.listed
		pair(attic, zen)
		attic.edits(1111, 0)
		if deliver(attic, zen); listed {
			deliver(zen, attic)
		}
		zen.edits(2222, c.after)
		tower := beganAt(t, "tower", startedAt.Add(time.Hour))
		pair(zen, tower)
		exchange(zen, tower)
		tower.edits(3333, 2*time.Hour)
		attic.knows(tower)
		for _, e := range tower.entries(tower.own().List, 0) {
			if out := attic.receive(tower, e); out.State != Applied {
				t.Fatalf("entry %d = %+v", e.Number, out)
			}
		}
		attic.must(Settle(attic.deps()))
		if keys, err := touched(attic.db); err != nil || len(keys) != 1 {
			t.Errorf("the list of zen is here: %v; still to look at: %v, %v, want the item", listed, keys, err)
		}
		wantConflicts(attic)
		deliver(zen, attic)
		attic.must(Settle(attic.deps()))
		wantConflicts(attic)
		if keys, err := touched(attic.db); err != nil || len(keys) != 0 {
			t.Errorf("the list of zen was here: %v; still to look at: %v, %v", listed, keys, err)
		}
	}
}

// TestTwoRemovalsOfOneMachineEndAlike has two machines take out a third one, of which one of them
// has an edit more, in both orders. Both end with that edit, and are told of the later conflict
// about what was made over it.
func TestTwoRemovalsOfOneMachineEndAlike(t *testing.T) {
	t.Parallel()
	for _, moreFirst := range []bool{false, true} {
		laptop, tower, zen := newMachine(t, "laptop"), newMachine(t, "tower"), newMachine(t, "zen")
		for _, p := range [][2]*machine{{laptop, tower}, {tower, zen}, {laptop, zen}, {laptop, tower}} {
			pair(p[0], p[1])
			exchange(p[0], p[1])
		}
		laptop.edits(1500, time.Minute)
		exchange(laptop, zen)
		zen.edits(2222, 2*time.Minute)
		exchange(laptop, zen)
		first, second := tower, laptop
		if moreFirst {
			first, second = laptop, tower
		}
		first.removes(zen.id())
		deliver(first, second)
		second.must(Settle(second.deps()))
		second.removes(zen.id())
		tower.edits(3333, time.Hour)
		laptop.edits(4444, 2*time.Hour)
		exchange(laptop, tower)
		equal(laptop, tower)
		if a, b := laptop.heads(), tower.heads(); len(a) != 3 || !slices.Equal(a, b) {
			t.Errorf("the one with more is first: %v; the lists end at\n%+v and\n%+v", moreFirst, a, b)
		}
		for _, m := range []*machine{laptop, tower} {
			wantConflicts(m, "3333 of 01TOWER for 01LAPTOP")
			if keys, err := touched(m.db); err != nil || len(keys) != 0 {
				t.Errorf("%s has still to look at %v, %v", m.name, keys, err)
			}
		}
	}
}

// copiesRow writes the row that this machine's last entry of a setting says.
func (m *machine) copiesRow(key string) {
	m.t.Helper()
	m.write(func(t *db.Tx) error {
		t.Arriving()
		made, err := t.EntriesOf(entry.KindSetting, key)
		if err != nil {
			return err
		}
		e := made[len(made)-1]
		var v entry.Setting
		if err := decode(e.Entry, &v); err != nil {
			return err
		}
		return t.SettingPut(db.Setting{Key: key, Value: json.RawMessage(v.Value), Stamp: v.Stamp, Machine: e.Machine})
	})
}

// TestArrivalOrderDoesNotChangeConflicts makes edits on three machines and brings them
// together over every route.
func TestArrivalOrderDoesNotChangeConflicts(t *testing.T) {
	t.Parallel()
	routes := [][][2]int{
		{{0, 1}, {1, 2}, {0, 1}},
		{{1, 2}, {0, 1}, {1, 2}},
		{{0, 2}, {0, 1}, {0, 2}},
		{{0, 2}, {1, 2}, {0, 2}, {0, 1}, {1, 2}},
	}
	var want []string
	for i, route := range routes {
		all := []*machine{newMachine(t, "laptop"), newMachine(t, "tower"), newMachine(t, "zen")}
		pair(all[0], all[1])
		pair(all[1], all[2])
		pair(all[0], all[2])
		all[0].edits(1000, 0)
		exchange(all[0], all[1])
		exchange(all[0], all[2])
		for j, m := range all {
			m.edits(1111*(j+1), time.Duration(j+1)*time.Minute)
		}
		all[0].edits(4444, 10*time.Second) // a second edit over its own, made by a slower clock
		for _, r := range route {
			for deliver(all[r[0]], all[r[1]])+deliver(all[r[1]], all[r[0]]) > 0 {
			}
		}
		equal(all...)
		var got []string
		for _, m := range all {
			m.must(Settle(m.deps()))
			told := m.conflicts()
			slices.Sort(told)
			got = append(got, m.name+": "+strings.Join(told, ", "))
		}
		if want == nil {
			want = got
			if !strings.Contains(got[0], "of 01LAPTOP for 01ZEN") || !strings.Contains(got[1], "2222 of 01TOWER for 01ZEN") || strings.Count(got[2], "for 01ZEN") != 2 {
				t.Errorf("told are %q", got)
			}
		}
		if !slices.Equal(got, want) {
			t.Errorf("route %d tells %q, want %q", i, got, want)
		}
	}
}

// TestRestoreBringsTheLoserBack takes the value back out of the history as a new edit, which
// then holds on both machines and is no conflict itself.
func TestRestoreBringsTheLoserBack(t *testing.T) {
	t.Parallel()
	a, b := newPair(t)
	a.edits(1111, time.Minute)
	b.edits(2222, 2*time.Minute)
	exchange(a, b)
	told, err := a.db.Conflicts()
	a.must(err)
	if len(told) != 1 {
		t.Fatalf("conflicts = %+v, want one", told)
	}
	a.now = startedAt.Add(time.Hour)
	a.must(a.cfg.WithClock(func() time.Time { return a.now }).Restore(told[0].Key, told[0].LostRev))
	exchange(a, b)
	equal(a, b)
	for _, m := range []*machine{a, b} {
		if got := m.body(config.Servers); got != server(1111) {
			t.Errorf("%s has the server %s, want the one that was lost", m.name, got)
		}
		wantConflicts(m, "1111 of 01LAPTOP for 01ZEN")
	}
}

// TestAnEditOfARemovedMachineIsNotWaitedForForEver has a machine removed here just before an edit
// of its own that another one took and built on. That edit never comes, and later conflicts of
// the same item must still be told of. One that was made before the removal is waited for.
func TestAnEditOfARemovedMachineIsNotWaitedForForEver(t *testing.T) {
	t.Parallel()
	for _, takes := range []int64{0, 1} {
		a, z, c := newMachine(t, "laptop"), newMachine(t, "zen"), newMachine(t, "tower")
		for _, p := range [][2]*machine{{a, z}, {z, c}, {a, c}, {a, z}} {
			pair(p[0], p[1])
			exchange(p[0], p[1])
		}
		last := a.own()
		a.edits(1111, time.Minute)
		exchange(a, c)
		z.says(a.id(), entry.Machine{
			Name: a.name, PublicKey: last.PublicKey, State: entry.MachineRemoved, Through: map[string]int64{last.List: last.Number + takes},
		})
		c.edits(2222, 2*time.Minute)
		// The edit of c alone, as when the connection goes away before the list of a comes.
		for _, e := range c.entries(c.own().List, 0) {
			z.receive(c, e)
		}
		z.must(Settle(z.deps()))
		if keys, err := touched(z.db); err != nil || (len(keys) == 1) != (takes == 1) {
			t.Errorf("the machine was removed after %d of its edits: still to look at %v, %v", takes, keys, err)
		}
		exchange(z, c)
		c.edits(3333, 48*time.Hour)
		z.edits(4444, 47*time.Hour)
		exchange(z, c)
		for _, m := range []*machine{z, c} {
			wantConflicts(m, "4444 of 01ZEN for 01TOWER")
			if keys, err := touched(m.db); err != nil || len(keys) != 0 {
				t.Errorf("%s has still to look at %v, %v", m.name, keys, err)
			}
		}
	}
}

// TestAnEditOfAStoppedListIsNotWaitedForForEver has a machine build on an edit that is only in its
// version of a third one's list. The other machine never gets that edit, and must still be told
// that its own one lost, and of every later conflict of the item.
func TestAnEditOfAStoppedListIsNotWaitedForForEver(t *testing.T) {
	t.Parallel()
	a, b, c := twoVersions(t)
	a.edits(1111, time.Hour)
	exchange(a, b)
	c.edits(2222, 2*time.Hour)
	b.edits(3333, 3*time.Hour)
	exchange(b, c)
	wantConflicts(c, "2222 of 01TOWER for 01ZEN")
	b.edits(4444, 5*time.Hour)
	c.edits(5555, 4*time.Hour)
	exchange(b, c)
	wantConflicts(c, "2222 of 01TOWER for 01ZEN", "5555 of 01TOWER for 01ZEN")
	for _, m := range []*machine{b, c} {
		if keys, err := touched(m.db); err != nil || len(keys) != 0 {
			t.Errorf("%s has still to look at %v, %v", m.name, keys, err)
		}
	}
}

// TestOfTwoEditsAtOneTimeTheSameHoldsInEveryOrder gives a machine the edits that two others made
// with the same stamp, in both orders, of everything that anyone may edit. A project that nobody
// answered for has no stamp at all.
func TestOfTwoEditsAtOneTimeTheSameHoldsInEveryOrder(t *testing.T) {
	t.Parallel()
	const project = "p_shop"
	edits := func(m *machine, says string) {
		m.write(func(tx *db.Tx) error {
			for _, v := range []struct {
				kind  entry.Kind
				key   string
				value any
			}{
				{entry.KindSetting, "servers/zen", entry.Setting{Value: entry.Text(`{"url":"https://` + says + `:1","fingerprint":"sha256:abcd"}`), Stamp: hlc.At(startedAt)}},
				{entry.KindLimit, "/anthropic", entry.Limit{Provider: "anthropic", Entries: entry.Text(`["` + says + `"]`), Stamp: hlc.At(startedAt)}},
				{entry.KindProject, project, entry.Project{OriginURL: "https://example.com/a/shop", Label: says, FirstSeen: "2026-12-01T08:00:00.000Z"}},
			} {
				if _, err := changes.Append(tx, m.now, v.kind, v.key, v.value, nil); err != nil {
					return err
				}
			}
			return nil
		})
		// The entries were made without their rows.
		dbtest.RawOpen(m.t, db.SharedPath(m.dir))
	}
	low, high := newMachine(t, "laptop"), newMachine(t, "zen")
	edits(low, "low")
	edits(high, "high")
	for _, order := range [][]*machine{{low, high}, {high, low}} {
		m := newMachine(t, "tower")
		for _, from := range order {
			m.knows(from)
			for _, e := range from.entries(from.own().List, 0) {
				if out := m.receive(from, e); out.State != Applied {
					t.Fatalf("%s %s = %+v", e.Kind, e.Key, out)
				}
			}
		}
		rows := strings.Join(dbtest.SharedRows(t, m.db), "\n")
		for _, want := range []string{"https://high:1", "[high]", "label=high"} {
			if !strings.Contains(rows, want) {
				t.Errorf("%s first: no %s in\n%s", order[0].name, want, rows)
			}
		}
	}
}
