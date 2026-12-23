package convert

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/convert/oldfixture"
	"github.com/fuad-daoud/relevo/internal/proc"
)

// startOf is when this process began.
func startOf(t *testing.T) time.Time {
	t.Helper()
	began, err := proc.StartTime(context.Background(), os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	return began
}

// working is a binding whose round 2 was sent and has no report, with record on top of its
// record.
func working(t *testing.T, record fieldz, more ...func(*oldfixture.Binding)) []oldfixture.Row {
	t.Helper()
	doc := fieldz{"name": "busy", "cwd": "/w/busy", "round": 2, "state": "active", "runner": fieldz{"kind": "claude", "mode": "headless"}}
	for key, value := range record {
		doc[key] = value
	}
	b := oldfixture.Binding{Name: "busy", Machine: oldfixture.Self, Created: oldfixture.Start, RecordID: "rec-busy", HistoryID: "his-busy",
		Events: append(oldfixture.Log(1), oldfixture.Event{Round: 2, After: 2 * time.Hour, Kind: "prompt", Direction: "to_runner"}),
		Rounds: []int{1, 2}, Record: fieldz{"record_json": jsonText(t, doc)}}
	for _, change := range more {
		change(&b)
	}
	return b.Rows(t)
}

func TestRunningRoundsAreNamed(t *testing.T) {
	alive := fieldz{"pid": os.Getpid(), "started_at": startOf(t).Unix()}
	gone := fieldz{"pid": os.Getpid(), "started_at": startOf(t).Add(-time.Hour).Unix()}
	mode := func(p fieldz, mode string) fieldz {
		out := fieldz{"mode": mode}
		for key, value := range p {
			out[key] = value
		}
		return out
	}
	reported := func(b *oldfixture.Binding) {
		b.Events = append(b.Events, oldfixture.Event{Round: 2, After: 3 * time.Hour, Kind: "report", Direction: "to_planner"})
	}
	chain := func(status, server, origin string) []oldfixture.Row {
		return []oldfixture.Row{row("chains", fieldz{"id": "ch-1", "origin": origin, "name": "big", "status": status, "server": server,
			"created_at": later(0), "updated_at": later(0)})}
	}
	const round = "busy round 2"
	for name, tc := range map[string]struct {
		rows []oldfixture.Row
		// atWork and alone are what is named while the old daemon runs, and while none does.
		atWork, alone string
	}{
		"a runner that is alive":            {working(t, fieldz{"runner": mode(alive, "headless")}), round, round},
		"under the older key":               {working(t, fieldz{"runner": nil, "builder": mode(alive, "headless")}), round, round},
		"a runner that is gone":             {working(t, fieldz{"runner": mode(gone, "headless")}), round, ""},
		"no process yet":                    {working(t, nil), round, ""},
		"a round with its report":           {working(t, nil, reported), "", ""},
		"a runner after its report":         {working(t, fieldz{"runner": mode(alive, "headless")}, reported), round, round},
		"a gate":                            {working(t, fieldz{"gate_run": alive}, reported), round, round},
		"a gate that is gone":               {working(t, fieldz{"gate_run": gone}, reported), round, ""},
		"a check":                           {working(t, fieldz{"check_run": alive}, reported), round, round},
		"a check with its result":           {working(t, fieldz{"check_run": fieldz{"pid": os.Getpid(), "started_at": startOf(t).Unix(), "result": "ok"}}, reported), "", ""},
		"a consult":                         {working(t, fieldz{"consults": []fieldz{{"state": "running", "endpoint": alive}}}, reported), round, round},
		"a consult that starts":             {working(t, fieldz{"consults": []fieldz{{"state": "spawning", "endpoint": fieldz{}}}}, reported), round, ""},
		"a consult that ended":              {working(t, fieldz{"consults": []fieldz{{"state": "done", "endpoint": alive}}}, reported), "", ""},
		"a round for a person":              {working(t, fieldz{"state": "needs_you"}), "", ""},
		"a finished binding":                {working(t, fieldz{"state": "done", "runner": mode(alive, "headless")}), "", ""},
		"an archived binding":               {working(t, fieldz{"runner": mode(alive, "headless")}, func(b *oldfixture.Binding) { b.Archived = later(0) }), "", ""},
		"another machine's":                 {working(t, fieldz{"runner": mode(alive, "headless")}, func(b *oldfixture.Binding) { b.Machine = oldfixture.Other }), "", ""},
		"on a server":                       {working(t, fieldz{"runner": fieldz{"mode": "remote", "server": "home"}}), round + " on home", round + " on home"},
		"on a server, with its report":      {working(t, fieldz{"runner": fieldz{"mode": "remote", "server": "home"}}, reported), "", ""},
		"on a server, waiting for a person": {working(t, fieldz{"state": "needs_you", "runner": fieldz{"mode": "remote", "server": "home"}}), "", ""},
		"a reminder is no round": {working(t, nil, func(b *oldfixture.Binding) {
			b.Events[2].JSON = `{"round":2,"kind":"prompt","direction":"to_runner","note":"nudge"}`
		}), "", ""},
		"the older words for a round": {working(t, nil, func(b *oldfixture.Binding) { b.Events[2].Kind, b.Events[2].Direction = "plan", "to_builder" }), round, ""},
		"a chain":                     {chain("running", "", oldfixture.Self), "chain big", ""},
		"a chain on a server":         {chain("running", "home", oldfixture.Self), "chain big", "chain big"},
		"a chain that is over":        {chain("done", "home", oldfixture.Self), "", ""},
		"a chain of another machine":  {chain("running", "home", oldfixture.Other), "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			old := mustOpen(t, fixture(t, oldfixture.Spec{Shared: tc.rows}))
			for _, atWork := range []bool{true, false} {
				want := tc.alone
				if atWork {
					want = tc.atWork
				}
				got, err := Options{}.running(context.Background(), old, atWork)
				if err != nil || strings.Join(got, "|") != want {
					t.Errorf("with the old daemon %v: %q, %v, want %q", atWork, got, err, want)
				}
			}
		})
	}
}

func TestARunningRoundChangesNothing(t *testing.T) {
	s := everything(t)
	s.Shared = append(s.Shared, working(t, fieldz{"runner": fieldz{"mode": "headless", "pid": os.Getpid(), "started_at": startOf(t).Unix()}},
		func(b *oldfixture.Binding) { b.Owner = clientOwner(t) })...)
	requireRefused(t, quick(stateRoot(t, s)), "still running: busy round 2 of a client;", "v0.27.3")
}

func TestManyNamesStayOneSentence(t *testing.T) {
	if got := some(strings.Split("a b c d e f g", " ")); got != "a, b, c, d, e and 2 more" {
		t.Error(got)
	}
	if got := some([]string{"a", "b"}); got != "a, b" {
		t.Error(got)
	}
}

func TestARecordThatCannotBeReadIsAnError(t *testing.T) {
	rows := working(t, nil, func(b *oldfixture.Binding) { b.Record["record_json"] = "{" })
	if _, err := (Options{}).running(context.Background(), mustOpen(t, fixture(t, oldfixture.Spec{Shared: rows})), false); err == nil ||
		!strings.Contains(err.Error(), "busy") {
		t.Errorf("running = %v", err)
	}
}
