package db_test

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/db/dbtest"
	"github.com/fuad-daoud/relevo/internal/entry"
)

const (
	firstURL  = "https://example.com/a/one"
	secondURL = "https://example.com/a/two"
)

// step is one transaction and the lines it adds to the list. Whether each entry says what
// the row says is checked for every test when its database is closed.
type step struct {
	name string
	do   func(*db.Tx) error
	want []string
}

func runSteps(t *testing.T, d *db.DB, steps []step) {
	t.Helper()
	before := len(told(t, d))
	for _, s := range steps {
		write(t, d, s.do)
		after := told(t, d)
		if got := after[before:]; !slices.Equal(got, s.want) {
			t.Fatalf("%s tells\n  %s\nwant\n  %s", s.name, strings.Join(got, "\n  "), strings.Join(s.want, "\n  "))
		}
		before = len(after)
	}
}

func openedList(t *testing.T) *db.DB {
	t.Helper()
	d := openMachine(t, filepath.Join(t.TempDir(), "stores"))
	if _, err := d.ListOpen(listedAt); err != nil {
		t.Fatal(err)
	}
	return d
}

// lastValue is what the newest entry of a key says.
func lastValue[T any](t *testing.T, d *db.DB, kind entry.Kind, key string) (v T) {
	t.Helper()
	list := dbtest.Entries(t, d)
	for _, e := range slices.Backward(list) {
		if e.Kind == kind && e.Key == key {
			if err := json.Unmarshal(e.Value, &v); err != nil {
				t.Fatal(err)
			}
			return v
		}
	}
	t.Fatalf("no entry of %s %s", kind, key)
	return v
}

func savedBinding(id string, change func(*db.BindingWrite)) func(*db.Tx) error {
	w := db.BindingWrite{Binding: db.Binding{ID: id, Name: id, State: "active", Round: 1, Doc: `{"name":"` + id + `"}`, CreatedAt: listedAt}}
	if change != nil {
		change(&w)
	}
	return func(tx *db.Tx) error { return tx.BindingSave(w) }
}

func prompted(n int) db.Event {
	return db.Event{Seq: n * 10, TS: listedAt, Round: n, Direction: "to_builder", Kind: "prompt", Entry: `{"kind":"prompt"}`}
}

// TestSettingsAndLimitsAreToldAtEachEdit pins one entry for an edit and for a removal, and
// none for a write that changes nothing or only moves an item in its list.
func TestSettingsAndLimitsAreToldAtEachEdit(t *testing.T) {
	d := openedList(t)
	put := func(s db.Setting) func(*db.Tx) error {
		s.Key = "actors/builder"
		return func(tx *db.Tx) error { return tx.SettingPut(s) }
	}
	limit := func(l db.Limit) func(*db.Tx) error {
		return func(tx *db.Tx) error { return limitPut(tx, l) }
	}
	one, two := json.RawMessage(`{"tier":"edit"}`), json.RawMessage(`{"tier":"yolo"}`)
	runSteps(t, d, []step{
		{"a new setting", put(db.Setting{Value: one, Stamp: 5}), []string{"setting actors/builder"}},
		{"the same again", put(db.Setting{Value: one, Stamp: 5}), nil},
		{"another place", put(db.Setting{Value: one, Stamp: 5, Position: 3}), nil},
		{"another value", put(db.Setting{Value: two, Stamp: 6}), []string{"setting actors/builder"}},
		{"a removal", put(db.Setting{Removed: true, Stamp: 7}), []string{"setting actors/builder"}},
		{"a limit", limit(db.Limit{Subject: "acme@work", Value: json.RawMessage(`[{"kind":"rate_limited"}]`), Stamp: 1}), []string{"limit /acme@work"}},
		{"its end", limit(db.Limit{Subject: "acme@work", Stamp: 2}), []string{"limit /acme@work"}},
		{"one that a server keeps for its clients", limit(db.Limit{Scope: "serve", Subject: "acme", Value: json.RawMessage(`[]`), Stamp: 3}), nil},
		{"another machine's setting", func(tx *db.Tx) error {
			return tx.SettingPut(db.Setting{Key: "actors/far", Value: one, Stamp: 9, Machine: "01OTHER"})
		}, nil},
		{"another machine's edit of this one's", put(db.Setting{Value: one, Stamp: 8, Machine: "01OTHER"}), nil},
		{"another machine's", limit(db.Limit{Subject: "far", Value: json.RawMessage(`[]`), Stamp: 9, Machine: "01OTHER"}), nil},
	})
	if got := lastValue[entry.Setting](t, d, entry.KindSetting, "actors/builder"); !got.Removed || got.Replaced == nil || got.Replaced.Stamp != 6 {
		t.Errorf("the removal says %+v, want what it replaced", got)
	}
	if got := lastValue[entry.Limit](t, d, entry.KindLimit, "/acme@work"); !got.Cleared || got.Provider != "acme" || got.Account != "work" {
		t.Errorf("the end of the limit says %+v", got)
	}
}

// TestProjectsAreTold pins the entries of a repository: when it is first seen and at each
// answer, and not for another look at it.
func TestProjectsAreTold(t *testing.T) {
	d := openedList(t)
	seen := func(url, dir string) func(*db.Tx) error {
		return func(tx *db.Tx) error { _, err := tx.ProjectSeen(url, dir, listedAt); return err }
	}
	write(t, d, seen(firstURL, "/one"))
	id := projectID(t, d, firstURL)
	requireTold(t, d, "machine "+thisMachine, "project "+id)
	runSteps(t, d, []step{
		{"another look", seen(firstURL, "/one"), nil},
		{"another clone", seen(firstURL, "/else"), nil},
	})
	for _, c := range []db.Consent{db.ConsentYes, db.ConsentNo, db.ConsentUnset} {
		before := len(told(t, d))
		url := firstURL
		if _, err := d.SetRepoConsent(db.Repo{OriginURL: &url}, c, listedAt); err != nil {
			t.Fatal(err)
		}
		if got := told(t, d)[before:]; !slices.Equal(got, []string{"project " + id}) {
			t.Errorf("the answer %q tells %v, want the project", c, got)
		}
		if got := lastValue[entry.Project](t, d, entry.KindProject, id); got.Consent != string(c) || got.Stamp == 0 {
			t.Errorf("the entry of the answer %q says %+v", c, got)
		}
	}
}

// TestAnotherMachinesProjectIsNotTold: its own list tells of it, also where this machine
// works in it.
func TestAnotherMachinesProjectIsNotTold(t *testing.T) {
	d := openedList(t)
	write(t, d, func(tx *db.Tx) error { _, err := tx.ProjectSeen(firstURL, "", listedAt); return err })
	raw := dbtest.RawOpen(t, db.SharedPath(d.Dir()))
	if _, err := raw.Exec(`INSERT INTO project (id, origin_url, label, first_seen, machine)
		SELECT 'p_far', ?, label, first_seen, '01OTHER' FROM project`, secondURL); err != nil {
		t.Fatal(err)
	}
	runSteps(t, d, []step{
		{"a binding in it", savedBinding("b1", func(w *db.BindingWrite) { w.Binding.Project = "p_far" }), []string{"binding b1"}},
	})
}

// TestAProjectGoesWithTheLastClientsBinding: the bare repository a server keeps for a
// client is no news, and where its row outlived the binding it would be told of as a
// project of this machine. One that is used, was told of or has a remote stays.
func TestAProjectGoesWithTheLastClientsBinding(t *testing.T) {
	const bare = "/srv/repos/a.git"
	seen := func(tx *db.Tx, url string) (string, error) {
		p, err := tx.ProjectSeen(url, bare, listedAt)
		return p.ID, err
	}
	bindingIn := func(url, id, owner string) func(*db.Tx) error {
		return func(tx *db.Tx) error {
			project, err := seen(tx, url)
			if err != nil {
				return err
			}
			return savedBinding(id, func(w *db.BindingWrite) { w.Binding.Owner, w.Binding.Project = owner, project })(tx)
		}
	}
	bindingOf := func(id, owner string) func(*db.Tx) error { return bindingIn("", id, owner) }
	nothing := func(*db.Tx) error { return nil }
	for name, c := range map[string]struct {
		before, also func(*db.Tx) error
		left         int
	}{
		"nothing else is of it": {nothing, nothing, 0},
		"another client's":      {nothing, bindingOf("b2", "c2"), 1},
		"one of its own":        {nothing, bindingOf("b2", ""), 1},
		"one that was told of":  {func(tx *db.Tx) error { _, err := seen(tx, ""); return err }, nothing, 1},
		"one with a remote":     {nothing, bindingIn(firstURL, "b1", "c1"), 1},
	} {
		t.Run(name, func(t *testing.T) {
			d := openedList(t)
			write(t, d, c.before)
			write(t, d, bindingOf("b1", "c1"))
			write(t, d, c.also)
			write(t, d, func(tx *db.Tx) error { return tx.BindingRemove("b1", listedAt) })
			write(t, d, func(tx *db.Tx) error { return tx.BindingPurge("b1") })
			raw := dbtest.RawOpen(t, db.SharedPath(d.Dir()))
			for _, table := range []string{"project", "project_dir"} {
				var n int
				if err := raw.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&n); err != nil || n != c.left {
					t.Errorf("%s has %d rows, %v, want %d", table, n, err, c.left)
				}
			}
		})
	}
}

// TestAnAnswerIsStampedWhenTheRemoteIsAdded pins that an answer which no other machine
// could have named gets its stamp, and its entry, with the first remote of its repository.
func TestAnAnswerIsStampedWhenTheRemoteIsAdded(t *testing.T) {
	d := openedList(t)
	dir, url := "/one/.git", firstURL
	if _, err := d.SetRepoConsent(db.Repo{CommonDir: &dir}, db.ConsentNo, listedAt); err != nil {
		t.Fatal(err)
	}
	local := strings.TrimPrefix(told(t, d)[1], "project ")
	if got := lastValue[entry.Project](t, d, entry.KindProject, local); got.Consent != "no" || got.Stamp != 0 {
		t.Fatalf("without a remote the entry says %+v, want an answer with no stamp", got)
	}
	write(t, d, func(tx *db.Tx) error { _, err := tx.ProjectSeen(url, dir, listedAt); return err })
	got := lastValue[entry.Project](t, d, entry.KindProject, projectID(t, d, url))
	if got.Consent != "no" || !got.Stamp.Time().Equal(listedAt) {
		t.Errorf("with a remote the entry says %+v, want the answer and a stamp of its time", got)
	}
	stamp := got.Stamp
	write(t, d, func(tx *db.Tx) error { _, err := tx.ProjectSeen(url, dir, listedAt); return err })
	if again := lastValue[entry.Project](t, d, entry.KindProject, projectID(t, d, url)); again.Stamp != stamp {
		t.Errorf("another look stamped the answer again: %v, then %v", stamp, again.Stamp)
	}
}

// TestWhatIsInARepositoryIsToldWithItsFirstRemote pins that a remote gives the repository
// another id, so each binding and chain in it is told of again, and an answer to one that
// has none yet is told of like any other.
func TestWhatIsInARepositoryIsToldWithItsFirstRemote(t *testing.T) {
	d := openedList(t)
	dir := "/one/.git"
	write(t, d, func(tx *db.Tx) error { _, err := tx.ProjectSeen("", dir, listedAt); return err })
	local := strings.TrimPrefix(told(t, d)[1], "project ")
	runSteps(t, d, []step{
		{"a binding", savedBinding("b1", func(w *db.BindingWrite) { w.Binding.Project = local }), []string{"binding b1"}},
		{"a chain", func(tx *db.Tx) error {
			c := someChain("c1")
			c.Builder = "b1" // a chain is in the repository of its builder
			return tx.ChainPut(c)
		}, []string{"chain c1"}},
	})
	before := len(told(t, d))
	if _, err := d.SetRepoConsent(db.Repo{CommonDir: &dir}, db.ConsentYes, listedAt); err != nil {
		t.Fatal(err)
	}
	write(t, d, func(tx *db.Tx) error { _, err := tx.ProjectSeen(firstURL, dir, listedAt); return err })
	next := projectID(t, d, firstURL)
	if got := told(t, d)[before:]; !slices.Equal(got, []string{"project " + local, "project " + next, "binding b1", "chain c1"}) {
		t.Errorf("the answer and the remote tell %v", got)
	}
}

// TestARenamedRepositoryIsToldWithWhatIsInIt pins a rename: the project, and each binding
// and chain that is in another one now.
func TestARenamedRepositoryIsToldWithWhatIsInIt(t *testing.T) {
	d := openedList(t)
	write(t, d, func(tx *db.Tx) error { _, err := tx.ProjectSeen(firstURL, "/one", listedAt); return err })
	id := projectID(t, d, firstURL)
	runSteps(t, d, []step{
		{"a binding", savedBinding("b1", func(w *db.BindingWrite) { w.Binding.Project, w.Binding.Ticket = id, "a/one#4" }), []string{"binding b1"}},
		{"a chain", func(tx *db.Tx) error {
			c := someChain("c1")
			c.Ticket, c.Repo = "a/one#4", "/one"
			return tx.ChainPut(c)
		}, []string{"chain c1"}},
	})
	before := len(told(t, d))
	if _, err := d.ProjectRename(db.ProjectRenameParams{FromURL: firstURL, ToURL: secondURL, FromOwnerRepo: "a/one", ToOwnerRepo: "a/two"}); err != nil {
		t.Fatal(err)
	}
	next := projectID(t, d, secondURL)
	if got := told(t, d)[before:]; !slices.Equal(got, []string{"project " + next, "binding b1", "chain c1"}) {
		t.Errorf("the rename tells %v", got)
	}
	if got := lastValue[entry.Binding](t, d, entry.KindBinding, "b1"); got.Project != next || got.Ticket != "a/two#4" {
		t.Errorf("the binding's entry says %+v", got)
	}
}

// TestBindingsAndRoundsAreToldWhenTheyMatter pins which saves of a binding make an entry.
func TestBindingsAndRoundsAreToldWhenTheyMatter(t *testing.T) {
	d := openedList(t)
	halt := "no candidate is left"
	round := func(n int, needs *string) []db.Round {
		return []db.Round{{Number: n, StartedAt: listedAt, Outcome: "open", NeedsOwner: needs}}
	}
	feature := "shop"
	runSteps(t, d, []step{
		{"a new binding", savedBinding("b", nil), []string{"binding b"}},
		{"the same again", savedBinding("b", nil), nil},
		{"another document", savedBinding("b", func(w *db.BindingWrite) { w.Binding.Doc = `{"name":"b","note":"x"}` }), nil},
		{"a runner is chosen", savedBinding("b", func(w *db.BindingWrite) { w.Rounds = round(1, nil) }), nil},
		{"the prompt is sent", savedBinding("b", func(w *db.BindingWrite) { w.Events = []db.Event{prompted(1)} }), []string{"round b/1 started"}},
		{"it halts", savedBinding("b", func(w *db.BindingWrite) { w.Rounds = round(1, &halt) }), []string{"round b/1 needs_owner"}},
		{"it still does", savedBinding("b", func(w *db.BindingWrite) { w.Rounds = round(1, &halt) }), nil},
		{"it closes", savedBinding("b", func(w *db.BindingWrite) { w.Binding.Round, w.Rounds = 2, round(1, nil) }), []string{"round b/1 finished"}},
		{"its last file", func(tx *db.Tx) error {
			_, err := tx.RoundFilePut("b", db.RoundFile{Name: "001-report.md", Round: 1, Hash: strings.Repeat("a", 64), Bytes: 1, MTime: listedAt})
			return err
		}, []string{"round b/1 later"}},
		{"a late word", savedBinding("b", func(w *db.BindingWrite) {
			w.Binding.Round = 2
			w.Events = []db.Event{{Seq: 20, TS: listedAt, Round: 1, Direction: "to_planner", Kind: "note", Entry: `{"kind":"note"}`}}
		}), []string{"round b/1 later"}},
		{"the file is touched", func(tx *db.Tx) error {
			_, err := tx.RoundFilePut("b", db.RoundFile{Name: "001-report.md", Round: 1, Hash: strings.Repeat("a", 64), Bytes: 1, MTime: listedAt.Add(time.Hour)})
			return err
		}, nil},
		{"another label", func(tx *db.Tx) error { return tx.BindingRelabel("b", nil, nil, &feature, nil) }, []string{"binding b"}},
		{"the same label", func(tx *db.Tx) error { return tx.BindingRelabel("b", nil, nil, &feature, nil) }, nil},
		{"it is removed", func(tx *db.Tx) error { return tx.BindingRemove("b", listedAt) }, []string{"binding b"}},
		{"a client's", savedBinding("theirs", func(w *db.BindingWrite) {
			w.Binding.Owner, w.Binding.State, w.Rounds, w.Events = "client", "done", round(1, nil), []db.Event{prompted(1)}
		}), nil},
	})
}

// TestARemovedBindingTellsWhatItsRoundsOwe: nothing looks after a binding that is off the
// live list, so what waited in any of its rounds for a last file is told with the removal.
func TestARemovedBindingTellsWhatItsRoundsOwe(t *testing.T) {
	d := openedList(t)
	write(t, d, savedBinding("b", func(w *db.BindingWrite) {
		w.Binding.Round = 3
		for n := range 2 {
			w.Rounds = append(w.Rounds, db.Round{Number: n + 1, StartedAt: listedAt, Outcome: "reported"})
		}
	}))
	runSteps(t, d, []step{
		{"a word while a file is written", lateWord("b", 1, 3, true), nil},
		{"the removal", func(tx *db.Tx) error { return tx.BindingRemove("b", listedAt) }, []string{"binding b", "round b/1 later"}},
	})
}

// TestARoundIsToldByItsNewestEntryOnly pins which entry has a round as it is: the last one of
// this machine's, and none while news of the round waits for a file.
func TestARoundIsToldByItsNewestEntryOnly(t *testing.T) {
	d := openedList(t)
	write(t, d, savedBinding("b", func(w *db.BindingWrite) {
		w.Binding.Round = 3
		w.Rounds = []db.Round{{Number: 1, StartedAt: listedAt, Outcome: "reported"}}
	}))
	for _, s := range []struct {
		name string
		do   func(*db.Tx) error
		told bool
	}{
		{"the round is closed", func(*db.Tx) error { return nil }, true},
		{"a word while a file is written", lateWord("b", 1, 3, true), false},
		{"the removal", func(tx *db.Tx) error { return tx.BindingRemove("b", listedAt) }, true},
	} {
		write(t, d, s.do)
		head := int64(len(told(t, d)))
		if _, at, ok, err := d.RoundTold("b", 1); err != nil || ok != s.told || ok && at != head {
			t.Errorf("%s: the round is told by entry %d of %d, %t, %v, want %t", s.name, at, head, ok, err, s.told)
		}
	}
	if _, _, ok, err := d.RoundTold("b", 2); err != nil || ok {
		t.Errorf("a round nobody told of has an entry: %v", err)
	}
}

// TestARoundWhoseRowAloneChangesIsNews: what is known of a closed round can change with no
// line of its log and no file, and the same row once more is none.
func TestARoundWhoseRowAloneChangesIsNews(t *testing.T) {
	d := openedList(t)
	row := func(outcome string) func(*db.Tx) error {
		return savedBinding("b", func(w *db.BindingWrite) {
			w.Binding.Round = 2
			w.Rounds = []db.Round{{Number: 1, StartedAt: listedAt, Outcome: outcome}}
		})
	}
	write(t, d, row("reported"))
	runSteps(t, d, []step{
		{"the same row", row("reported"), nil},
		{"another outcome", row("halted"), []string{"round b/1 later"}},
	})
}

// lateWord adds a line to the log of a closed round of a binding that is on another, which
// waits for a file or not.
func lateWord(id string, round, on int, waits bool) func(*db.Tx) error {
	return savedBinding(id, func(w *db.BindingWrite) {
		w.Binding.Round = on
		w.Events = []db.Event{{Seq: 90, TS: listedAt, Round: round, Direction: "to_planner", Kind: "note", Entry: `{"kind":"note"}`}}
		if waits {
			w.Unsettled = []int{round}
		}
	})
}

// TestABindingThatIsOverIsNoNewsForItsTimeOfSaving: its document has the time of the last
// save, and any other change of it is news.
func TestABindingThatIsOverIsNoNewsForItsTimeOfSaving(t *testing.T) {
	d := openedList(t)
	done := func(doc string) func(*db.Tx) error {
		return savedBinding("b", func(w *db.BindingWrite) { w.Binding.State, w.Binding.Doc = "done", doc })
	}
	runSteps(t, d, []step{
		{"its end", done(`{"name":"b","updated_at":"one"}`), []string{"binding b"}},
		{"another save", done(`{"name":"b","updated_at":"two"}`), nil},
		{"another word", done(`{"name":"b","note":"x","updated_at":"two"}`), []string{"binding b"}},
	})
}

// TestAChainIsToldWithoutTheStateFolder pins every place of a chain that names files by
// where they lie on this machine: its state, and the event and the action of each step.
func TestAChainIsToldWithoutTheStateFolder(t *testing.T) {
	d := openedList(t)
	in := func(name string) string { return `{"File":"/home/me/state/.chains/c/` + name + `"}` }
	write(t, d, func(tx *db.Tx) error {
		c := someChain("c")
		c.Status, c.StateJSON = "done", []byte(in("state"))
		if err := tx.ChainPut(c); err != nil {
			return err
		}
		return tx.ChainEventAppend("c", db.ChainEventRow{TS: listedAt, Event: in("event"), Action: in("action")})
	})
	got := lastValue[entry.Chain](t, d, entry.KindChain, "c")
	if len(got.Events) != 1 {
		t.Fatalf("the chain is told with the events %+v, want one", got.Events)
	}
	for name, text := range map[string]entry.Text{"state": got.State, "event": got.Events[0].Event, "action": got.Events[0].Action} {
		if want := `{"File":".chains/c/` + name + `"}`; string(text) != want {
			t.Errorf("the %s is told as %s, want %s", name, text, want)
		}
	}
}

func someChain(id string) db.ChainRow {
	return db.ChainRow{ID: id, Name: id, Status: "running", Phase: "build", Step: "build", Plan: 1, Plans: 1, CreatedAt: listedAt, UpdatedAt: listedAt}
}

// TestChainsAreToldAtTheirStartAndOnceOver pins that a chain says nothing between its
// beginning and its end, and that each write after its end is news.
func TestChainsAreToldAtTheirStartAndOnceOver(t *testing.T) {
	d := openedList(t)
	later := func(status string, at time.Duration) func(*db.Tx) error {
		c := someChain("c")
		c.Status, c.Step, c.UpdatedAt = status, "review", listedAt.Add(at)
		return func(tx *db.Tx) error { return tx.ChainPut(c) }
	}
	member := func(tx *db.Tx) error {
		return tx.ChainMembersPut("c", []db.ChainMemberRow{{ChainID: "c", Binding: "b", Actor: "builder"}})
	}
	event := func(tx *db.Tx) error { return tx.ChainEventAppend("c", db.ChainEventRow{TS: listedAt, Event: `{}`}) }
	check := func(run int) func(*db.Tx) error {
		return func(tx *db.Tx) error {
			return tx.ChainCheckPut(db.ChainCheckRow{ChainID: "c", Run: run, Result: "green", CreatedAt: listedAt})
		}
	}
	runSteps(t, d, []step{
		{"its start", later("running", 0), []string{"chain c"}},
		{"another step", later("running", time.Hour), nil},
		{"a member", member, nil},
		{"an event", event, nil},
		{"a check", check(1), nil},
		{"its end", later("done", 2*time.Hour), []string{"chain c"}},
		{"the same end", later("done", 3*time.Hour), nil},
		{"a member after it", func(tx *db.Tx) error { return tx.ChainMemberDelete("c", "b") }, []string{"chain c"}},
		{"and back", member, []string{"chain c"}},
		{"an event after it", event, []string{"chain c"}},
		{"a pulled event after it", func(tx *db.Tx) error {
			_, err := tx.ChainEventPut("c", db.ChainEventRow{Seq: 9, TS: listedAt, Event: `{}`})
			return err
		}, []string{"chain c"}},
		{"a check after it", check(2), []string{"chain c"}},
		{"it is deleted", func(tx *db.Tx) error { return tx.ChainDelete("", "c") }, []string{"chain c"}},
		{"a client's", func(tx *db.Tx) error {
			c := someChain("theirs")
			c.Owner, c.Status = "client", "done"
			return tx.ChainPut(c)
		}, nil},
	})
}

// TestAnEventLeavesOutWhereItsGateLogLies pins the one path of this machine in a log entry,
// and that the rest of the entry is sent as it was written.
func TestAnEventLeavesOutWhereItsGateLogLies(t *testing.T) {
	d := openedList(t)
	log := `{"kind":"report","payload":"see /home/me/x","gate":{"result":"red","log_path":"/state/b/001-gate.log","exit":1}}`
	write(t, d, savedBinding("b", func(w *db.BindingWrite) {
		e := prompted(1)
		e.Entry = log
		w.Binding.Round, w.Events = 2, []db.Event{e}
		w.Rounds = []db.Round{{Number: 1, StartedAt: listedAt, Outcome: "reported"}}
	}))
	got := lastValue[entry.Round](t, d, entry.KindRound, "b/1")
	if len(got.Events) != 1 || string(got.Events[0].Entry) != strings.Replace(log, `"log_path":"/state/b/001-gate.log",`, "", 1) {
		t.Errorf("events = %+v, want the entry without the path of its gate's log", got.Events)
	}
}

// TestARemoteIsToldWithoutALoginOrADirectory pins what is told of a repository whose row
// still has the login or the directory that its remote names: neither, in any of the
// places that have the remote. The rows keep what they have.
func TestARemoteIsToldWithoutALoginOrADirectory(t *testing.T) {
	for _, c := range []struct{ stored, url, label string }{
		{"https://oauth2:s3cret@example.com/a/one", firstURL, "a/one"},
		{"https://s3cret@example.com", "https://example.com", "https://example.com"},
		{"/home/s3cret/one.git", "", "one"},
		{"file:///home/s3cret/one/.git", "", "one"},
		{firstURL, firstURL, "a/one"},
	} {
		d := openedList(t)
		var id string
		dir := "/one/.git"
		write(t, d, func(tx *db.Tx) error {
			p, err := tx.ProjectSeen(c.stored, dir, listedAt)
			id = p.ID
			return err
		})
		if _, err := dbtest.RawOpen(t, db.SharedPath(d.Dir())).Exec(`UPDATE project SET origin_url = ?, label = ?`, c.stored, db.ProjectLabel(c.stored, "")); err != nil {
			t.Fatal(err)
		}
		if _, err := d.SetRepoConsent(db.Repo{CommonDir: &dir}, db.ConsentYes, listedAt); err != nil {
			t.Fatal(err)
		}
		doc := `{"name":"b","repo_ref":{"origin_url":"` + c.stored + `","x":1.50},"z":1}`
		write(t, d, savedBinding("b", func(w *db.BindingWrite) {
			w.Binding.Project, w.Binding.ProjectURL, w.Binding.Doc = id, c.stored, doc
		}))
		if got := lastValue[entry.Project](t, d, entry.KindProject, id); got.OriginURL != c.url || got.Label != c.label {
			t.Errorf("%s: the project is told as %q at %q, want %q at %q", c.stored, got.Label, got.OriginURL, c.label, c.url)
		}
		want := strings.Replace(doc, c.stored, c.url, 1)
		if c.url == "" {
			want = `{"name":"b","repo_ref":{"x":1.50},"z":1}`
		}
		if got := lastValue[entry.Binding](t, d, entry.KindBinding, "b"); got.ProjectURL != c.url || string(got.Doc) != want {
			t.Errorf("%s: the binding is told with %q and %s, want %q and %s", c.stored, got.ProjectURL, got.Doc, c.url, want)
		}
		if b, ok, err := d.BindingByID("b"); err != nil || !ok || b.Doc != doc || b.ProjectURL != c.stored {
			t.Errorf("%s: the stored binding is %+v, %v, %v", c.stored, b, ok, err)
		}
	}
}
