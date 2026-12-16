package db

import (
	"errors"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"
)

// liveBinding reads owner's live binding of this name and fails the test without one.
func liveBinding(t *testing.T, d *DB, owner, name string) Binding {
	t.Helper()
	b, ok, err := d.LiveBinding(owner, name)
	if err != nil || !ok {
		t.Fatalf("LiveBinding(%q, %q) = %v, %v, want the row", owner, name, ok, err)
	}
	return b
}

func liveNames(t *testing.T, d *DB, owner string) []string {
	t.Helper()
	list, err := d.LiveBindings(owner)
	if err != nil {
		t.Fatalf("LiveBindings: %v", err)
	}
	return bindingNames(list)
}

// TestABindingReadsBackWhole pins every column of a row, over a first write and over
// one that changes it. What says which binding it is and when it was made stays.
func TestABindingReadsBackWhole(t *testing.T) {
	d := openTestDB(t)
	now := time.Now().UTC().Truncate(time.Millisecond)
	b := newTestBinding("beta", now)
	b.UpdatedAt = now
	b.Project, b.ProjectURL = seeProject(t, d, repoURL, repoDir), repoURL
	b.Feature, b.Ticket, b.MasterMindID, b.Server = "f", "#1", "mm1", "zen"
	b.LocalDoc, b.LinkMachine, b.LinkID = `{"pid":1}`, "01SERVER", "01SRVBINDING"
	saveBinding(t, d, b)
	b.Machine = d.Machine()
	if got := liveBinding(t, d, "", "beta"); !reflect.DeepEqual(got, b) {
		t.Errorf("binding = %+v\nwant %+v", got, b)
	}

	next := b
	next.CreatedAt, next.Owner, next.Name = now.Add(24*time.Hour), "someone", "other"
	next.State, next.Round, next.UpdatedAt = "done", 4, now.Add(time.Hour)
	next.Feature, next.Ticket, next.Server, next.LinkMachine, next.LinkID = "", "", "", "", ""
	next.Doc, next.CWD = `{"name":"beta","x":1}`, "/elsewhere"
	next.Project, next.ProjectURL = "", ""
	saveBinding(t, d, next)

	next.CreatedAt, next.Owner, next.Name = b.CreatedAt, b.Owner, b.Name
	next.Project, next.ProjectURL = b.Project, b.ProjectURL
	next.FinishedAt = &next.UpdatedAt
	if got := liveBinding(t, d, "", "beta"); !reflect.DeepEqual(got, next) {
		t.Errorf("after the change: binding = %+v\nwant %+v", got, next)
	}

	done := next.UpdatedAt
	next.UpdatedAt = now.Add(2 * time.Hour)
	saveBinding(t, d, next)
	if got := liveBinding(t, d, "", "beta"); got.FinishedAt == nil || !got.FinishedAt.Equal(done) {
		t.Errorf("finished_at = %v, want the time it became done %v", got.FinishedAt, done)
	}
	next.State = "active"
	saveBinding(t, d, next)
	if got := liveBinding(t, d, "", "beta"); got.FinishedAt != nil {
		t.Errorf("finished_at = %v on an active binding, want none", got.FinishedAt)
	}
}

func TestABindingNeedsItsFacts(t *testing.T) {
	d := openTestDB(t)
	for what, change := range map[string]func(*Binding){
		"an id":      func(b *Binding) { b.ID = "" },
		"a name":     func(b *Binding) { b.Name = "" },
		"a creation": func(b *Binding) { b.CreatedAt = time.Time{} },
	} {
		b := newTestBinding("x", repoSeenAt)
		change(&b)
		if err := d.Tx(func(tx *Tx) error { return tx.BindingSave(BindingWrite{Binding: b}) }); !errors.Is(err, ErrInvalid) {
			t.Errorf("a binding without %s: %v, want ErrInvalid", what, err)
		}
	}
}

// TestTwoOwnersMayUseOneName pins that one name may be live under two owners, and
// neither's reads see the other's binding.
func TestTwoOwnersMayUseOneName(t *testing.T) {
	d := openTestDB(t)
	owners := []string{"abcdef0123456789", "0011223344556677"}
	ids := map[string]string{}
	for i, owner := range owners {
		b := newTestBinding("api", repoSeenAt)
		b.Owner, b.Round = owner, i+1
		ids[owner] = saveBinding(t, d, b)
	}
	for i, owner := range owners {
		if got := liveBinding(t, d, owner, "api"); got.ID != ids[owner] || got.Owner != owner || got.Round != i+1 {
			t.Errorf("owner %s reads %+v, want %s", owner, got, ids[owner])
		}
		if got := liveNames(t, d, owner); !slices.Equal(got, []string{"api"}) {
			t.Errorf("owner %s lists %v, want its own api", owner, got)
		}
	}
	if got := liveNames(t, d, ""); len(got) != 0 {
		t.Errorf("this machine lists %v, want none", got)
	}
}

// TestLiveBindingsNarrowed pins the two lists that filter in the query, against the
// documents they filter on: only live bindings that carry the key come back, by name.
func TestLiveBindingsNarrowed(t *testing.T) {
	d := openTestDB(t)
	add := func(name, doc, local string, removed bool) {
		b := newTestBinding(name, repoSeenAt)
		b.Doc, b.LocalDoc = doc, local
		if removed {
			b.RemovedAt = &repoSeenAt
		}
		saveBinding(t, d, b)
	}
	const mine, check = `{"planner_id":"mm1"}`, `{"check_run":{"id":"c1"}}`
	add("settled", `{}`, `{"check_run":{"id":"c0","result":"pass"}}`, false)
	add("plain", `{}`, `{}`, false)
	add("running", mine, check, false)
	add("mine", mine, `{}`, false)
	add("theirs", `{"planner_id":"mm2"}`, `{}`, false)
	add("gone", mine, check, true)

	got, err := d.LiveBindingsWithCheckRun("")
	if err != nil || !slices.Equal(bindingNames(got), []string{"running", "settled"}) {
		t.Errorf("LiveBindingsWithCheckRun = %v, %v, want [running settled]", bindingNames(got), err)
	}
	got, err = d.LiveBindingsOf("", "mm1")
	if err != nil || !slices.Equal(bindingNames(got), []string{"mine", "running"}) {
		t.Errorf("LiveBindingsOf = %v, %v, want [mine running]", bindingNames(got), err)
	}
}

// TestANameIsFreeAfterRemoval pins two bindings that had one name: the first keeps its
// rounds, its log and its files, and nothing of either is ever the other's.
func TestANameIsFreeAfterRemoval(t *testing.T) {
	d := openTestDB(t)
	at := repoSeenAt
	add := func(round int) string {
		b := newTestBinding("alpha", repoSeenAt)
		b.Round = round
		saveBinding(t, d, b)
		e := testEvent(1)
		e.Round = round
		inTx(t, d, func(tx *Tx) error {
			return tx.BindingSave(BindingWrite{
				Binding: Binding{ID: b.ID}, Rounds: []Round{newTestRound(b.ID, round, OutcomeReported)},
				Events: []Event{e}, Files: []RoundFile{{Name: "00" + string(rune('0'+round)) + "-report.md", Round: round, Hash: aHash("a"), MTime: at}},
			})
		})
		return b.ID
	}
	first := add(1)
	if err := d.Tx(func(tx *Tx) error {
		return tx.BindingSave(BindingWrite{Binding: newTestBinding("alpha", repoSeenAt)})
	}); err == nil {
		t.Error("a second live binding took the name")
	}
	inTx(t, d, func(tx *Tx) error { return tx.BindingRemove(first, at) })
	if _, ok, err := d.LiveBinding("", "alpha"); err != nil || ok {
		t.Errorf("LiveBinding after the removal = %v, %v, want none", ok, err)
	}
	second := add(2)

	for id, round := range map[string]int{first: 1, second: 2} {
		rounds, rerr := d.Rounds(id)
		events, eerr := d.Events(id, 0)
		files, ferr := d.RoundFileList(id)
		if err := errors.Join(rerr, eerr, ferr); err != nil || len(rounds) != 1 || len(events) != 1 || len(files) != 1 {
			t.Fatalf("binding of round %d has %d rounds, %d events, %d files (%v), want its own one of each",
				round, len(rounds), len(events), len(files), err)
		}
		if rounds[0].Number != round || events[0].Round != round || files[0].Round != round {
			t.Errorf("binding of round %d has round %d, event of %d, file of %d", round, rounds[0].Number, events[0].Round, files[0].Round)
		}
	}
	if got, ok, err := d.RemovedBinding("", "alpha"); err != nil || !ok || got.ID != first || !got.RemovedAt.Equal(at) {
		t.Errorf("RemovedBinding = %+v, %v, %v, want the first at %v", got, ok, err, at)
	}
	inTx(t, d, func(tx *Tx) error {
		return errors.Join(tx.BindingRemove(first, at.Add(time.Hour)), tx.BindingRemove("missing", at))
	})
	if got, _, err := d.RemovedBinding("", "alpha"); err != nil || !got.RemovedAt.Equal(at) {
		t.Errorf("a second removal moved the time to %v (%v)", got.RemovedAt, err)
	}
	// The second left at the same time, so the later one made is the newer.
	inTx(t, d, func(tx *Tx) error { return tx.BindingRemove(second, at) })
	if got, _, err := d.RemovedBinding("", "alpha"); err != nil || got.ID != second {
		t.Errorf("RemovedBinding = %s (%v), want the second %s", got.ID, err, second)
	}
}

// TestArchivedIsMoreThanRemoved pins the difference a person sees: a binding that was
// only unbound is in no count and no list of archived ones.
func TestArchivedIsMoreThanRemoved(t *testing.T) {
	d := openTestDB(t)
	for name, doc := range map[string]string{"live": `{}`, "unbound": `{}`, "archived": `{"archived":true}`} {
		b := newTestBinding(name, repoSeenAt)
		b.Doc = doc
		if name != "live" {
			b.RemovedAt = &repoSeenAt
		}
		saveBinding(t, d, b)
		if has, err := d.HasArchived("", name); err != nil || has != (name == "archived") {
			t.Errorf("HasArchived(%s) = %v, %v", name, has, err)
		}
	}
	if has, err := d.HasArchived("someone", "archived"); err != nil || has {
		t.Errorf("HasArchived for another owner = %v, %v, want false", has, err)
	}
	if live, archived, err := d.BindingCounts(); err != nil || live != 1 || archived != 1 {
		t.Errorf("BindingCounts = %d, %d, %v, want 1, 1", live, archived, err)
	}
}

// TestPurgeTakesOnlyWhatTheOwnerHas pins the one deletion: a removed binding that a
// server held, after its owner confirmed every closed round. It takes all its rows and
// nobody else's; anything else is refused.
func TestPurgeTakesOnlyWhatTheOwnerHas(t *testing.T) {
	d := openTestDB(t)
	add := func(name, owner string, removed bool, closed, confirmed int) string {
		b := newTestBinding(name, repoSeenAt)
		b.Owner, b.ServedClosed, b.ServedConfirmed = owner, closed, confirmed
		if removed {
			b.RemovedAt = &repoSeenAt
		}
		saveBinding(t, d, b)
		saveRounds(t, d, newTestRound(b.ID, 1, OutcomeReported))
		saveEvents(t, d, b.ID, testEvent(1))
		putRow(t, d, b.ID, RoundFile{Name: "001-report.md", Round: 1, Hash: aHash("a"), MTime: repoSeenAt})
		return b.ID
	}
	ids := map[string]string{
		"its own":     add("own", "", true, 1, 1),
		"live":        add("live", "c1", false, 1, 1),
		"unconfirmed": add("unconfirmed", "c1", true, 2, 1),
		"held":        add("held", "c1", true, 2, 2),
	}
	purge := func(id string) error { return d.Tx(func(tx *Tx) error { return tx.BindingPurge(id) }) }
	for what, id := range ids {
		if err := purge(id); (err == nil) != (what == "held") || (err != nil && !errors.Is(err, ErrNotPurgeable)) {
			t.Errorf("purge of a binding that is %s: %v", what, err)
		}
		want := "1 1 1 1"
		if what == "held" {
			want = "0 0 0 0"
		}
		got := queryStrings(t, d, `SELECT (SELECT COUNT(*) FROM binding WHERE id = ?1) || ' ' || (SELECT COUNT(*) FROM round WHERE binding_id = ?1)
			|| ' ' || (SELECT COUNT(*) FROM event WHERE binding_id = ?1) || ' ' || (SELECT COUNT(*) FROM round_file WHERE binding_id = ?1)`, id)
		if got[0] != want {
			t.Errorf("rows of a binding that is %s = %s, want %s", what, got[0], want)
		}
	}
	if left := queryStrings(t, d, `SELECT COUNT(*) FROM served_round WHERE binding_id = ?`, ids["held"]); left[0] != "0" {
		t.Errorf("%s served rounds of the purged binding are left", left[0])
	}
	if err := purge("missing"); !errors.Is(err, ErrNotPurgeable) {
		t.Errorf("purge of no binding = %v, want a refusal", err)
	}
}

// TestServedRoundsAreRows pins the two numbers a server's binding carries: each closed
// round has a row for the client to take, a confirmation covers every round up to it,
// and neither number is lost when a later save has none.
func TestServedRoundsAreRows(t *testing.T) {
	d := openTestDB(t)
	b := newTestBinding("api", repoSeenAt)
	b.Owner = "c1"
	for _, served := range [][2]int{{0, 0}, {1, 0}, {2, 1}, {3, 1}, {0, 0}} {
		b.ServedClosed, b.ServedConfirmed = served[0], served[1]
		saveBinding(t, d, b)
	}
	if got := liveBinding(t, d, "c1", "api"); got.ServedClosed != 3 || got.ServedConfirmed != 1 {
		t.Errorf("closed %d, confirmed %d, want 3 and 1", got.ServedClosed, got.ServedConfirmed)
	}
	b.ServedClosed, b.ServedConfirmed = 3, 3
	saveBinding(t, d, b)
	got := queryStrings(t, d, `SELECT number || ' ' || needs || ' ' || (confirmed_at IS NOT NULL) || ' ' || COALESCE(confirmed_by, '') FROM served_round ORDER BY number`)
	if !slices.Equal(got, []string{"1 1 1 c1", "2 1 1 c1", "3 1 1 c1"}) {
		t.Errorf("served rounds = %q, want all three confirmed by the owner", got)
	}
}

// TestBindingRevisionCountsOpenAdmits pins the admitted-unconfirmed extent: only a
// mastermind-bound entry that a push route took and that nobody confirmed counts.
func TestBindingRevisionCountsOpenAdmits(t *testing.T) {
	d := openTestDB(t)
	id := saveBinding(t, d, newTestBinding("alpha", repoSeenAt))
	add := func(seq int, direction string, confirmed, admitted bool) {
		ev := testEvent(seq)
		ev.Direction, ev.Confirmed = direction, confirmed
		if admitted {
			ev.AdmittedAt = &repoSeenAt
		}
		saveEvents(t, d, id, ev)
	}
	add(1, "to_planner", false, true)  // the open admit: the one count
	add(2, "to_planner", false, false) // pending but never pushed: no admit
	add(3, "to_planner", true, true)   // admitted and confirmed: settled
	add(4, "to_runner", false, true)   // the stamp on a builder-bound entry is not the mastermind's queue
	putRow(t, d, id, RoundFile{Name: "001-report.md", Round: 1, Hash: aHash("a"), MTime: repoSeenAt})

	got, ok, err := d.BindingRevision("", "alpha")
	want := BindingRevision{Doc: `{"name":"alpha"}`, LocalDoc: "{}", EventCount: 4, EventMaxSeq: 4, FileCount: 1, FileMaxName: "001-report.md", AdmitsOpen: 1}
	if err != nil || !ok || got != want {
		t.Errorf("BindingRevision = %+v, %v, %v, want %+v", got, ok, err, want)
	}
	if _, ok, err := d.BindingRevision("", "missing"); err != nil || ok {
		t.Errorf("BindingRevision of no binding = %v, %v, want none", ok, err)
	}
}

// TestDeliveryIsNotPartOfAnEntry pins that a confirm and an admit change the columns
// that say so and nothing else: an entry is written once.
func TestDeliveryIsNotPartOfAnEntry(t *testing.T) {
	d := openTestDB(t)
	id := saveBinding(t, d, newTestBinding("alpha", repoSeenAt))
	saveEvents(t, d, id, testEvent(1), testEvent(2))
	if err := d.Tx(func(tx *Tx) error {
		return tx.BindingSave(BindingWrite{Binding: Binding{ID: id}, Events: []Event{testEvent(1)}})
	}); err == nil {
		t.Error("a second entry 1 was taken")
	}
	want, err := d.Events(id, 0)
	if err != nil || len(want) != 2 {
		t.Fatalf("Events = %d, %v", len(want), err)
	}
	if after, err := d.EventsAfter(id, 1); err != nil || !slices.Equal(eventSeqs(after), []int{2}) {
		t.Errorf("EventsAfter(1) = %v, %v, want the second", eventSeqs(after), err)
	}
	check := func(what string) {
		t.Helper()
		if got, err := d.Events(id, 0); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("after %s: events = %+v, %v\nwant %+v", what, got, err, want)
		}
	}

	at := time.Now().UTC().Truncate(time.Millisecond)
	inTx(t, d, func(tx *Tx) error { return tx.EventAdmit(id, 2, &at) })
	want[1].AdmittedAt = &at
	check("an admit")
	inTx(t, d, func(tx *Tx) error { return tx.EventAdmit(id, 2, nil) })
	want[1].AdmittedAt = nil
	check("a cleared admit")
	inTx(t, d, func(tx *Tx) error {
		return errors.Join(tx.EventConfirm(id, 2, at, "channel"), tx.EventConfirm(id, 1, at, ""))
	})
	for i, route := range []string{"", "channel"} {
		want[i].Confirmed, want[i].DeliveredAt, want[i].Route = true, &at, route
	}
	check("two confirms")
}

// TestAnotherMachinesBindingIsOnlyRead pins that no statement of this handle changes a
// row another machine writes: each machine has its own live binding of a name, finds the
// other's by the machine's name or id, and is refused a save, a removal, a purge and a
// label over it.
func TestAnotherMachinesBindingIsOnlyRead(t *testing.T) {
	a, b := openTwoMachines(t, filepath.Join(t.TempDir(), "stores"))
	inTx(t, b, func(tx *Tx) error { return tx.InstallationTouch(b.Machine(), "laptop", repoSeenAt) })
	own, theirs := newTestBinding("api", repoSeenAt), newTestBinding("api", repoSeenAt)
	saveBinding(t, a, own)
	if _, ok, err := b.LiveBinding("", "api"); err != nil || ok {
		t.Fatalf("b reads a's binding as its own: %v, %v", ok, err)
	}
	saveBinding(t, b, theirs)
	for d, id := range map[*DB]string{a: own.ID, b: theirs.ID} {
		if got := liveBinding(t, d, "", "api"); got.ID != id {
			t.Errorf("machine %s reads %s, want its own %s", d.Machine(), got.ID, id)
		}
		if got := liveNames(t, d, ""); len(got) != 1 {
			t.Errorf("machine %s lists %v, want its own alone", d.Machine(), got)
		}
	}

	for _, label := range []string{"laptop", b.Machine()} {
		if got, ok, err := a.OtherMachinesBinding(label, "api"); err != nil || !ok || got.ID != theirs.ID {
			t.Errorf("OtherMachinesBinding(%s) = %+v, %v, %v, want %s", label, got, ok, err, theirs.ID)
		}
	}
	for _, label := range []string{a.Machine(), "nobody"} {
		if _, ok, err := a.OtherMachinesBinding(label, "api"); err != nil || ok {
			t.Errorf("OtherMachinesBinding(%s) = %v, %v, want none", label, ok, err)
		}
	}

	want, _, err := a.BindingByID(theirs.ID)
	if err != nil {
		t.Fatalf("BindingByID: %v", err)
	}
	changed := theirs
	changed.Round = 9
	if err := a.Tx(func(tx *Tx) error { return tx.BindingSave(BindingWrite{Binding: changed}) }); !errors.Is(err, ErrInvalid) {
		t.Errorf("a save over it = %v, want ErrInvalid", err)
	}
	inTx(t, a, func(tx *Tx) error { return tx.BindingRemove(theirs.ID, repoSeenAt) })
	if err := a.Tx(func(tx *Tx) error { return tx.BindingPurge(theirs.ID) }); !errors.Is(err, ErrNotPurgeable) {
		t.Errorf("a purge of it = %v, want a refusal", err)
	}
	if err := a.Tx(func(tx *Tx) error { return tx.BindingRelabel(theirs.ID, nil, nil, ptr("x"), nil) }); err == nil {
		t.Error("a label over it was taken")
	}
	if got, _, err := a.BindingByID(theirs.ID); err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("another machine's row = %+v, %v\nwant %+v", got, err, want)
	}
}

// TestASaveIsWholeOrNothing fails each part of one save in turn and pins that nothing of
// it is stored: not the binding's row, nor what was written before the failure.
func TestASaveIsWholeOrNothing(t *testing.T) {
	d := openTestDB(t)
	b := newTestBinding("alpha", repoSeenAt)
	saveBinding(t, d, b)
	before := dumpDB(t, d)
	for _, table := range []string{"binding", "event", "round_file", "round", "session"} {
		op := "INSERT"
		if table == "binding" {
			op = "UPDATE"
		}
		execRaw(t, d, `CREATE TRIGGER broken AFTER `+op+` ON `+table+` BEGIN SELECT RAISE(ABORT, 'broken'); END`)
		next := b
		next.Round, next.ServedClosed = 2, 1
		err := d.Tx(func(tx *Tx) error {
			return tx.BindingSave(BindingWrite{
				Binding: next, Session: &Session{HarnessKind: "claude", SessionID: "s"}, Events: []Event{testEvent(1)},
				Rounds: []Round{newTestRound(b.ID, 1, OutcomeOpen)},
				Files:  []RoundFile{{Name: "001-report.md", Round: 1, Hash: aHash("a"), MTime: repoSeenAt}},
			})
		})
		execRaw(t, d, `DROP TRIGGER broken`)
		if err == nil {
			t.Errorf("a save that failed on %s said nothing", table)
		}
		if after := dumpDB(t, d); after != before {
			t.Errorf("a save that failed on %s left\n%s\nwant\n%s", table, after, before)
		}
	}
}
