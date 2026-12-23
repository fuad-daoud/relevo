package db_test

import (
	"cmp"
	"encoding/json"
	"errors"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/db/dbtest"
	"github.com/fuad-daoud/relevo/internal/entry"
)

const otherMachine = "01OTHER"

// otherStore is a second machine's store, whose list becomes the arrivals of a test.
func otherStore(t *testing.T) *db.DB {
	t.Helper()
	d, err := db.Open(filepath.Join(t.TempDir(), "other"), db.Options{Machine: otherMachine, Label: "desk"})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d
}

// take does to d what one entry of a machine says, without any check of whose it is.
func take(d *db.DB, machine, publicKey string, e entry.Entry) error {
	return d.Tx(func(tx *db.Tx) error {
		tx.Arriving()
		if _, ok, err := tx.ListOf(e.List); err != nil {
			return err
		} else if !ok {
			if err := tx.ListPut(e.List, machine, publicKey); err != nil {
				return err
			}
		}
		if err := tx.EntryPut(e, true); err != nil {
			return err
		}
		return takeValue(tx, machine, publicKey, e)
	})
}

func value[T any](e entry.Entry) (v T) {
	if err := json.Unmarshal(e.Value, &v); err != nil {
		panic(err)
	}
	return v
}

func takeValue(tx *db.Tx, machine, publicKey string, e entry.Entry) error {
	switch e.Kind {
	case entry.KindMachine:
		return tx.MachineArrive(machine, publicKey, e, value[entry.Machine](e))
	case entry.KindProject:
		return tx.ProjectArrive(machine, e, value[entry.Project](e))
	case entry.KindLimit:
		return tx.LimitArrive(machine, e, value[entry.Limit](e))
	case entry.KindBinding:
		return tx.BindingArrive(machine, e, value[entry.Binding](e))
	case entry.KindChain:
		return tx.ChainArrive(machine, e, value[entry.Chain](e))
	case entry.KindSetting:
		v := value[entry.Setting](e)
		return tx.SettingPut(db.Setting{Key: e.Key, Value: json.RawMessage(v.Value), Stamp: v.Stamp, Machine: machine, Removed: v.Removed})
	}
	v := value[entry.Round](e)
	id, number, _ := strings.Cut(e.Key, "/")
	n, err := strconv.Atoi(number)
	if err != nil {
		return err
	}
	if err := tx.RoundArrive(machine, id, n, v.Row); err != nil || (v.Phase != entry.PhaseFinished && v.Phase != entry.PhaseLater) {
		return err
	}
	var r db.ArrivedLog
	for _, ev := range v.Events {
		said := struct{ Kind, Direction string }{}
		if err := json.Unmarshal([]byte(ev.Entry), &said); err != nil {
			return err
		}
		r.Events = append(r.Events, db.Event{Seq: ev.Seq, TS: listedAt, Round: n, Kind: said.Kind, Direction: said.Direction, Entry: string(ev.Entry)})
	}
	for _, f := range v.Files {
		at, err := time.Parse(time.RFC3339Nano, f.MTime)
		if err != nil {
			return err
		}
		r.Files = append(r.Files, db.RoundFile{Name: f.Name, Round: n, Hash: f.Hash, Bytes: f.Bytes, MTime: at})
	}
	return tx.LogArrive(machine, id, n, r)
}

// handOver gives d everything that another store tells of and d does not have.
func handOver(t *testing.T, from, d *db.DB) {
	t.Helper()
	heads, err := from.ListHeads()
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range heads {
		has, _, err := d.ListOf(h.List)
		if err != nil {
			t.Fatal(err)
		}
		list, err := from.ListRead(h.List, has.Number, 1<<30, 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range list {
			if err := take(d, h.Machine, h.PublicKey, e); err != nil {
				t.Fatalf("take %s %s: %v", e.Kind, e.Key, err)
			}
		}
	}
}

// TestArrivedRowsAreTheRowsTheyCameFrom sends one of everything to a second store, first in
// the middle of its life and then at its end, and compares every column that travels.
func TestArrivedRowsAreTheRowsTheyCameFrom(t *testing.T) {
	t.Parallel()
	from, d := otherStore(t), openMachine(t, filepath.Join(t.TempDir(), "stores"))
	cost, model, halt := 0.25, "sonnet", "no candidate is left"
	round := func(n int) db.Round {
		return db.Round{Number: n, StartedAt: listedAt, Outcome: "open", Model: &model, CostUSD: &cost, NeedsOwner: &halt}
	}
	sent := func(n int) db.Event {
		e := prompted(n)
		e.Entry = `{"kind":"prompt","direction":"to_builder"}`
		return e
	}
	write(t, from, func(tx *db.Tx) error {
		p, err := tx.ProjectSeen(firstURL, "/one", listedAt)
		if err != nil {
			return err
		}
		if err := tx.SettingPut(db.Setting{Key: "policy", Value: []byte(`{"a":1}`), Stamp: 7, Machine: otherMachine}); err != nil {
			return err
		}
		if _, err := tx.LimitPut(db.Limit{Subject: "anthropic@work", Value: []byte(`[{"kind":"x"}]`), Stamp: 8, UpdatedAt: listedAt}); err != nil {
			return err
		}
		return savedBinding("b1", func(w *db.BindingWrite) {
			w.Binding.Project, w.Binding.ProjectURL, w.Binding.Feature = p.ID, firstURL, "shop"
			w.Binding.Round, w.Rounds, w.Events = 2, []db.Round{round(1), round(2)}, []db.Event{sent(1), sent(2)}
			w.Files = []db.RoundFile{{Name: "001-report.md", Round: 1, Hash: strings.Repeat("a", 64), Bytes: 3, MTime: listedAt}}
		})(tx)
	})
	write(t, from, func(tx *db.Tx) error { return tx.ChainPut(someChain("c1")) })
	handOver(t, from, d)
	if wrong := dbtest.Miscopied(t, d); len(wrong) > 0 {
		t.Fatalf("in the middle:\n%s", strings.Join(wrong, "\n"))
	}
	write(t, from, func(tx *db.Tx) error {
		return errors.Join(
			savedBinding("b1", func(w *db.BindingWrite) {
				w.Binding.State, w.Binding.Round, w.Binding.LinkMachine, w.Binding.LinkID = "done", 2, "01SERVER", "b9"
				w.Events = []db.Event{{Seq: 30, TS: listedAt, Round: 2, Direction: "to_planner", Kind: "report", Entry: `{"kind":"report","direction":"to_planner"}`}}
			})(tx),
			tx.ChainMembersPut("c1", []db.ChainMemberRow{{ChainID: "c1", Binding: "b1", Actor: "builder", Seq: 1}}),
			tx.ChainEventAppend("c1", db.ChainEventRow{TS: listedAt, Event: `{"x":1}`, Reason: "<&>"}),
			tx.ChainCheckPut(db.ChainCheckRow{ChainID: "c1", Run: 1, Result: "green", Command: "a && b", CreatedAt: listedAt}),
			tx.ChainCheckPut(db.ChainCheckRow{ChainID: "c1", Run: 2, Result: "red", CreatedAt: listedAt}))
	})
	write(t, from, func(tx *db.Tx) error {
		c := someChain("c1")
		c.Status = "done"
		_, err := tx.LimitPut(db.Limit{Subject: "anthropic@work", Stamp: 9, UpdatedAt: listedAt})
		return errors.Join(err, tx.ChainPut(c), tx.BindingRemove("b1", listedAt))
	})
	handOver(t, from, d)
	a, b := dbtest.SharedRows(t, from), dbtest.SharedRows(t, d)
	b = slices.DeleteFunc(b, func(line string) bool { return strings.Contains(line, "machine id="+thisMachine) })
	if !slices.Equal(a, b) {
		t.Errorf("sent\n  %s\narrived\n  %s", strings.Join(a, "\n  "), strings.Join(b, "\n  "))
	}
	if tells := told(t, d); len(tells) > 0 {
		t.Errorf("what arrived is told again: %v", tells)
	}
	if events, err := d.Events("b1", 0); err != nil || len(events) != 3 || slices.ContainsFunc(events, func(e db.Event) bool { return !e.Confirmed }) {
		t.Errorf("events that arrived = %+v, %v, want three that wait for nobody", events, err)
	}
}

// peerOf gives d the rows of another machine through entries written by hand.
type peerOf struct {
	d    *db.DB
	list string
	// machine is empty for otherMachine.
	machine string
	n       int64
}

func (p *peerOf) next(kind entry.Kind, key, value string) entry.Entry {
	p.n++
	return entry.Entry{List: p.list, Number: p.n, At: listedAt, Kind: kind, Key: key, Value: json.RawMessage(value), Signature: []byte("signature")}
}

func (p *peerOf) take(kind entry.Kind, key, value string) error {
	e := p.next(kind, key, value)
	if err := take(p.d, cmp.Or(p.machine, otherMachine), "key "+p.list, e); err != nil {
		p.n--
		return err
	}
	return nil
}

func aBinding(name, more string) string {
	return `{"name":"` + name + `","state":"active","round":1,"created_at":"2026-12-01T08:00:00.000Z","doc":{}` + more + `}`
}

func aChain(name, more string) string {
	return `{"name":"` + name + `","status":"running","created_at":"2026-12-01T08:00:00.000Z","updated_at":"2026-12-01T08:00:00.000Z"` + more + `}`
}

// TestWhatNoRowCanHoldIsInvalid pins the refusals. Each has to be ErrInvalid, which is what
// tells a bad value from a store that failed, and has to leave nothing.
func TestWhatNoRowCanHoldIsInvalid(t *testing.T) {
	t.Parallel()
	d := openMachine(t, filepath.Join(t.TempDir(), "stores"))
	write(t, d, savedBinding("mine", nil))
	write(t, d, func(tx *db.Tx) error { return tx.ChainPut(someChain("mine")) })
	write(t, d, savedBinding("client", func(w *db.BindingWrite) { w.Binding.Owner = "client" }))
	p := &peerOf{d: d, list: "01L"}
	for _, e := range [][2]string{{"b", aBinding("b", "")}} {
		if err := p.take(entry.KindBinding, e[0], e[1]); err != nil {
			t.Fatal(err)
		}
	}
	before := dbtest.SharedRows(t, d)
	const project = `"first_seen":"2026-12-01T08:00:00.000Z"`
	for name, c := range map[string]struct {
		kind       entry.Kind
		key, value string
	}{
		"a binding of this machine":        {entry.KindBinding, "mine", aBinding("x", "")},
		"a binding of a client":            {entry.KindBinding, "client", aBinding("x", "")},
		"a binding without an id":          {entry.KindBinding, "", aBinding("x", "")},
		"a document that is no object":     {entry.KindBinding, "n", strings.Replace(aBinding("x", ""), "{}", "7", 1)},
		"a time that is none":              {entry.KindBinding, "n", aBinding("x", `,"finished_at":"soon"`)},
		"a round of this machine":          {entry.KindRound, "mine/1", `{"phase":"started","row":{"started_at":"2026-12-01T08:00:00.000Z","outcome":"open"}}`},
		"a round of no binding":            {entry.KindRound, "gone/1", `{"phase":"started","row":{"started_at":"2026-12-01T08:00:00.000Z","outcome":"open"}}`},
		"a round that is no object":        {entry.KindRound, "b/1", `{"phase":"started","row":7}`},
		"a round with a list in a column":  {entry.KindRound, "b/1", `{"phase":"started","row":{"outcome":["x"]}}`},
		"a round with a number too big":    {entry.KindRound, "b/1", `{"phase":"started","row":{"cost_usd":1e999}}`},
		"a round without its times":        {entry.KindRound, "b/1", `{"phase":"started","row":{"outcome":"open"}}`},
		"a round with another outcome":     {entry.KindRound, "b/1", `{"phase":"started","row":{"started_at":"2026-12-01T08:00:00.000Z","outcome":"lovely"}}`},
		"an event twice":                   {entry.KindRound, "b/1", `{"phase":"finished","row":{"started_at":"2026-12-01T08:00:00.000Z","outcome":"open"},"events":[{"seq":1,"entry":{}},{"seq":1,"entry":{}}]}`},
		"a chain of this machine":          {entry.KindChain, "mine", aChain("x", "")},
		"a chain with a time that is none": {entry.KindChain, "n", strings.Replace(aChain("x", ""), "2026", "soon", 1)},
		"a project seen at no time":        {entry.KindProject, "p", `{"stamp":"1","first_seen":"soon"}`},
		"an answer nobody can give":        {entry.KindProject, "p", `{"stamp":"1","consent":"perhaps",` + project + `}`},
		"a project with a stamp too big":   {entry.KindProject, "p", `{"stamp":"18446744073709551615",` + project + `}`},
		"a limit on nothing":               {entry.KindLimit, "anthropic", `{"stamp":"1","entries":[1]}`},
		"a limit neither there nor gone":   {entry.KindLimit, "/anthropic", `{"stamp":"1"}`},
		"a limit that is no JSON":          {entry.KindLimit, "/anthropic", `{"stamp":"1","entries":"{"}`},
		"a limit with no stamp":            {entry.KindLimit, "/anthropic", `{"stamp":"0","entries":[1]}`},
		"a machine that says nothing":      {entry.KindMachine, "01X", `{}`},
		"itself with another key":          {entry.KindMachine, otherMachine, `{"name":"desk","public_key":"other","state":"present"}`},
	} {
		if err := p.take(c.kind, c.key, c.value); !errors.Is(err, db.ErrInvalid) {
			t.Errorf("%s: %v, want ErrInvalid", name, err)
		}
	}
	if after := dbtest.SharedRows(t, d); !slices.Equal(before, after) {
		t.Errorf("the rows are\n  %s\nand were\n  %s", strings.Join(after, "\n  "), strings.Join(before, "\n  "))
	}
}

func liveNames(t *testing.T, d *db.DB, table string) []string {
	t.Helper()
	raw, err := db.OpenRaw(db.SharedPath(d.Dir()))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = raw.Close() }() // it was only read
	var ids *string
	if err := raw.QueryRow(`SELECT group_concat(id) FROM (SELECT id FROM ` + table + ` WHERE machine = '` + otherMachine + `' AND removed_at IS NULL ORDER BY id)`).Scan(&ids); err != nil {
		t.Fatal(err)
	}
	if ids == nil {
		return nil
	}
	return strings.Split(*ids, ",")
}

// TestANameIsHeldByTheRowItsMachineSpokeOfLast has a machine give a name to another binding or
// chain, while some of its entries wait here for a version that can read them. Whichever those
// are, and once all of them are done, the later row alone is live.
func TestANameIsHeldByTheRowItsMachineSpokeOfLast(t *testing.T) {
	t.Parallel()
	for kind, body := range map[entry.Kind]func(name, more string) string{entry.KindBinding: aBinding, entry.KindChain: aChain} {
		for name, waits := range map[string][]int{"none": nil, "the old one's end": {1}, "all of the old one": {0, 1}, "its beginning": {0}} {
			d := openMachine(t, filepath.Join(t.TempDir(), "stores"))
			p := &peerOf{d: d, list: "01A"}
			said := []entry.Entry{
				p.next(kind, "old", body("shop", "")),
				p.next(kind, "old", body("shop", `,"removed":"2026-12-01T09:00:00.000Z"`)),
				p.next(kind, "new", body("shop", "")),
			}
			for i, e := range said {
				if !slices.Contains(waits, i) {
					if err := take(d, otherMachine, "key 01A", e); err != nil {
						t.Fatal(err)
					}
					continue
				}
				write(t, d, func(tx *db.Tx) error {
					if _, ok, err := tx.ListOf("01A"); err != nil || ok {
						return errors.Join(err, tx.EntryPut(e, false))
					}
					return errors.Join(tx.ListPut("01A", otherMachine, "key 01A"), tx.EntryPut(e, false))
				})
			}
			if got := liveNames(t, d, string(kind)); !slices.Equal(got, []string{"new"}) {
				t.Errorf("%s, %s waits: live are %v", kind, name, got)
			}
			for _, i := range waits {
				write(t, d, func(tx *db.Tx) error {
					return errors.Join(takeValue(tx, otherMachine, "key 01A", said[i]), tx.EntryApplied("01A", said[i].Number, true))
				})
				if got := liveNames(t, d, string(kind)); !slices.Equal(got, []string{"new"}) {
					t.Errorf("%s, %s waited, after entry %d: live are %v", kind, name, i+1, got)
				}
			}
		}
	}
}

// TestAnEntryThatWaitsIsNoLaterWord pins that the last word on a binding is the last one that
// could be applied, and that another binding's is none.
func TestAnEntryThatWaitsIsNoLaterWord(t *testing.T) {
	t.Parallel()
	d := openMachine(t, filepath.Join(t.TempDir(), "stores"))
	p := &peerOf{d: d, list: "01L"}
	first := p.next(entry.KindBinding, "b", aBinding("b", ""))
	if err := take(d, otherMachine, "key 01L", first); err != nil {
		t.Fatal(err)
	}
	if err := p.take(entry.KindBinding, "c", aBinding("c", "")); err != nil {
		t.Fatal(err)
	}
	later := p.next(entry.KindBinding, "b", `{"name":"../b"}`)
	for _, applied := range []bool{false, true} {
		write(t, d, func(tx *db.Tx) error {
			if !applied {
				return tx.EntryPut(later, false)
			}
			return tx.EntryApplied(later.List, later.Number, true)
		})
		write(t, d, func(tx *db.Tx) error {
			if since, err := tx.EntriesSince(first); err != nil || (len(since) == 1) != applied {
				t.Errorf("with a later entry that is applied %t: %+v came since, %v", applied, since, err)
			}
			return nil
		})
	}
}

// TestAMachineHasOneList pins that a second one is refused, also to whoever has checked nothing,
// as its entries would be done beside those of the first.
func TestAMachineHasOneList(t *testing.T) {
	t.Parallel()
	d := openMachine(t, filepath.Join(t.TempDir(), "stores"))
	if err := (&peerOf{d: d, list: "01A"}).take(entry.KindBinding, "a", aBinding("a", "")); err != nil {
		t.Fatal(err)
	}
	err := (&peerOf{d: d, list: "01B"}).take(entry.KindBinding, "b", aBinding("b", ""))
	if !errors.Is(err, db.ErrInvalid) || !strings.Contains(err.Error(), "has to become a new machine, with `relevo machine renew` there") {
		t.Errorf("a second list = %v, want ErrInvalid with the way out", err)
	}
	if got := liveNames(t, d, "binding"); !slices.Equal(got, []string{"a"}) {
		t.Errorf("the bindings are %v", got)
	}
}

// TestACopyMadeBeforeGivesWayToTheEntries pins that a binding which an older relevo had
// brought under an id of its own is there once when its machine tells of it.
func TestACopyMadeBeforeGivesWayToTheEntries(t *testing.T) {
	t.Parallel()
	d := openMachine(t, filepath.Join(t.TempDir(), "stores"))
	raw := dbtest.RawOpen(t, db.SharedPath(d.Dir()))
	for id, name := range map[string]string{"copy": "shop", "other": "desk"} {
		if _, err := raw.Exec(`INSERT INTO binding (id, machine, name, state, round, created_at, updated_at, doc, removed_at) VALUES (?, ?, ?, 'done', 1, ?, ?, '{}', ?)`,
			id, otherMachine, name, "2026-12-01T08:00:00.000Z", "2026-12-01T08:00:00.000Z", "2026-12-01T08:00:00.000Z"); err != nil {
			t.Fatal(err)
		}
		if _, err := raw.Exec(`INSERT INTO event (binding_id, seq, round, ts, kind, direction, entry) VALUES (?, 1, 1, '2026-12-01T08:00:00.000Z', 'prompt', 'to_runner', '{}')`, id); err != nil {
			t.Fatal(err)
		}
	}
	p := &peerOf{d: d, list: "01L"}
	if err := p.take(entry.KindBinding, "real", aBinding("shop", "")); err != nil {
		t.Fatal(err)
	}
	var ids, events string
	if err := raw.QueryRow(`SELECT (SELECT group_concat(id) FROM (SELECT id FROM binding ORDER BY id)), (SELECT group_concat(binding_id) FROM event)`).Scan(&ids, &events); err != nil {
		t.Fatal(err)
	}
	if ids != "other,real" || events != "other" {
		t.Errorf("bindings %s with events of %s, want the copy gone with its log", ids, events)
	}
}

// TestTheNewerEditOfAProjectWins pins the order of two answers, and that one remote stays
// one project whichever of its two ids comes first.
func TestTheNewerEditOfAProjectWins(t *testing.T) {
	t.Parallel()
	project := func(stamp, consent, url string) string {
		return `{"origin_url":"` + url + `","label":"x","consent":"` + consent + `","consent_at":"","stamp":"` + stamp + `","first_seen":"2026-12-01T08:00:00.000Z"}`
	}
	d := openMachine(t, filepath.Join(t.TempDir(), "stores"))
	write(t, d, func(tx *db.Tx) error { _, err := tx.ProjectSeen(firstURL, "/one", listedAt); return err })
	made := projectID(t, d, firstURL)
	// A row from before the login was left out of it keeps it.
	const withLogin = "https://me:secret@example.com/a/one"
	if _, err := dbtest.RawOpen(t, db.SharedPath(d.Dir())).Exec(`UPDATE project SET origin_url = ?`, withLogin); err != nil {
		t.Fatal(err)
	}
	p := &peerOf{d: d, list: "01L"}
	state := func(id string) (consent, url string) {
		t.Helper()
		raw, err := db.OpenRaw(db.SharedPath(d.Dir()))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = raw.Close() }() // it was only read
		if err := raw.QueryRow(`SELECT COALESCE(consent, ''), COALESCE(origin_url, '') FROM project WHERE id = ?`, id).Scan(&consent, &url); err != nil {
			t.Fatal(err)
		}
		return consent, url
	}
	for _, step := range []struct{ id, stamp, consent, url, wantConsent, wantURL string }{
		{made, "9", "yes", firstURL, "yes", withLogin},
		{made, "5", "no", firstURL, "yes", withLogin},
		{"0other", "5", "no", firstURL, "no", ""},
		{"0free", "5", "", secondURL, "", secondURL},
		{"00lower", "5", "", secondURL, "", secondURL},
		{"1higher", "5", "", secondURL, "", ""},
	} {
		if err := p.take(entry.KindProject, step.id, project(step.stamp, step.consent, step.url)); err != nil {
			t.Fatalf("%+v: %v", step, err)
		}
		if consent, url := state(step.id); consent != step.wantConsent || url != step.wantURL {
			t.Errorf("%+v: consent %q, remote %q", step, consent, url)
		}
	}
	if _, url := state("0free"); url != "" {
		t.Errorf("two projects have the remote %s", url)
	}
}

func aProject(consent, url string) string {
	return `{"origin_url":"` + url + `","label":"x","consent":"` + consent + `","consent_at":"2026-12-01T08:00:00.000Z","stamp":"5","first_seen":"2026-12-01T08:00:00.000Z"}`
}

// remotes is each project here that has a remote, with its answer.
func remotes(t *testing.T, d *db.DB) map[string]string {
	t.Helper()
	rows, err := dbtest.RawOpen(t, db.SharedPath(d.Dir())).Query(`SELECT id, origin_url || ' ' || COALESCE(consent, '') FROM project WHERE origin_url IS NOT NULL`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }() // it was only read
	out := map[string]string{}
	for rows.Next() {
		var id, says string
		if err := rows.Scan(&id, &says); err != nil {
			t.Fatal(err)
		}
		out[id] = says
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// TestARemoteThatAnotherProjectHas has a project arrive under an id that is not made from its
// remote. This machine then works in that repository, whichever way it comes to it: the two are
// one, with the answer that arrived and all that this machine had in the other.
func TestARemoteThatAnotherProjectHas(t *testing.T) {
	t.Parallel()
	url, made := firstURL, db.ProjectID("", firstURL, "")
	for name, c := range map[string]struct {
		works  func(*db.DB) error
		answer db.Consent
	}{
		"it binds": {func(d *db.DB) error {
			return d.Tx(func(tx *db.Tx) error { _, err := tx.ProjectSeen(url, "/one/.git", listedAt); return err })
		}, db.ConsentYes},
		"it answers": {func(d *db.DB) error {
			_, err := d.SetRepoConsent(db.Repo{OriginURL: &url}, db.ConsentNo, listedAt)
			return err
		}, db.ConsentNo},
		"a remote is renamed to it": {func(d *db.DB) error {
			if err := d.Tx(func(tx *db.Tx) error { _, err := tx.ProjectSeen(secondURL, "/one/.git", listedAt); return err }); err != nil {
				return err
			}
			_, err := d.ProjectRename(db.ProjectRenameParams{FromURL: secondURL, ToURL: url})
			return err
		}, db.ConsentYes},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d := openMachine(t, filepath.Join(t.TempDir(), "stores"))
			p := &peerOf{d: d, list: "01L"}
			if err := p.take(entry.KindProject, "0other", aProject("yes", url)); err != nil {
				t.Fatal(err)
			}
			write(t, d, savedBinding("mine", func(w *db.BindingWrite) { w.Binding.Project, w.Binding.ProjectURL = "0other", url }))
			if err := c.works(d); err != nil {
				t.Fatal(err)
			}
			has := func(answer string) {
				t.Helper()
				if got := remotes(t, d); got[made] != url+" "+answer || got["0other"] != "" {
					t.Errorf("the projects with a remote are %v, want %s with this one", got, made)
				}
			}
			has(string(c.answer))
			if b, _, err := d.BindingByID("mine"); err != nil || b.Project != made {
				t.Errorf("the binding is in %q, %v, want %s", b.Project, err, made)
			}
			if answer, err := d.RepoConsent(db.Repo{OriginURL: &url}); err != nil || answer != c.answer {
				t.Errorf("RepoConsent = %q, %v, want %q", answer, err, c.answer)
			}
			// The machine that told of it says it again, and changes none of this.
			if err := p.take(entry.KindProject, "0other", strings.Replace(aProject("yes", url), `"5"`, `"6"`, 1)); err != nil {
				t.Fatal(err)
			}
			has(string(c.answer))
		})
	}
}

// TestALoginIsNoOtherRepository works in one repository with a login in its remote and without.
func TestALoginIsNoOtherRepository(t *testing.T) {
	t.Parallel()
	d := openMachine(t, filepath.Join(t.TempDir(), "stores"))
	url, withLogin := firstURL, "https://me:s3cret@example.com/a/one"
	if _, err := d.SetRepoConsent(db.Repo{OriginURL: &withLogin}, db.ConsentYes, listedAt); err != nil {
		t.Fatal(err)
	}
	write(t, d, func(tx *db.Tx) error { _, err := tx.ProjectSeen(url, "/one/.git", listedAt); return err })
	if got := remotes(t, d); len(got) != 1 || got[db.ProjectID("", url, "")] != url+" yes" {
		t.Errorf("the projects are %v, want one without the login", got)
	}
	for _, u := range []*string{&url, &withLogin} {
		if answer, err := d.RepoConsent(db.Repo{OriginURL: u}); err != nil || answer != db.ConsentYes {
			t.Errorf("RepoConsent of %s = %q, %v", *u, answer, err)
		}
	}
	gone := db.ProjectRenameParams{FromURL: "https://me:s3cret@example.com/x", ToURL: "https://me:s3cret@example.com/y"}
	if _, err := d.ProjectRename(gone); !errors.Is(err, db.ErrNothingToRename) || strings.Contains(err.Error(), "s3cret") {
		t.Errorf("ProjectRename = %v, want ErrNothingToRename without the login", err)
	}
	counts, err := d.ProjectRename(db.ProjectRenameParams{FromURL: withLogin, ToURL: "https://me:s3cret@example.com/a/two"})
	if err != nil || counts.ReposRenamed != 1 || counts.From != firstURL || counts.To != secondURL {
		t.Errorf("ProjectRename = %+v, %v", counts, err)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := d.SetRepoConsent(db.Repo{OriginURL: &withLogin}, db.ConsentYes, listedAt); err == nil || strings.Contains(err.Error(), "s3cret") {
		t.Errorf("SetRepoConsent = %v, want a failure without the login", err)
	}
}

// TestADirectoryIsNoRemoteOfAnother pins that repositories whose remotes only this machine can
// reach keep them when another machine tells of one, which it knows without.
func TestADirectoryIsNoRemoteOfAnother(t *testing.T) {
	t.Parallel()
	d := openMachine(t, filepath.Join(t.TempDir(), "stores"))
	want := map[string]string{}
	for _, dir := range []string{"/srv/a.git", "/srv/b.git"} {
		write(t, d, func(tx *db.Tx) error {
			p, err := tx.ProjectSeen(dir, dir, listedAt)
			want[p.ID] = dir + " yes"
			return err
		})
	}
	p := &peerOf{d: d, list: "01L"}
	for id := range want {
		if err := p.take(entry.KindProject, id, aProject("yes", "")); err != nil {
			t.Fatal(err)
		}
	}
	if got := remotes(t, d); !maps.Equal(got, want) {
		t.Errorf("the projects are %v, want %v", got, want)
	}
}

// TestAMachineIsOutOnceAnyMachineSaysSo pins who may say what of a machine: nobody gives it
// another key, and nobody brings it back.
func TestAMachineIsOutOnceAnyMachineSaysSo(t *testing.T) {
	t.Parallel()
	const third, key = "01THIRD", `"public_key":"key of third"`
	d := openMachine(t, filepath.Join(t.TempDir(), "stores"))
	write(t, d, func(tx *db.Tx) error { return tx.ListPut("01T", third, "key of third") })
	a, b := &peerOf{d: d, list: "01A"}, &peerOf{d: d, list: "01B", machine: "01DESK"}
	is := func(removed bool, through int64) {
		t.Helper()
		write(t, d, func(tx *db.Tx) error {
			want := db.KnownMachine{ID: third, Name: "tower", PublicKey: "key of third", Removed: removed}
			if m, _, err := tx.Machine(third); err != nil || m != want {
				t.Errorf("the machine is %+v, %v, want %+v", m, err, want)
			}
			out, last, err := tx.MachineRemoval(third)
			if err != nil || out != removed || last["01T"] != through {
				t.Errorf("it is out: %t after %v, %v", out, last, err)
			}
			return nil
		})
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	never := func(who *peerOf, about, value, why string) {
		t.Helper()
		err := who.take(entry.KindMachine, about, value)
		if !errors.Is(err, db.ErrInvalid) || !strings.Contains(err.Error(), why) || !strings.Contains(err.Error(), "has to become a new machine, with `relevo machine renew` there") {
			t.Errorf("%s of %s = %v, want %q", value, about, err, why)
		}
	}
	must(a.take(entry.KindMachine, third, `{"name":"tower",`+key+`,"state":"present"}`))
	is(false, 0)
	never(b, third, `{"name":"tower","public_key":"key of a thief","state":"present"}`, "it is known here by another key")
	never(b, "01NEW", `{"name":"tower",`+key+`,"state":"present"}`, "its key is that of the machine "+third)
	must(a.take(entry.KindMachine, third, `{"name":"tower",`+key+`,"state":"removed","through":{"01T":4}}`))
	must(b.take(entry.KindMachine, third, `{"name":"tower",`+key+`,"state":"removed","through":{"01T":7}}`))
	is(true, 7)
	// Whichever of the two is read last, the higher number holds. They come out of a map.
	for range 20 {
		is(true, 7)
	}
	for _, who := range []*peerOf{a, b} {
		for _, k := range []string{key, `"public_key":"its new key"`} {
			must(who.take(entry.KindMachine, third, `{"name":"tower",`+k+`,"state":"present"}`))
			is(true, 7)
		}
	}
	never(b, "01NEW", `{"name":"tower",`+key+`,"state":"present"}`, "its key is that of the machine "+third)
	// This machine is never out of its own store: it is the others that stop listening.
	must(a.take(entry.KindMachine, thisMachine, `{"name":"me","public_key":"k","state":"removed"}`))
}

// TestEntriesOfOthersAreKeptAsTheyCame pins the reads and writes of the lists themselves.
func TestEntriesOfOthersAreKeptAsTheyCame(t *testing.T) {
	t.Parallel()
	d := openedList(t)
	p := &peerOf{d: d, list: "01L"}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(p.take(entry.KindBinding, "b", aBinding("b", "")))
	waits := p.next("weather", "here", `{ "rain" : true }`)
	waits.Files, waits.Hash, waits.Signature = []string{"b", "a"}, [32]byte{7}, []byte("sig")
	write(t, d, func(tx *db.Tx) error { return tx.EntryPut(waits, false) })

	l, ok, err := d.ListOf("01L")
	if err != nil || !ok || l.Number != 2 || l.Hash != waits.Hash || l.Machine != otherMachine || l.PublicKey != "key 01L" {
		t.Errorf("ListOf = %+v, %t, %v", l, ok, err)
	}
	if _, ok, err := d.ListOf("01NONE"); err != nil || ok {
		t.Errorf("a list nobody has: %t, %v", ok, err)
	}
	for id, want := range map[string]bool{otherMachine: true, "01NONE": false} {
		write(t, d, func(tx *db.Tx) error {
			if at, err := tx.ListBegan(id); err != nil || at.IsZero() == want {
				t.Errorf("the list of %s was begun at %v, %v", id, at, err)
			}
			return nil
		})
	}
	if hash, ok, err := d.EntryHash("01L", 2); err != nil || !ok || hash != waits.Hash {
		t.Errorf("EntryHash = %x, %t, %v", hash, ok, err)
	}
	if _, ok, err := d.EntryHash("01L", 3); err != nil || ok {
		t.Errorf("the hash of no entry: %t, %v", ok, err)
	}
	left, err := d.EntriesUnapplied()
	if err != nil || len(left) != 1 || left[0].List != "01L" || left[0].Machine != otherMachine || string(left[0].Value) != string(waits.Value) ||
		!slices.Equal(left[0].Files, []string{"a", "b"}) || string(left[0].Signature) != "sig" {
		t.Errorf("EntriesUnapplied = %+v, %v", left, err)
	}
	write(t, d, func(tx *db.Tx) error { return tx.EntryApplied("01L", 2, true) })
	if left, err := d.EntriesUnapplied(); err != nil || len(left) != 0 {
		t.Errorf("after it was applied: %+v, %v", left, err)
	}
	if of, err := d.EntriesOf("weather", "here"); err != nil || len(of) != 1 {
		t.Errorf("EntriesOf = %+v, %v", of, err)
	}
	if err := p.take(entry.KindLimit, "/\xff", `{}`); !errors.Is(err, db.ErrInvalid) {
		t.Errorf("a key that is not UTF-8: %v", err)
	}
	// What this machine does next is still told.
	before := len(told(t, d))
	write(t, d, savedBinding("mine", nil))
	if got := told(t, d)[before:]; !slices.Equal(got, []string{"binding mine"}) {
		t.Errorf("this machine's next change tells %v", got)
	}
}

func anEvent(seq, round int, text string) db.Event {
	return db.Event{Seq: seq, TS: listedAt, Round: round, Direction: "to_runner", Kind: "note", Entry: `{"text":"` + text + `"}`}
}

func aFile(name string, round int, hash string) db.RoundFile {
	return db.RoundFile{Name: name, Round: round, Hash: strings.Repeat(hash, 64), Bytes: 1, MTime: listedAt}
}

// TestWhatNoLogCanHoldIsInvalid pins what is refused of a round's log and files.
func TestWhatNoLogCanHoldIsInvalid(t *testing.T) {
	t.Parallel()
	d := openedList(t)
	write(t, d, savedBinding("mine", nil))
	if err := (&peerOf{d: d, list: "01L"}).take(entry.KindBinding, "b", aBinding("b", "")); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		binding string
		log     db.ArrivedLog
	}{
		"a binding of this machine": {"mine", db.ArrivedLog{Events: []db.Event{anEvent(1, 1, "a")}}},
		"no binding":                {"gone", db.ArrivedLog{Events: []db.Event{anEvent(1, 1, "a")}}},
		"a number that is none":     {"b", db.ArrivedLog{Events: []db.Event{anEvent(0, 1, "a")}}},
		"one number twice":          {"b", db.ArrivedLog{Events: []db.Event{anEvent(1, 1, "a"), anEvent(1, 1, "b")}}},
		"one file twice":            {"b", db.ArrivedLog{Files: []db.RoundFile{aFile("001-a", 1, "a"), aFile("001-a", 1, "b")}}},
	} {
		if err := d.Tx(func(tx *db.Tx) error {
			tx.Arriving()
			return tx.LogArrive(otherMachine, c.binding, 1, c.log)
		}); !errors.Is(err, db.ErrInvalid) {
			t.Errorf("%s: %v, want ErrInvalid", name, err)
		}
	}
}

// TestAPartThatFailsIsUndoneAlone pins Try: what came before it and after it is committed,
// and the part leaves neither a row nor an entry.
func TestAPartThatFailsIsUndoneAlone(t *testing.T) {
	t.Parallel()
	d := openedList(t)
	before := len(told(t, d))
	failed := errors.New("it cannot be done")
	write(t, d, func(tx *db.Tx) error {
		if err := tx.MetaPut("a", "1"); err != nil {
			return err
		}
		if err := tx.Try(func() error {
			_, err := tx.EntryAppend(listedAt, "weather", "undone", map[string]int{"rain": 1}, nil)
			return errors.Join(err, tx.MetaPut("b", "1"), failed)
		}); !errors.Is(err, failed) {
			t.Errorf("Try = %v, want what the part returned", err)
		}
		if err := tx.Try(func() error { return tx.MetaPut("c", "1") }); err != nil {
			t.Errorf("Try of a part that does not fail = %v", err)
		}
		_, err := tx.EntryAppend(listedAt, "weather", "here", map[string]int{"rain": 0}, nil)
		return err
	})
	for key, want := range map[string]bool{"a": true, "b": false, "c": true} {
		if _, ok, err := d.MetaGet(key); err != nil || ok != want {
			t.Errorf("%s is there: %t, %v, want %t", key, ok, err, want)
		}
	}
	// told reads the list as another machine does, so a gap or a hash of the undone entry fails.
	if got := told(t, d)[before:]; !slices.Equal(got, []string{"weather here"}) {
		t.Errorf("the list tells %v", got)
	}
}

// TestAConflictIsOnRecordOnce pins the rows behind the list of conflicts.
func TestAConflictIsOnRecordOnce(t *testing.T) {
	t.Parallel()
	d := openedList(t)
	kept := entry.Edit{Stamp: 1 << 62, Machine: thisMachine}
	lost := entry.Edit{Stamp: 1<<62 - 1, Machine: otherMachine}
	c := db.Conflict{Key: "servers/zen", Kept: kept, Lost: lost, LostRev: 4, At: listedAt}
	other := c
	other.Key, other.At = "policy", listedAt.Add(time.Minute)
	write(t, d, func(tx *db.Tx) error {
		tx.Arriving()
		if known, err := tx.ConflictKnown(c.Key, lost); err != nil || known {
			t.Errorf("before it is told: %t, %v", known, err)
		}
		return errors.Join(tx.ConflictAdd(other), tx.ConflictAdd(c))
	})
	got, err := d.Conflicts()
	if err != nil || len(got) != 2 || got[0] != c || got[1] != other {
		t.Fatalf("Conflicts = %+v, %v, want the older first as it was put", got, err)
	}
	if err := d.ConflictsSeen(got[:1], listedAt); err != nil {
		t.Fatal(err)
	}
	if got, err := d.Conflicts(); err != nil || len(got) != 1 || got[0].Key != "policy" {
		t.Errorf("after one was seen: %+v, %v, want the other", got, err)
	}
	write(t, d, func(tx *db.Tx) error {
		tx.Arriving()
		if known, err := tx.ConflictKnown(c.Key, lost); err != nil || !known {
			t.Errorf("one that was seen is on record: %t, %v", known, err)
		}
		return nil
	})
	if _, err := dbtest.RawOpen(t, db.SharedPath(d.Dir())).Exec(`INSERT INTO setting_conflict (key, kept_stamp, kept_machine, lost_stamp, lost_machine, lost_rev, at)
		VALUES ('broken', 'x', '', 1, '', 1, '')`); err != nil {
		t.Fatal(err)
	}
	if got, err := d.Conflicts(); err == nil || len(got) != 1 || got[0] != other {
		t.Errorf("with one that cannot be read: %+v, %v, want the other one and an error", got, err)
	}
	if names, err := d.MachineNames(); err != nil || names[thisMachine] != "laptop" {
		t.Errorf("MachineNames = %v, %v", names, err)
	}
}

// TestAWaitingEntryHoldsItsFiles pins that a sweep leaves the files alone of which only a
// later version can make rows.
func TestAWaitingEntryHoldsItsFiles(t *testing.T) {
	t.Parallel()
	d := openedList(t)
	hash := strings.Repeat("ab", 32)
	p := &peerOf{d: d, list: "01L"}
	if err := p.take(entry.KindBinding, "b", aBinding("b", "")); err != nil {
		t.Fatal(err)
	}
	e := p.next("weather", "here", `{}`)
	e.Files = []string{hash}
	for _, waits := range []bool{true, false} {
		write(t, d, func(tx *db.Tx) error {
			tx.Arriving()
			if waits {
				return tx.EntryPut(e, false)
			}
			return tx.EntryApplied(e.List, e.Number, true)
		})
		if used, err := d.FileUsed(hash); err != nil || used != waits {
			t.Errorf("FileUsed = %t, %v while the entry waits: %t", used, err, waits)
		}
	}
}
