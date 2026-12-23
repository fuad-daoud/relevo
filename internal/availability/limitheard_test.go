package availability

import (
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/db/dbtest"
)

const heardSubject = "acme@work"

// heardOf is a limit that a server told of, hit at at and over at until.
func heardOf(id, subject string, at, until time.Time) Heard {
	return Heard{ID: id, Entry: Entry{
		Kind: RateLimited, Subject: subject, At: at, Until: until, Note: "hit on server zen", Source: "relevo", Binding: "api",
	}}
}

func hear(t *testing.T, d Deps, want int, heard ...Heard) {
	t.Helper()
	if got, err := d.Gates.Hear(d.Now(), heard); err != nil || got != want {
		t.Fatalf("Hear = %d, %v, want %d recorded", got, err, want)
	}
}

func limitsTold(t *testing.T, d Deps) (n int) {
	t.Helper()
	for _, e := range dbtest.Entries(t, d.History) {
		if e.Kind == "limit" {
			n++
		}
	}
	return n
}

// TestAServersLimitIsRecordedOnce pins that a limit heard again writes nothing at all: a
// poll that brings no news leaves the file as it is.
func TestAServersLimitIsRecordedOnce(t *testing.T) {
	t.Parallel()
	d := testDeps(t)
	now := d.Now()
	h := heardOf("server-1", heardSubject, now.Add(-time.Minute), now.Add(time.Hour))
	// Twice in one answer, as each member of a chain brings it.
	hear(t, d, 1, h, h)
	before := dumpFile(t, db.SharedPath(d.History.Dir()))
	hear(t, d, 0, h)
	if after := dumpFile(t, db.SharedPath(d.History.Dir())); after != before {
		t.Errorf("hearing it again wrote:\n%s\nwant\n%s", after, before)
	}
	if n := limitsTold(t, d); n != 1 {
		t.Errorf("%d limit entries in the list, want 1", n)
	}
	history, err := LoadHistory(d)
	if err != nil || len(history.Events) != 1 || history.Events[0].Account != "work" {
		t.Errorf("history = %+v, %v, want the one limit", history.Events, err)
	}
}

// TestAPollWithoutNewsWaitsForNoWriter pins that hearing a known limit takes no turn to
// write: each poll of each server would wait for one otherwise.
func TestAPollWithoutNewsWaitsForNoWriter(t *testing.T) {
	t.Parallel()
	d := testDeps(t)
	h := heardOf("server-1", heardSubject, d.Now().Add(-time.Minute), d.Now().Add(time.Hour))
	hear(t, d, 1, h)
	quick, err := db.Open(d.History.Dir(), db.Options{Machine: "m1", Busy: 50 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = quick.Close() })
	if err := d.History.Tx(func(*db.Tx) error {
		n, err := MachineGates(quick).Hear(d.Now(), []Heard{h})
		if n != 0 {
			t.Errorf("Hear recorded %d, want none", n)
		}
		return err
	}); err != nil {
		t.Errorf("Hear beside a writer: %v", err)
	}
}

// TestWhatTheMachineKnowsStays pins which server limits count for nothing beside what the
// machine recorded or cleared itself. None of them touches the ledger or the list, and
// each is known afterwards.
func TestWhatTheMachineKnowsStays(t *testing.T) {
	t.Parallel()
	now := testDeps(t).Now()
	ago := func(m int) time.Time { return now.Add(-time.Duration(m) * time.Minute) }
	in := func(m int) time.Time { return now.Add(time.Duration(m) * time.Minute) }
	own := func(subject string, at, until time.Time) func(*testing.T, Deps) {
		return func(t *testing.T, d Deps) {
			if err := d.Gates.Record(Entry{Kind: RateLimited, Subject: subject, At: at, Until: until, Source: "relevo"}); err != nil {
				t.Fatal(err)
			}
		}
	}
	cleared := func(subject string, at time.Time) func(*testing.T, Deps) {
		return func(t *testing.T, d Deps) {
			own(subject, at.Add(-30*time.Minute), time.Time{})(t, d)
			if n, err := d.Gates.Clear(func(s string) bool { return s == subject }, Event{At: at, Kind: Cleared, Provider: "acme"}); err != nil || n != 1 {
				t.Fatalf("Clear = %d, %v", n, err)
			}
		}
	}
	// then writes the rows of two befores in their order, which is the order they are read in.
	then := func(first, second func(*testing.T, Deps)) func(*testing.T, Deps) {
		return func(t *testing.T, d Deps) {
			first(t, d)
			second(t, d)
		}
	}
	for _, tc := range []struct {
		name   string
		before func(*testing.T, Deps)
		heard  Heard
		want   int
	}{
		{"its own limit is newer and ends sooner", own(heardSubject, ago(1), in(10)), heardOf("a", heardSubject, ago(5), in(90)), 0},
		{"the whole provider's is newer", own("acme", ago(1), in(10)), heardOf("a", heardSubject, ago(5), in(90)), 0},
		{"its own newer limit ended", own(heardSubject, ago(2), ago(1)), heardOf("a", heardSubject, ago(5), in(90)), 0},
		{"a person cleared it later", cleared(heardSubject, ago(1)), heardOf("a", heardSubject, ago(5), in(90)), 0},
		{"a person cleared the provider later", cleared("acme", ago(1)), heardOf("a", heardSubject, ago(5), in(90)), 0},
		{"its own is older, and a person cleared the provider later", then(own(heardSubject, ago(30), in(5)), cleared("acme", ago(1))), heardOf("a", heardSubject, ago(5), in(90)), 0},
		{"it holds as long already", own(heardSubject, ago(5), in(90)), heardOf("a", heardSubject, ago(1), in(90).Add(30*time.Second)), 0},
		{"it holds until it is cleared", own(heardSubject, ago(5), time.Time{}), heardOf("a", heardSubject, ago(1), in(90)), 0},
		{"a person cleared an earlier one", cleared(heardSubject, ago(5)), heardOf("a", heardSubject, ago(1), in(90)), 1},
		{"the server's is newer and lasts longer", own(heardSubject, ago(5), in(10)), heardOf("a", heardSubject, ago(1), in(90)), 1},
		{"the server's holds until it is cleared", own(heardSubject, ago(5), in(10)), heardOf("a", heardSubject, ago(1), time.Time{}), 1},
		{"another login's is newer", own("acme@home", ago(1), in(10)), heardOf("a", heardSubject, ago(5), in(90)), 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d := testDeps(t)
			tc.before(t, d)
			row, _ := limitRow(t, d, "", heardSubject)
			told := limitsTold(t, d)
			hear(t, d, tc.want, tc.heard)
			if n := limitsTold(t, d); n != told+tc.want {
				t.Errorf("%d limit entries in the list, want %d", n, told+tc.want)
			}
			if after, _ := limitRow(t, d, "", heardSubject); (after.Stamp != row.Stamp) != (tc.want == 1) {
				t.Errorf("the row went from %+v to %+v, want %d edits", row, after, tc.want)
			}
			if known, err := d.History.UsageLimitEventKnown(tc.heard.ID); err != nil || !known {
				t.Errorf("known = %t, %v, want it remembered", known, err)
			}
			hear(t, d, 0, tc.heard)
		})
	}
}

// TestAClearedServerLimitStaysCleared pins that the server telling a limit on, as it does
// until it ends, does not undo a clear, also from a process that starts later.
func TestAClearedServerLimitStaysCleared(t *testing.T) {
	t.Parallel()
	d := testDeps(t)
	now := d.Now()
	h := heardOf("server-1", heardSubject, now.Add(-time.Minute), time.Time{})
	hear(t, d, 1, h)
	if n, err := d.Gates.Clear(func(s string) bool { return s == heardSubject }, Event{At: now, Kind: Cleared, Provider: "acme"}); err != nil || n != 1 {
		t.Fatalf("Clear = %d, %v", n, err)
	}
	// The answer can place the hit after the clear: its clock is only measured.
	h.Entry.At = now.Add(time.Second)
	again, err := db.Open(d.History.Dir(), db.Options{Machine: "m1"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = again.Close() })
	d.History, d.Gates = again, MachineGates(again)
	hear(t, d, 0, h)
	if until, gated := ledgerOf(t, d).LimitedUntil(heardSubject, now); gated {
		t.Errorf("gated until %v after the clear", until)
	}
}

// TestHeardLimitsCountInTheOrderTheyWereHit pins that an answer's own order decides
// nothing: the newest limit is taken in last, so it is never behind an older one.
func TestHeardLimitsCountInTheOrderTheyWereHit(t *testing.T) {
	t.Parallel()
	d := testDeps(t)
	now := d.Now()
	older := heardOf("a", heardSubject, now.Add(-5*time.Minute), now.Add(time.Hour))
	newer := heardOf("b", heardSubject, now.Add(-time.Minute), now.Add(2*time.Hour))
	hear(t, d, 2, newer, older)
	if until, gated := ledgerOf(t, d).LimitedUntil(heardSubject, now); !gated || !until.Equal(newer.Entry.Until) {
		t.Errorf("gated = %t until %v, want the newer one's end", gated, until)
	}
}

// TestALimitThatCannotBeRecordedIsHeardAgain pins that a failed write leaves no trace of
// the limit: the next answer brings it, and it counts then.
func TestALimitThatCannotBeRecordedIsHeardAgain(t *testing.T) {
	t.Parallel()
	d := testDeps(t)
	now := d.Now()
	raw := dbtest.RawOpen(t, db.SharedPath(d.History.Dir()))
	h := heardOf("server-1", heardSubject, now.Add(-time.Minute), now.Add(time.Hour))
	for _, tc := range []struct{ name, breaks, mends string }{
		{"the limit is refused", `CREATE TRIGGER no BEFORE INSERT ON usage_limit BEGIN SELECT RAISE(ABORT, 'no'); END`, `DROP TRIGGER no`},
		{"the history is refused", `CREATE TRIGGER no BEFORE INSERT ON usage_limit_event BEGIN SELECT RAISE(ABORT, 'no'); END`, `DROP TRIGGER no`},
		{"the limits cannot be read", `ALTER TABLE usage_limit RENAME TO away`, `ALTER TABLE away RENAME TO usage_limit`},
		{"the history cannot be read", `ALTER TABLE usage_limit_event RENAME TO away`, `ALTER TABLE away RENAME TO usage_limit_event`},
		{"what is stored is no ledger", `INSERT INTO usage_limit (machine, scope, subject, value, stamp, updated_at) VALUES ('m1', '', 'acme', '{}', 1, '2026-01-01T00:00:00Z')`, `DELETE FROM usage_limit`},
	} {
		if _, err := raw.Exec(tc.breaks); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if n, err := d.Gates.Hear(now, []Heard{h}); err == nil || n != 0 {
			t.Errorf("%s: Hear = %d, %v, want an error", tc.name, n, err)
		}
		if _, err := raw.Exec(tc.mends); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
	}
	hear(t, d, 1, h)
}

// TestOneBindingNameOfTwoClientsIsTwoLimits pins that a server records the limit of each
// client's round, also where both gave their binding one name and the harness printed one
// line: each client is told only of its own.
func TestOneBindingNameOfTwoClientsIsTwoLimits(t *testing.T) {
	t.Parallel()
	d := testDeps(t)
	d.Gates = ServeGates(d.History)
	now := d.Now()
	e := Entry{Kind: RateLimited, Subject: "acme", At: now, Until: now.Add(time.Hour), Note: "limit", Source: "relevo", Binding: "api", Owner: "alice"}
	if err := d.Gates.Record(e); err != nil {
		t.Fatal(err)
	}
	for owner, want := range map[string]bool{"alice": true, "bob": false, "": false} {
		e.Owner = owner
		if got, err := LimitRecorded(d, e, now.Add(-time.Minute)); err != nil || got != want {
			t.Errorf("LimitRecorded of %q = %t, %v, want %t", owner, got, err, want)
		}
	}
}

func ledgerOf(t *testing.T, d Deps) Ledger {
	t.Helper()
	l, err := LoadLedger(d.Gates)
	if err != nil {
		t.Fatal(err)
	}
	return l
}
