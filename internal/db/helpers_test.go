package db

import (
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"testing"
	"time"
)

// errFake is a sentinel Tx callers return to force a rollback in tests.
var errFake = errors.New("fake failure")

func openTestDB(t *testing.T) *DB {
	t.Helper()
	d, err := Open(filepath.Join(t.TempDir(), "stores"), Options{})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d
}

// directOpen opens path with o and closes it when the test ends.
func directOpen(t *testing.T, path string, o Options) *DB {
	t.Helper()
	d, err := Open(path, o)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d
}

// directOpenTestDB is directOpen on a fresh temp path with the default options.
func directOpenTestDB(t *testing.T) *DB {
	t.Helper()
	return directOpen(t, filepath.Join(t.TempDir(), "stores"), Options{})
}

func ptr[T any](v T) *T { return &v }

// setFormat writes n into the format of the file at path, as another relevo's
// Open would have.
func setFormat(t *testing.T, path string, n int) {
	t.Helper()
	raw, err := OpenRaw(path)
	if err != nil {
		t.Fatalf("OpenRaw: %v", err)
	}
	defer func() { _ = raw.Close() }()
	if _, err := raw.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, n)); err != nil {
		t.Fatalf("set format %d: %v", n, err)
	}
}

func newTestBinding(name string, createdAt time.Time) Binding {
	return Binding{
		ID:        NewID(),
		Name:      name,
		State:     "active",
		Round:     1,
		CWD:       "/home/x/" + name,
		Doc:       `{"name":"` + name + `"}`,
		CreatedAt: createdAt,
	}
}

func newTestRound(bindingID string, number int, outcome string) Round {
	return Round{
		BindingID: bindingID,
		Number:    number,
		StartedAt: time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC),
		Outcome:   outcome,
	}
}

func testEvent(seq int) Event {
	return Event{
		Seq:       seq,
		TS:        time.Now().UTC().Truncate(time.Millisecond),
		Round:     1,
		Direction: "to_planner",
		Kind:      "report",
		Entry:     `{"seq":` + strconv.Itoa(seq) + `,"kind":"report","unknown_key":"kept"}`,
	}
}

// inTx runs fn in one write transaction and fails the test on its error.
func inTx(t *testing.T, d *DB, fn func(*Tx) error) {
	t.Helper()
	if err := d.Tx(fn); err != nil {
		t.Fatalf("write: %v", err)
	}
}

// saveBinding writes b, off the live list when it has a RemovedAt, and returns its id.
func saveBinding(t *testing.T, d *DB, b Binding) string {
	t.Helper()
	return saveBindingOf(t, d, b, nil)
}

// saveBindingOf is saveBinding for a binding that answers to a harness session.
func saveBindingOf(t *testing.T, d *DB, b Binding, s *Session) string {
	t.Helper()
	inTx(t, d, func(tx *Tx) error {
		if err := tx.BindingSave(BindingWrite{Binding: b, Session: s}); err != nil || b.RemovedAt == nil {
			return err
		}
		return tx.BindingRemove(b.ID, *b.RemovedAt)
	})
	return b.ID
}

func saveRounds(t *testing.T, d *DB, rounds ...Round) {
	t.Helper()
	inTx(t, d, func(tx *Tx) error {
		for _, r := range rounds {
			if err := tx.BindingSave(BindingWrite{Binding: Binding{ID: r.BindingID}, Rounds: []Round{r}}); err != nil {
				return err
			}
		}
		return nil
	})
}

func saveEvents(t *testing.T, d *DB, bindingID string, events ...Event) {
	t.Helper()
	inTx(t, d, func(tx *Tx) error {
		return tx.BindingSave(BindingWrite{Binding: Binding{ID: bindingID}, Events: events})
	})
}

// seeProject makes a repository's project and returns its id.
func seeProject(t *testing.T, d *DB, url, dir string) string {
	t.Helper()
	var p Project
	inTx(t, d, func(tx *Tx) (err error) {
		p, err = tx.ProjectSeen(url, dir, repoSeenAt)
		return err
	})
	return p.ID
}

func bindingNames(bs []Binding) []string {
	out := make([]string, len(bs))
	for i, b := range bs {
		out[i] = b.Name
	}
	return out
}

func eventSeqs(evs []Event) []int {
	out := make([]int, len(evs))
	for i, e := range evs {
		out[i] = e.Seq
	}
	return out
}

type pair struct {
	binding string
	number  int
}

func pairsOf(rows []RoundRow) []pair {
	out := make([]pair, len(rows))
	for i, r := range rows {
		out[i] = pair{binding: r.BindingName, number: r.Number}
	}
	sortPairs(out)
	return out
}

func assertPairs(t *testing.T, got []RoundRow, want []pair) {
	t.Helper()
	gotPairs := pairsOf(got)
	sortPairs(want)
	if !reflect.DeepEqual(gotPairs, want) {
		t.Errorf("got %v, want %v", gotPairs, want)
	}
}

func sortPairs(ps []pair) {
	sort.Slice(ps, func(i, j int) bool {
		if ps[i].binding != ps[j].binding {
			return ps[i].binding < ps[j].binding
		}
		return ps[i].number < ps[j].number
	})
}

// seeded is the fixture seedDB builds: two repos, three bindings (webshop and
// api on repo A -- api archived; docs on repo B), one mastermind, and six rounds
// spanning harnesses, outcomes, gate results, cost bases and two dates.
type seeded struct {
	d          *DB
	repoAID    string
	repoBID    string
	webshopID  string
	apiID      string
	docsID     string
	day1, day2 time.Time
}

func seedDB(t *testing.T) seeded {
	t.Helper()
	d := openTestDB(t)

	day1 := time.Date(2026, 9, 10, 9, 0, 0, 0, time.UTC)
	day2 := time.Date(2026, 9, 11, 9, 0, 0, 0, time.UTC)

	const urlA, urlB = "https://example.test/a.git", "https://example.test/b.git"
	repoAID := seeProject(t, d, urlA, "/home/x/a/.git")
	repoBID := seeProject(t, d, urlB, "")
	session := &Session{ID: "mm_seed", HarnessKind: "claude", SessionID: "sess-1", FirstSeen: day1, LastSeen: day2}

	webshop := newTestBinding("webshop", day1)
	webshop.Project, webshop.ProjectURL = repoAID, urlA
	webshop.Feature, webshop.Ticket = "checkout", "o/r#607"
	webshopID := saveBindingOf(t, d, webshop, session)

	api := newTestBinding("api", day1)
	api.Project, api.ProjectURL, api.Ticket = repoAID, urlA, "#607"
	api.Doc, api.RemovedAt = `{"name":"api","archived":true}`, ptr(day2)
	apiID := saveBindingOf(t, d, api, session)

	docs := newTestBinding("docs", day1)
	docs.Project, docs.ProjectURL, docs.Ticket, docs.State = repoBID, urlB, "#42", "needs_you"
	docsID := saveBindingOf(t, d, docs, session)

	saveRounds(t, d, seedRounds(webshopID, apiID, docsID, day1, day2)...)

	return seeded{d: d, repoAID: repoAID, repoBID: repoBID, webshopID: webshopID, apiID: apiID, docsID: docsID, day1: day1, day2: day2}
}

func seedRounds(webshopID, apiID, docsID string, day1, day2 time.Time) []Round {
	return []Round{
		{
			BindingID: webshopID, Number: 1, StartedAt: day1, Outcome: OutcomeReported,
			Candidate: ptr("claude/anthropic/sonnet"), Harness: ptr("agy"),
			Provider: ptr("anthropic"), Model: ptr("sonnet"),
			CostBasis: ptr("exact"), CostUSD: ptr(1.5),
			Switches: 2,
		},
		{
			BindingID: webshopID, Number: 2, StartedAt: day2, Outcome: OutcomeOpen,
			Candidate: ptr("claude/anthropic/sonnet"), Harness: ptr("agy"),
			Provider: ptr("anthropic"), Model: ptr("sonnet"),
		},
		{
			BindingID: apiID, Number: 1, StartedAt: day1, Outcome: OutcomeHalted,
			Candidate: ptr("opencode/openrouter/glm"), Harness: ptr("opencode"),
			Provider: ptr("openrouter"), Model: ptr("glm"),
			GateResult: ptr("fail"), CostBasis: ptr("estimated"), CostUSD: ptr(0.2),
		},
		{
			BindingID: apiID, Number: 2, StartedAt: day2, Outcome: OutcomeReported,
			Candidate: ptr("opencode/openrouter/glm"), Harness: ptr("opencode"),
			Provider: ptr("openrouter"), Model: ptr("glm"),
			GateResult: ptr("pass"),
		},
		{
			BindingID: docsID, Number: 1, StartedAt: day1, Outcome: OutcomeReported,
			Candidate: ptr("claude/anthropic/sonnet"), Harness: ptr("agy"),
			Provider: ptr("anthropic"), Model: ptr("sonnet"), ReportOutcome: ptr("done"),
		},
		{
			BindingID: docsID, Number: 2, StartedAt: day2, Outcome: OutcomeHalted,
			Candidate: ptr("claude/anthropic/sonnet"), Harness: ptr("agy"),
			Provider: ptr("anthropic"), Model: ptr("sonnet"), ReportOutcome: ptr("halted"),
		},
	}
}

func isCrockford(c byte) bool {
	for i := 0; i < len(crockford); i++ {
		if crockford[i] == c {
			return true
		}
	}
	return false
}

// pollUntil polls cond in short steps until it returns true or the test's
// deadline arrives. If t.Deadline() is set, it stops slightly before the
// deadline and fails with msg. If no deadline is set, it polls indefinitely.
func pollUntil(t *testing.T, cond func() bool, msg string) {
	t.Helper()
	var deadline time.Time
	if dl, ok := t.Deadline(); ok {
		const margin = 200 * time.Millisecond
		if time.Until(dl) > 2*margin {
			deadline = dl.Add(-margin)
		} else {
			deadline = dl
		}
	}
	for {
		if cond() {
			return
		}
		if !deadline.IsZero() && time.Now().After(deadline) {
			t.Fatal(msg)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
