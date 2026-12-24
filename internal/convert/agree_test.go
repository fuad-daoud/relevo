package convert

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/convert/oldfixture"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/db/dbtest"
)

// Where the two halves of a conversion have a rule each for one thing, they must come to
// one answer: a difference between them stops an owner whose data is in order.

// boundIn is a record of this machine that names its repository.
func boundIn(t *testing.T, id string, hour int, url, dir string) oldfixture.Binding {
	t.Helper()
	return oldfixture.Binding{Name: id, Machine: oldfixture.Self, Created: oldfixture.Start.Add(time.Duration(hour) * time.Hour), RecordID: id, Events: oldfixture.Log(1),
		Record: fieldz{"record_json": jsonText(t, fieldz{"name": id, "state": "active", "cwd": "/w/" + id, "round": 1, "runner": fieldz{"kind": "claude"},
			"repo_ref": fieldz{"origin_url": url, "common_dir": dir}})}}
}

func boundRows(t *testing.T, all ...oldfixture.Binding) (rows []oldfixture.Row) {
	t.Helper()
	for _, b := range all {
		rows = append(rows, b.Rows(t)...)
	}
	return rows
}

// projectsOf shows which URL each directory and each binding got.
func projectsOf(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, r := range all(t, db.SharedPath(dir), `SELECT common_dir AS name, COALESCE(origin_url, 'none') AS url FROM project_dir JOIN project ON project_id = id
		UNION ALL SELECT id, COALESCE(project_url, 'none') FROM binding`) {
		out[r.text("name")] = r.text("url")
	}
	return out
}

// A directory belongs to one repository, whatever names it and in whatever order that is
// read.
func TestWhichRepositoryADirectoryIsOf(t *testing.T) {
	const a, b = "https://example.com/a.git", "https://example.com/b.git"
	repo := func(id, machine, url, dir string, hour int) oldfixture.Row {
		values := fieldz{"id": id, "common_dir": dir, "origin": machine, "first_seen": later(time.Duration(hour) * time.Hour)}
		if url != "" {
			values["origin_url"] = url
		}
		return row("repo", values)
	}
	served := boundIn(t, "r1", 1, "", "")
	served.Owner, served.HistoryID, served.Rounds = clientOwner(t), "h1", []int{1}
	served.Record = fieldz{"record_json": jsonText(t, fieldz{"name": "r1", "state": "active", "cwd": "/srv", "round": 1, "serve": fieldz{"bare_repo": "/srv/bare.git"}})}
	served.History = fieldz{"repo_id": "repo-a"}
	elsewhere := boundIn(t, "r1", 1, "", "/a/.git")
	elsewhere.Machine = oldfixture.Other
	for name, tc := range map[string]struct {
		rows []oldfixture.Row
		want map[string]string
	}{
		"two clones, one with a row": {append(boundRows(t, boundIn(t, "r1", 1, a, "/a/.git"), boundIn(t, "r2", 2, a, "/b/.git")), repo("repo-a", oldfixture.Self, a, "/a/.git", 1)),
			map[string]string{"/a/.git": a, "/b/.git": a, "r1": a, "r2": a}},
		"two clones without a row": {boundRows(t, boundIn(t, "r1", 1, a, "/a/.git"), boundIn(t, "r2", 2, a, "/b/.git")),
			map[string]string{"/a/.git": a, "/b/.git": a, "r1": a, "r2": a}},
		"bound before it had a remote": {boundRows(t, boundIn(t, "r1", 1, "", "/a/.git"), boundIn(t, "r2", 2, a, "/a/.git")),
			map[string]string{"/a/.git": a, "r1": a, "r2": a}},
		"bound before it had a remote, and read later": {boundRows(t, boundIn(t, "r2", 2, a, "/a/.git"), boundIn(t, "r3", 1, "", "/a/.git")),
			map[string]string{"/a/.git": a, "r2": a, "r3": a}},
		"bound after its remote went away": {boundRows(t, boundIn(t, "r1", 1, a, "/a/.git"), boundIn(t, "r2", 2, "", "/a/.git")),
			map[string]string{"/a/.git": a, "r1": a, "r2": a}},
		"another remote later": {boundRows(t, boundIn(t, "r1", 1, a, "/a/.git"), boundIn(t, "r2", 2, b, "/a/.git"), boundIn(t, "r3", 3, "", "/a/.git")),
			map[string]string{"/a/.git": b, "r1": a, "r2": b, "r3": b}},
		"another remote later, and read first": {boundRows(t, boundIn(t, "r0", 3, "", "/a/.git"), boundIn(t, "r1", 2, b, "/a/.git"), boundIn(t, "r2", 1, a, "/a/.git")),
			map[string]string{"/a/.git": b, "r0": b, "r1": b, "r2": a}},
		"two remotes at one time": {boundRows(t, boundIn(t, "r1", 1, b, "/a/.git"), boundIn(t, "r2", 1, a, "/a/.git")),
			map[string]string{"/a/.git": a, "r1": b, "r2": a}},
		"two remotes at one time, the other way round": {boundRows(t, boundIn(t, "r1", 1, a, "/a/.git"), boundIn(t, "r2", 1, b, "/a/.git")),
			map[string]string{"/a/.git": a, "r1": a, "r2": b}},
		"a row stands before the records": {append(boundRows(t, boundIn(t, "r1", 5, b, "/a/.git"), boundIn(t, "r2", 6, "", "/a/.git")), repo("repo-a", oldfixture.Self, a, "/a/.git", 1)),
			map[string]string{"/a/.git": a, "r1": b, "r2": a}},
		"a row without a remote, which has the answer": {append(boundRows(t, boundIn(t, "r1", 5, b, "/a/.git"), boundIn(t, "r2", 6, "", "/a/.git")), repo("repo-a", oldfixture.Self, "", "/a/.git", 1)),
			map[string]string{"/a/.git": "none", "r1": b, "r2": "none"}},
		"two rows seen at one time": {append(boundRows(t, boundIn(t, "r1", 1, "", "/a/.git")), repo("repo-b", "", b, "/a/.git", 1), repo("repo-a", oldfixture.Self, a, "/a/.git", 1)),
			map[string]string{"/a/.git": a, "r1": a}},
		"two rows seen at one time, the other way round": {append(boundRows(t, boundIn(t, "r1", 1, "", "/a/.git")), repo("repo-a", oldfixture.Self, a, "/a/.git", 1), repo("repo-b", "", b, "/a/.git", 1)),
			map[string]string{"/a/.git": a, "r1": a}},
		// The other machine's row has the same URL and is older. When this machine saw its
		// own directory is what counts.
		"a row of another machine that was earlier": {append(boundRows(t, boundIn(t, "r1", 1, "", "/a/.git")), repo("repo-b", oldfixture.Other, b, "/o/.git", 0),
			repo("repo-b2", "", b, "/a/.git", 5), repo("repo-a", oldfixture.Self, a, "/a/.git", 3)),
			map[string]string{"/a/.git": b, "r1": b}},
		"a directory of another machine": {append(boundRows(t, elsewhere), repo("repo-a", oldfixture.Self, a, "/a/.git", 1)),
			map[string]string{"/a/.git": a, "r1": "none"}},
		"a server's bare one, and the history's": {append(boundRows(t, served), repo("repo-a", oldfixture.Self, a, "/a/.git", 1)),
			map[string]string{"/a/.git": a, "/srv/bare.git": "none", "r1": a}},
	} {
		t.Run(name, func(t *testing.T) {
			dir, _ := mustConvert(t, fixture(t, oldfixture.Spec{Shared: tc.rows}))
			if got := projectsOf(t, dir); !maps.Equal(got, tc.want) {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}
}

// The old version had two rows for one repository where one clone has a login in its remote. They
// become one, with the directories, the bindings and the answer of both, and nothing in the
// store that leaves this machine has the login. The comparison finds nothing missing.
func TestARemoteWithALoginIsTheSameRepository(t *testing.T) {
	const plain, login = "https://example.com/a/x", "https://me:tok@example.com/a/x"
	repo := func(id, url, dir string, answers fieldz) oldfixture.Row {
		values := fieldz{"id": id, "common_dir": dir, "origin": oldfixture.Self, "first_seen": later(time.Hour), "origin_url": url}
		maps.Copy(values, answers)
		return row("repo", values)
	}
	stamp := func(url, n string) oldfixture.Row {
		return row("config_write_stamp", fieldz{"key": "consent/" + url, "stamp": n})
	}
	yes := fieldz{"mastermind_consent": "yes", "consent_at": later(2 * time.Hour)}
	no := fieldz{"mastermind_consent": "no", "consent_at": later(3 * time.Hour)}
	bound := boundRows(t, boundIn(t, "r1", 1, login, "/a/.git"), boundIn(t, "r2", 2, plain, "/b/.git"), boundIn(t, "r3", 3, login, "/c/.git"))
	for name, tc := range map[string]struct {
		rows    []oldfixture.Row
		consent any
		stamp   string
	}{
		"the answer is under the login":     {[]oldfixture.Row{repo("repo-1", login, "/a/.git", yes), repo("repo-2", plain, "/b/.git", nil), stamp(login, "7")}, "yes", "7"},
		"the answer is under the plain one": {[]oldfixture.Row{repo("repo-1", login, "/a/.git", nil), repo("repo-2", plain, "/b/.git", yes), stamp(plain, "7")}, "yes", "7"},
		"the later of two answers":          {[]oldfixture.Row{repo("repo-1", login, "/a/.git", yes), repo("repo-2", plain, "/b/.git", no), stamp(login, "7"), stamp(plain, "8")}, "no", "8"},
		"an answer that was taken back":     {[]oldfixture.Row{stamp(login, "7")}, nil, "7"},
	} {
		t.Run(name, func(t *testing.T) {
			dir, _ := mustConvert(t, fixture(t, oldfixture.Spec{Shared: append(slices.Clone(bound), tc.rows...)}))
			want := map[string]string{"/a/.git": plain, "/b/.git": plain, "/c/.git": plain, "r1": plain, "r2": plain, "r3": plain}
			if got := projectsOf(t, dir); !maps.Equal(got, want) {
				t.Errorf("got %v, want %v", got, want)
			}
			got := one(t, db.SharedPath(dir), `SELECT id, consent, CAST(stamp AS TEXT) AS stamp FROM project`)
			if got["id"] != db.ProjectID("", plain, "") || got["consent"] != tc.consent || got["stamp"] != tc.stamp {
				t.Errorf("the project is %v, want the answer %v with the stamp %s", got, tc.consent, tc.stamp)
			}
			d, err := db.Open(dir, db.Options{Machine: oldfixture.Self})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = d.Close() }() // it was only read, but for the list
			if _, err := d.ListOpen(clock()); err != nil {
				t.Fatal(err)
			}
			for _, e := range dbtest.Entries(t, d) {
				if strings.Contains(string(e.Value), "me:tok") {
					t.Errorf("entry %s %s has the login: %s", e.Kind, e.Key, e.Value)
				}
			}
		})
	}
}

// A repository only bindings name was first seen with the first of them, and belongs to
// this machine when one of them is here.
func TestARepositoryOnlyBindingsNameIsAsOldAsTheFirst(t *testing.T) {
	there := boundIn(t, "r1", 2, gitURL, "/o/.git")
	there.Machine = oldfixture.Other
	dir, _ := mustConvert(t, fixture(t, oldfixture.Spec{Shared: boundRows(t, there, boundIn(t, "r2", 3, gitURL, "/a/.git"), boundIn(t, "r3", 1, gitURL, "/b/.git"))}))
	if got := one(t, db.SharedPath(dir), `SELECT * FROM project`); got["first_seen"] != later(time.Hour) || got["machine"] != oldfixture.Self {
		t.Errorf("the project is %v", got)
	}
}

// The old version renamed a direction and reads the old word as the new one, so the two
// logs of a binding can have a word each for one entry.
func TestTheOldWordForADirection(t *testing.T) {
	for _, words := range [][2]string{{"to_builder", "to_runner"}, {"to_runner", "to_builder"}, {"to_builder", "to_builder"}, {"to_runner", "to_runner"}} {
		for _, inEntry := range []bool{true, false} {
			t.Run(fmt.Sprint(words, inEntry), func(t *testing.T) {
				b := oldfixture.Binding{Name: "r", Machine: oldfixture.Self, Created: oldfixture.Start, RecordID: "r", HistoryID: "h", Rounds: []int{1}, Events: oldfixture.Log(1)}
				rows := b.Rows(t)
				for _, r := range rows {
					word := map[string]string{"binding_event": words[0], "event": words[1]}[r.Table]
					if word == "" || r.Values["direction"] != "to_runner" {
						continue
					}
					r.Values["direction"] = word
					if inEntry {
						r.Values["entry_json"] = strings.Replace(r.Values["entry_json"].(string), "to_runner", word, 1)
					}
				}
				dir, rep := mustConvert(t, fixture(t, oldfixture.Spec{Shared: rows}))
				if n := rep.Counts["events"]; n != 2 || rep.Counts["bindings"] != 1 {
					t.Errorf("made %d events of %d bindings", n, rep.Counts["bindings"])
				}
				got := one(t, db.SharedPath(dir), `SELECT direction, COALESCE(old_entry, '') AS old FROM event WHERE seq = 1`)
				if got["direction"] != words[0] || (words[0] != words[1]) != strings.Contains(got.text("old"), words[1]) {
					t.Errorf("the live log said %s and the history %s, and the event is %v", words[0], words[1], got)
				}
			})
		}
	}
}

// An entry whose JSON names no round is of the round its row is linked to.
func TestAnEntryWithoutARoundIsOfTheOneItIsLinkedTo(t *testing.T) {
	b := oldfixture.Binding{Name: "r", Machine: oldfixture.Self, Created: oldfixture.Start, RecordID: "r", HistoryID: "h", Rounds: []int{1}, Events: oldfixture.Log(1)}
	for i := range b.Events {
		b.Events[i].JSON = fmt.Sprintf(`{"kind":%q}`, b.Events[i].Kind)
	}
	if _, rep := mustConvert(t, fixture(t, oldfixture.Spec{Shared: b.Rows(t)})); rep.Counts["bindings with a record and a history"] != 1 {
		t.Errorf("converted %v", rep.Counts)
	}
}

// A record's row and its document can disagree after a write that was cut off. The old
// version went by the document, and so does what a server still holds for its client.
func TestWhatAServerHoldsFollowsTheDocument(t *testing.T) {
	for name, tc := range map[string]struct {
		state string
		round int
		want  int64
	}{"at work on the second": {"active", 2, 1}, "done": {"done", 2, 2}, "at work on a third": {"active", 3, 2}} {
		t.Run(name, func(t *testing.T) {
			b := oldfixture.Binding{Name: "r", Owner: clientOwner(t), Machine: oldfixture.Self, Created: oldfixture.Start, RecordID: "r", HistoryID: "h", Rounds: []int{1, 2}, Events: oldfixture.Log(1, 2),
				Record: fieldz{"state": "active", "round": 1, "record_json": jsonText(t, fieldz{"name": "r", "state": tc.state, "round": tc.round, "cwd": "/w", "owner": clientOwner(t)})}}
			rows := b.Rows(t)
			for _, r := range rows {
				if r.Table == "round" {
					r.Values["closed_at"] = later(time.Hour)
				}
			}
			dir, _ := mustConvert(t, fixture(t, oldfixture.Spec{Shared: rows}))
			if got := one(t, db.SharedPath(dir), `SELECT COUNT(*) AS n FROM served_round`); got["n"] != tc.want {
				t.Errorf("%v rounds are held, want %d", got["n"], tc.want)
			}
		})
	}
}

// What was saved under any of the names a file may have had is not saved again.
func TestContentsUnderAnotherNameAreNotKeptTwice(t *testing.T) {
	artifact := func(text string) oldfixture.Row {
		return row("artifact", fieldz{"id": "ar", "round_id": "his-api-r2", "kind": "prompt", "text": text, "captured_at": later(0)})
	}
	for name, tc := range map[string]struct {
		saved map[string]string
		loose map[string]string
		more  oldfixture.Row
		want  map[string]string
	}{
		"the history's is the older name's": {map[string]string{"002-plan.md": "first", "002-prompt.md": "second"}, nil, artifact("first"), nil},
		"the history's is the newer name's": {map[string]string{"002-plan.md": "first", "002-prompt.md": "second"}, nil, artifact("second"), nil},
		"the history's is neither": {map[string]string{"002-plan.md": "first", "002-prompt.md": "second"}, nil, artifact("third"),
			map[string]string{"002-prompt.history.md": "third"}},
		"only the older name is there": {map[string]string{"002-plan.md": "first"}, nil, artifact("third"), map[string]string{"002-plan.history.md": "third"}},
		"the history's had to step aside for the older name": {map[string]string{"002-plan.md": "first", "002-prompt.md": "second"}, map[string]string{"002-plan.md": "third"}, artifact("third"),
			map[string]string{"002-plan.history.md": "third"}},
		"numbers that leave a gap": {map[string]string{"002-prompt.md": "first", "002-prompt.history.md": "second", "002-prompt.history10.md": "third"}, nil, artifact("third"), nil},
		"a name that ends as a clash does": {map[string]string{"002-a.history.md": "first"}, map[string]string{"002-a.history.md": "second"}, artifact("x"),
			map[string]string{"002-a.history.history.md": "second", "002-prompt.md": "x"}},
		"a stream that had to step aside": {map[string]string{"002-runner.jsonl": "first\n"}, map[string]string{"002-runner.jsonl": "second\n"},
			row("transcript", fieldz{"id": "tr", "owner_kind": "round", "owner_id": "his-api-r2", "record_json": "second"}), map[string]string{"002-runner.history.jsonl": "second\n"}},
		"contents under a name that only looks like a clash": {map[string]string{"002-a.history.md": "first"}, map[string]string{"002-a.md": "first"}, artifact("x"),
			map[string]string{"002-a.md": "first", "002-prompt.md": "x"}},
		"the history's under a name that only looks like a clash": {map[string]string{"002-plan.history.md": "first"}, nil, artifact("first"), map[string]string{"002-prompt.md": "first"}},
		// A row is a file of its own even where its name looks like a clash.
		"two rows with the same contents": {map[string]string{"002-a.md": "first", "002-a.history.md": "first"}, nil, artifact("x"), map[string]string{"002-prompt.md": "x"}},
	} {
		t.Run(name, func(t *testing.T) {
			s := oldfixture.Zen(t)
			want := map[string]string{}
			for _, name := range slices.Sorted(maps.Keys(tc.saved)) {
				body := tc.saved[name]
				s.Shared, want[name] = append(s.Shared, row("round_file", fieldz{"record_id": "rec-api", "name": name, "round": 2, "body": []byte(body)})), body
			}
			for name, body := range tc.loose {
				s.Loose["api/"+name] = []byte(body)
			}
			s.Shared = append(s.Shared, tc.more)
			maps.Copy(want, tc.want)
			dir, _ := mustConvert(t, fixture(t, s))
			got := map[string]string{}
			for _, r := range all(t, db.SharedPath(dir), `SELECT name, hash FROM round_file WHERE binding_id = 'rec-api' AND round = 2`) {
				got[r.text("name")] = r.text("hash")
			}
			for name, body := range want {
				if hash, _ := digestOf([]byte(body)); got[name] != hash {
					t.Errorf("%s does not hold %q", name, body)
				}
				delete(got, name)
			}
			if len(got) > 0 {
				t.Errorf("there is more: %v", slices.Sorted(maps.Keys(got)))
			}
		})
	}
}

// Contents under a name that looks like a clash do not stand for a file whose own name is
// nowhere.
func TestAFileWhoseNameIsGoneIsMissed(t *testing.T) {
	s := oldfixture.Zen(t)
	s.Shared = append(s.Shared, row("round_file", fieldz{"record_id": "rec-api", "name": "002-a.history.md", "round": 2, "body": []byte("first")}))
	s.Loose["api/002-a.md"] = []byte("first")
	_, rep, err := convertTo(t, fixture(t, s), nil, func(t testing.TB, dir string) {
		change(t, db.SharedPath(dir), `DELETE FROM round_file WHERE name = '002-a.md'`)
	})
	if err == nil || !strings.Contains(fmt.Sprint(rep.Differences), "002-a.md: is missing") {
		t.Errorf("convert = %v: %v", err, rep.Differences)
	}
}

// A live document puts all of its word about a remote round in place of the record's, so
// what only the record said of it has no place and is kept beside.
func TestARemoteRoundTheLiveDocumentReplaced(t *testing.T) {
	record := `{"name":"r","state":"active","cwd":"/w","round":1,"runner":{"kind":"claude","mode":"remote","server":"s",
		"remote_live":{"at":"2026-10-01T08:00:00Z","pid":7,"tail":["of before"]},"remote_status":"queued"}}`
	dir, _ := mustConvert(t, fixture(t, oldfixture.Spec{
		Shared: []oldfixture.Row{row("binding_record", fieldz{"id": "r", "name": "r", "state": "active", "round": 1, "cwd": "/w", "record_json": record, "created_at": later(0), "updated_at": later(0)})},
		Local:  []oldfixture.Row{row("kv", fieldz{"key": "live/r", "updated_at": later(0), "value_json": `{"stream_offset":3,"remote_live":{"at":"2026-10-01T09:00:00Z"}}`})}}))
	var old oldExtras
	if err := json.Unmarshal([]byte(one(t, db.SharedPath(dir), `SELECT old_row FROM binding`).text("old_row")), &old); err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(old.Document["runner.remote_live.pid"], old.Document["runner.remote_live.tail"]); got != "7 [of before]" {
		t.Errorf("of what the record said, %v is left", old.Document)
	}
}

// A live document that is silent about a remote round leaves the record's word standing,
// which then must not end up beside the document.
func TestARemoteRoundTheLiveDocumentLeftAlone(t *testing.T) {
	record := `{"name":"r","state":"active","cwd":"/w","round":1,"runner":{"kind":"claude","remote_live":{"at":"2026-10-01T08:00:00Z","pid":7}}}`
	root := fixture(t, oldfixture.Spec{
		Shared: []oldfixture.Row{row("binding_record", fieldz{"id": "r", "name": "r", "state": "active", "round": 1, "cwd": "/w", "record_json": record, "created_at": later(0), "updated_at": later(0)})},
		Local:  []oldfixture.Row{row("kv", fieldz{"key": "live/r", "updated_at": later(0), "value_json": `{"stream_offset":3}`})}})
	_, rep, err := convertTo(t, root, nil, func(t testing.TB, dir string) {
		change(t, db.PrivatePath(dir), `UPDATE live SET doc = json_remove(doc, '$.remote_live.pid') WHERE doc ->> '$.remote_live.pid' = 7`)
		change(t, db.SharedPath(dir), `UPDATE binding SET old_row = json_set(COALESCE(old_row, '{}'), '$.record_json', json_object('runner.remote_live.pid', 7))`)
	})
	if err == nil || !strings.Contains(fmt.Sprint(rep.Differences), "is set aside although") {
		t.Errorf("convert = %v: %v", err, rep.Differences)
	}
}

// A binding only the history knows ended when it was archived, at its last event, or
// when it was made. Every store keeps a time to the millisecond, its document too.
func TestAFinishedBindingIsAsExactAsItsColumns(t *testing.T) {
	const exact, kept = "2026-10-01T11:00:00.0016+02:00", "2026-10-01T09:00:00.001Z"
	for name, tc := range map[string]struct {
		history oldfixture.Binding
		event   any
	}{
		"archived":   {oldfixture.Binding{History: fields{"archived_at": exact}}, nil},
		"last event": {oldfixture.Binding{Events: oldfixture.Log(1)[:1]}, exact},
		"made":       {oldfixture.Binding{History: fields{"created_at": exact}}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			b := tc.history
			b.Name, b.Machine, b.Created, b.HistoryID = "h", oldfixture.Self, oldfixture.Start, "h"
			rows := b.Rows(t)
			for _, r := range rows {
				if r.Table == "event" {
					r.Values["ts"] = tc.event
				}
			}
			dir, _ := mustConvert(t, fixture(t, oldfixture.Spec{Shared: rows}))
			got := one(t, db.SharedPath(dir), `SELECT removed_at, doc ->> '$.updated_at' AS said FROM binding WHERE id = 'h'`)
			if got["removed_at"] != kept || got["said"] != kept {
				t.Errorf("it ended %v and its document says %v, want %s", got["removed_at"], got["said"], kept)
			}
		})
	}
}

// A machine that is paired later hears only of what the list of another one tells. A server has
// no list for it, so what a server made is told by this machine. What another machine made that
// one tells itself, and a repository without a remote stays its server's.
func TestWhatAServerMadeIsToldByThisMachine(t *testing.T) {
	const server, urlOfServer, urlOfOther = "01JSERVER00000000000000000", "https://example.com/a/served", "https://example.com/a/other"
	served, there := boundIn(t, "r1", 1, "", "/srv/a.git"), boundIn(t, "r2", 2, "", "/o/.git")
	served.Machine, served.Record["owner"], there.Machine = server, "SHA256:client", oldfixture.Other
	repo := func(id, machine, url, dir string) oldfixture.Row {
		return row("repo", fieldz{"id": id, "common_dir": dir, "origin": machine, "first_seen": later(time.Hour), "origin_url": url})
	}
	edit := func(key, machine string) oldfixture.Row {
		return row("shared_applied", fieldz{"doc": "config", "key": key, "origin": machine, "stamp": "117000000000000009"})
	}
	dir, _ := mustConvert(t, fixture(t, oldfixture.Spec{Shared: append(boundRows(t, served, there),
		repo("repo-1", server, urlOfServer, "/srv/b.git"), repo("repo-2", oldfixture.Other, urlOfOther, "/o/b/.git"),
		row("config_doc", fieldz{"name": "policy", "body": `{"max_rounds":3}`, "updated_at": later(0)}),
		row("config_doc", fieldz{"name": "candidates", "body": `[{"name":"sonnet","harness":"claude","provider":"anthropic","model":"m"}]`, "updated_at": later(0)}),
		edit("policy", server), edit("servers/gone", server), edit("candidates/sonnet", oldfixture.Other))}))

	d, err := db.Open(dir, db.Options{Machine: oldfixture.Self})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }() // it was only read, but for the list
	if _, err := d.ListOpen(clock()); err != nil {
		t.Fatal(err)
	}
	told := map[string]bool{}
	for _, e := range dbtest.Entries(t, d) {
		told[string(e.Kind)+" "+e.Key] = true
	}
	for what, want := range map[string]bool{
		"setting policy": true, "setting servers/gone": true, "setting candidates/sonnet": false,
		"project " + db.ProjectID("", urlOfServer, ""): true, "project " + db.ProjectID("", urlOfOther, ""): false,
		"project " + db.ProjectID(server, "", "/srv/a.git"): false,
	} {
		if told[what] != want {
			t.Errorf("%s is told: %t, want %t", what, told[what], want)
		}
	}
}
