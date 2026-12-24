package convert

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/convert/oldfixture"
)

// matchAll reads every binding of s and returns what the rules made of them, by id.
func matchAll(t *testing.T, s oldfixture.Spec) map[string]matched {
	t.Helper()
	old, err := build(t, s).bindings(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(old.Orphans) != 0 {
		t.Errorf("orphans: %v", old.Orphans)
	}
	all, err := matchBindings(old)
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]matched{}
	for _, light := range all {
		m, err := light.wholeLogs(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := byID[m.ID]; ok {
			t.Errorf("two bindings have id %s", m.ID)
		}
		byID[m.ID] = m
	}
	return byID
}

func specOf(t *testing.T, bindings ...oldfixture.Binding) oldfixture.Spec {
	t.Helper()
	var s oldfixture.Spec
	for _, b := range bindings {
		s.Shared = append(s.Shared, b.Rows(t)...)
	}
	return s
}

// historyID is the id of the history a binding got, or "".
func (m matched) historyID() string {
	if m.History == nil {
		return ""
	}
	return m.History.ID
}

// Every kind of binding zen's databases hold ends as the one it was.
func TestMatchBindingsOfZen(t *testing.T) {
	type outcome struct {
		record, history, unclear string
		missing                  []int
		events                   int
		removedAt                string
	}
	day := func(n int) string { return oldfixture.Stored(oldfixture.Start.AddDate(0, 0, n)) }
	want := map[string]outcome{
		"rec-api":   {record: "rec-api", history: "his-api", events: 4},
		"rec-late":  {record: "rec-late", history: "his-late", events: 4, missing: []int{2}},
		"rec-older": {record: "rec-older", history: "his-older", events: 3},
		"rec-bare":  {record: "rec-bare", events: 4, missing: []int{1, 2}},
		// Both web bindings had rounds, but only one of them wrote the second.
		"rec-web-l": {record: "rec-web-l", history: "his-web", events: 4},
		"rec-web-p": {record: "rec-web-p", events: 2, missing: []int{1}, unclear: unclearOther},
		"rec-api-0": {record: "rec-api-0", history: "his-api-0", events: 2},
		"rec-api-o": {record: "rec-api-o", history: "his-api-o", events: 2},
		"his-gone":  {history: "his-gone", events: 2, removedAt: oldfixture.Stored(oldfixture.Start.AddDate(0, 0, 4).Add(30 * time.Minute))},
	}
	got := matchAll(t, oldfixture.Zen(t))
	for id, w := range want {
		m, ok := got[id]
		if !ok {
			t.Errorf("no binding %s", id)
			continue
		}
		g := outcome{history: m.historyID(), unclear: m.Unclear, missing: m.MissingRounds, events: len(m.Events), removedAt: m.RemovedAt}
		if m.Record != nil {
			g.record = m.Record.ID
		}
		if !reflect.DeepEqual(g, w) {
			t.Errorf("%s = %+v, want %+v", id, g, w)
		}
	}
	if len(got) != len(want) {
		t.Errorf("%d bindings, want %d", len(got), len(want))
	}
	if only := got["rec-api-0"].HistoryOnly; only["final_state"] != "done" || only["id"] != "his-api-0" {
		t.Errorf("rec-api-0 keeps %v of its history", only)
	}
	if _, ok := got["rec-api-0"].HistoryOnly["archived_at"]; ok || day(-8) != got["rec-api-0"].Record.Row.cell("archived_at") {
		t.Error("the archive time both agree on was kept twice")
	}
}

// at is a binding of one fixed machine, name and time. The old schema lets two
// records share all three under two owners, and two copies under two origins
// with one writer.
func at(record, history string, events ...oldfixture.Event) oldfixture.Binding {
	b := oldfixture.Binding{Name: "n", Owner: record, Machine: oldfixture.Self, Created: oldfixture.Start,
		RecordID: record, HistoryID: history, Events: events}
	if history != "" {
		b.History = fields{"origin": "from " + history}
	}
	return b
}

// When nothing but a guess would decide, nothing is matched.
func TestMatchBindingsLeavesTheUnclearApart(t *testing.T) {
	log := oldfixture.Log
	note := oldfixture.Event{Round: 1, Kind: "note", Direction: "to_planner"}
	for _, tc := range []struct {
		name     string
		bindings []oldfixture.Binding
		// want is each binding's history, and unclear why one was not taken.
		want, unclear map[string]string
	}{
		{"two records fit one history equally well",
			[]oldfixture.Binding{at("r1", "h", log(1)...), at("r2", "", log(1)...)},
			map[string]string{"r1": "", "r2": "", "h": "h"},
			map[string]string{"r1": unclearTie, "r2": unclearTie, "h": unclearTie}},
		{"two histories fit one record equally well",
			[]oldfixture.Binding{at("r", "h1", log(1)...), at("", "h2", log(1)...)},
			map[string]string{"r": "", "h1": "h1", "h2": "h2"},
			map[string]string{"r": unclearTie, "h1": unclearOther, "h2": unclearOther}},
		{"two records share nothing with a history that has events",
			[]oldfixture.Binding{at("r1", "", log(1)...), at("r2", "", log(3)...), at("", "h", log(2)...)},
			map[string]string{"r1": "", "r2": "", "h": "h"},
			map[string]string{"r1": unclearNoEvents, "r2": unclearNoEvents, "h": unclearNoEvents}},
		{"a lone record and history whose events all differ",
			[]oldfixture.Binding{at("r", "", log(1)...), at("", "h", log(2)...)},
			map[string]string{"r": "", "h": "h"},
			map[string]string{"r": unclearNoEvents, "h": unclearNoEvents}},
		{"two of each, with nothing in any log",
			[]oldfixture.Binding{at("r1", "h1"), at("r2", "h2")},
			map[string]string{"r1": "", "r2": "", "h1": "h1", "h2": "h2"},
			map[string]string{"r1": unclearNoEvents, "r2": unclearNoEvents, "h1": unclearNoEvents, "h2": unclearNoEvents}},
		{"one of each, with nothing in either log",
			[]oldfixture.Binding{at("r", "h")}, map[string]string{"r": "h"}, map[string]string{}},
		{"a history whose events were never written",
			[]oldfixture.Binding{at("r", "", log(1)...), at("", "h")}, map[string]string{"r": "h"}, map[string]string{}},
		{"one shared event of many",
			[]oldfixture.Binding{at("r", "", log(1, 2, 3)...), at("", "h", log(1)[0], oldfixture.Event{Round: 9, Kind: "x", Direction: "to_runner"})},
			map[string]string{"r": "h"}, map[string]string{}},
		{"each has a best of its own",
			[]oldfixture.Binding{at("r1", "h1", log(1)...), at("r2", "h2", log(2, 3)...)},
			map[string]string{"r1": "h1", "r2": "h2"}, map[string]string{}},
		{"one event where the history has it twice",
			[]oldfixture.Binding{at("r1", "", note), at("r2", "h", note, note)},
			map[string]string{"r1": "", "r2": "h"}, map[string]string{"r1": unclearOther}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := matchAll(t, specOf(t, tc.bindings...))
			histories, unclear := map[string]string{}, map[string]string{}
			for id, m := range got {
				histories[id] = m.historyID()
				if m.Unclear != "" {
					unclear[id] = m.Unclear
				}
			}
			if !reflect.DeepEqual(histories, tc.want) {
				t.Errorf("histories = %v, want %v", histories, tc.want)
			}
			if !reflect.DeepEqual(unclear, tc.unclear) {
				t.Errorf("unclear = %v, want %v", unclear, tc.unclear)
			}
		})
	}
}

// The rows of a log come in the order they were written to the file, which need
// not be the order of their numbers.
func TestLogsAreInTheOrderOfTheirNumbers(t *testing.T) {
	b := at("r", "h", oldfixture.Log(1, 2, 3)...)
	b.Rounds = []int{1, 2, 3}
	s := specOf(t, b)
	slices.Reverse(s.Shared)
	old, err := build(t, s).bindings(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	numbers := func(events []oldEvent) (out []int) {
		for _, e := range events {
			out = append(out, e.Seq)
		}
		return out
	}
	if got := numbers(old.Records[0].Events); !slices.Equal(got, []int{1, 2, 3, 4, 5, 6}) {
		t.Errorf("the record's log is in the order %v", got)
	}
	if got := numbers(old.Histories[0].Events); !slices.Equal(got, []int{0, 1, 2, 3, 4, 5}) {
		t.Errorf("the history's log is in the order %v", got)
	}
	if got := old.Histories[0].Rounds; !slices.Equal(got, []int{1, 2, 3}) {
		t.Errorf("the rounds are in the order %v", got)
	}
	all, err := matchBindings(old)
	if err != nil {
		t.Fatal(err)
	}
	merged, err := all[0].wholeLogs(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got := pairText(merged.Events); got != "1:1-0, 2:2-1, 3:3-2, 4:4-3, 5:5-4, 6:6-5" {
		t.Errorf("merged as %s", got)
	}
}

// Machine, name and creation time must all agree; the ids never do.
func TestMatchBindingsNeedsTheSameMachineNameAndTime(t *testing.T) {
	for name, change := range map[string]func(*oldfixture.Binding){
		"another machine": func(b *oldfixture.Binding) { b.Machine = oldfixture.Other },
		"another name":    func(b *oldfixture.Binding) { b.Name = "m" },
		"another time":    func(b *oldfixture.Binding) { b.Created = b.Created.Add(time.Millisecond) },
	} {
		h := at("", "h", oldfixture.Log(1)...)
		change(&h)
		got := matchAll(t, specOf(t, at("r", "", oldfixture.Log(1)...), h))
		if len(got) != 2 || got["r"].historyID() != "" || got["r"].Unclear != "" {
			t.Errorf("%s: %v", name, got["r"])
		}
	}

	// A row with no machine is this machine's, and one instant has many texts.
	r, h := at("r", "", oldfixture.Log(1)...), at("", "h", oldfixture.Log(1)...)
	r.Machine = ""
	h.History = fields{"created_at": "2026-10-01T11:00:00.000+02:00"}
	if got := matchAll(t, specOf(t, r, h)); got["r"].historyID() != "h" {
		t.Errorf("one binding of this machine became %d", len(got))
	}
}

// A finished binding left the live list when it was archived, or at its last
// event, however the rows are ordered.
func TestRemovedAt(t *testing.T) {
	log := []oldfixture.Event{
		{Round: 1, After: 2 * time.Hour, Kind: "report", Direction: "to_planner"},
		{Round: 1, After: time.Hour, Kind: "prompt", Direction: "to_runner"},
	}
	archived := at("", "h", log...)
	archived.History = fields{"archived_at": "2026-12-01T00:00:00.000Z"}
	for name, tc := range map[string]struct {
		binding oldfixture.Binding
		want    string
	}{
		"archived":   {archived, "2026-12-01T00:00:00.000Z"},
		"last event": {at("", "h", log...), oldfixture.Stored(oldfixture.Start.Add(2 * time.Hour))},
		"no event":   {at("", "h"), oldfixture.Stored(oldfixture.Start)},
	} {
		if got := matchAll(t, specOf(t, tc.binding))["h"].RemovedAt; got != tc.want {
			t.Errorf("%s: removed at %s, want %s", name, got, tc.want)
		}
	}
}

func TestLaterOf(t *testing.T) {
	const early, late = "2026-01-01T00:00:00Z", "2026-01-01T01:30:00+01:00"
	for _, tc := range []struct{ a, b, want string }{
		{early, late, late}, {late, early, late}, {"", early, early}, {early, "", early}, {early, "soon", early}, {"soon", early, early}, {"", "soon", "soon"},
	} {
		if got := laterOf(tc.a, tc.b); got != tc.want {
			t.Errorf("laterOf(%q, %q) = %q, want %q", tc.a, tc.b, got, tc.want)
		}
	}
}

// What the history's row says and its record does not must be kept, and what
// both say must not be reported as a difference.
func TestHistoryOnlyKeepsWhatTheRecordLacks(t *testing.T) {
	b := at("r", "h", oldfixture.Log(1)...)
	b.Record = fields{"record_json": `{"worktree":"/wt","branch":"b1","base":"abc","tier":"deep","gate":"make check","planner_id":"mm",` +
		`"forked_at_round":3,"feature":"","builder":{"mode":"headless","server":"zen"}}`}
	b.History = fields{"worktree": "/wt", "branch": "b2", "base_commit": "abc", "tier": nil, "gate": "make check", "mastermind_id": "mm",
		"forked_from_round": 3, "feature": nil, "server": "zen", "repo_id": "repo-1", "forked_from_binding_id": "his-0"}
	want := fields{"id": "h", "branch": "b2", "tier": nil, "repo_id": "repo-1", "forked_from_binding_id": "his-0", "ingest_source": "live"}
	if got := matchAll(t, specOf(t, b))["r"].HistoryOnly; !reflect.DeepEqual(got, want) {
		t.Errorf("kept %v, want %v", got, want)
	}

	// The column names a mode even for a record that names none.
	b.Record = fields{"record_json": `{"builder":"x"}`}
	b.History = fields{"builder_mode": "pane"}
	if got := matchAll(t, specOf(t, b))["r"].HistoryOnly; len(got) != 2 || got["id"] != "h" || got["ingest_source"] != "live" {
		t.Errorf("kept %v of a history that says no more than its record", got)
	}
}

// Every history column is compared or kept: one that is neither would be lost.
func TestHistoryOnlyKnowsEveryColumn(t *testing.T) {
	table, _ := oldTableNamed("binding")
	for _, col := range slices.Sorted(func(yield func(string) bool) {
		for col := range historyFields {
			if !yield(col) {
				return
			}
		}
	}) {
		if table.index(col) < 0 {
			t.Errorf("historyFields names %s, which binding does not have", col)
		}
	}
	b := at("r", "h", oldfixture.Log(1)...)
	b.History = fields{}
	for _, col := range table.cols {
		if _, compared := historyFields[col]; !compared && col != "id" {
			b.History[col] = "said " + col
		}
	}
	got := matchAll(t, specOf(t, b))["r"].HistoryOnly
	for col, said := range b.History {
		if got[col] != said {
			t.Errorf("%s = %v, want %v", col, got[col], said)
		}
	}
}

func TestARecordThatIsNoJSONStopsTheMatch(t *testing.T) {
	b := at("r", "h", oldfixture.Log(1)...)
	b.Record = fields{"record_json": `{"a":1,"a":2}`}
	old, err := build(t, specOf(t, b)).bindings(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := matchBindings(old); !errors.Is(err, errOldValue) || !strings.Contains(err.Error(), `"r"`) {
		t.Errorf("err = %v, want %v naming r", err, errOldValue)
	}
}

// Rows whose parent is gone are told, and never dropped in silence.
func TestOrphansAreReported(t *testing.T) {
	old, err := build(t, oldfixture.Spec{Shared: []oldfixture.Row{
		{Table: "binding_event", Values: fields{"record_id": "lost", "seq": 1}},
		{Table: "round", Values: fields{"id": "x", "binding_id": "lost", "number": 1}},
		{Table: "event", Values: fields{"id": "y", "binding_id": "lost", "entry_json": "{}"}},
	}}).bindings(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := []oldOrphan{{"binding_event", `["lost",1]`, "lost"}, {"round", `["x"]`, "lost"}, {"event", `["y"]`, "lost"}}
	if !slices.Equal(old.Orphans, want) {
		t.Errorf("orphans = %v, want %v", old.Orphans, want)
	}
}

func TestBindingsOfAClosedFileFail(t *testing.T) {
	r := build(t, oldfixture.Zen(t))
	_ = r.shared.pool.Close()
	if _, err := r.bindings(context.Background()); err == nil {
		t.Error("bindings were read from a closed file")
	}
}

func TestARowWithAWrongTypeStopsTheRead(t *testing.T) {
	for table, values := range map[string]fields{
		"binding_record": {"id": nil},
		"binding_event":  {"record_id": "r", "seq": 1, "round": "one"},
		"binding":        {"id": nil},
		"round":          {"id": "x", "binding_id": "h", "number": "one"},
		"event":          {"id": "y", "binding_id": "h", "seq": "one"},
	} {
		r := build(t, oldfixture.Spec{Shared: []oldfixture.Row{{Table: table, Values: values}}})
		if _, err := r.bindings(context.Background()); !errors.Is(err, errOldValue) || !strings.Contains(err.Error(), table+" ") {
			t.Errorf("%s: err = %v", table, err)
		}
	}
}

// A round the log shows and no row has is made later from the log, so each is
// named once; entry 0 is of no round.
func TestMissingRounds(t *testing.T) {
	log := []oldEvent{{Round: 3}, {Round: 0}, {Round: 1}, {Round: 3}, {Round: 2}}
	if got := missingRounds(log, []int{2}); !slices.Equal(got, []int{1, 3}) {
		t.Errorf("missing = %v, want [1 3]", got)
	}
}

func TestHistoryRoundIsTheEntrys(t *testing.T) {
	for _, tc := range []struct {
		entry  string
		linked int
		want   int
	}{{`{"round":4}`, 0, 4}, {`{"round":0}`, 2, 0}, {`{}`, 2, 2}, {`{`, 2, 2}} {
		if got := historyRound(tc.entry, tc.linked); got != tc.want {
			t.Errorf("historyRound(%s, %d) = %d, want %d", tc.entry, tc.linked, got, tc.want)
		}
	}
}

func TestInstant(t *testing.T) {
	if instant("2026-10-01T09:00:00.000Z") != instant("2026-10-01T11:00:00+02:00") {
		t.Error("one instant in two zones is two")
	}
	if instant("2026-10-01T09:00:00.0004Z") != instant("2026-10-01T09:00:00.000Z") {
		t.Error("what the column's millisecond cut off makes another instant")
	}
	if instant("2026-10-01T09:00:00.001Z") == instant("2026-10-01T09:00:00.000Z") || instant("soon") == instant("later") {
		t.Error("two times are one")
	}
	if instant("1790845200000") == instant("2026-10-01T09:00:00.000Z") {
		t.Error(fmt.Sprint("a text of digits passes for a time: ", instant("1790845200000")))
	}
}
