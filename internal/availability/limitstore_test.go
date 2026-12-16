package availability

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/account"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/db/dbtest"
	"github.com/fuad-daoud/relevo/internal/store/storetest"
)

// limitRow is the one stored row of a subject; ok is false when it has none.
func limitRow(t *testing.T, d Deps, scope, subject string) (row db.Limit, ok bool) {
	t.Helper()
	rows, err := d.History.Limits(scope)
	if err != nil {
		t.Fatalf("Limits: %v", err)
	}
	for _, r := range rows {
		if r.Subject == subject {
			return r, true
		}
	}
	return db.Limit{}, false
}

// dumpFile is every value of every table of one database file as text.
func dumpFile(t *testing.T, path string) string {
	t.Helper()
	raw := dbtest.RawOpen(t, path)
	var b strings.Builder
	for _, table := range scanRows(t, raw, `SELECT name FROM sqlite_master WHERE type = 'table'`) {
		for _, row := range scanRows(t, raw, `SELECT * FROM `+table) {
			fmt.Fprintf(&b, "%s: %s\n", table, row)
		}
	}
	return b.String()
}

func scanRows(t *testing.T, raw *sql.DB, query string) []string {
	t.Helper()
	rows, err := raw.Query(query)
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	defer func() { _ = rows.Close() }()
	cols, err := rows.Columns()
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	var out []string
	for rows.Next() {
		texts := make([]sql.NullString, len(cols))
		cells := make([]any, len(cols))
		for i := range texts {
			cells[i] = &texts[i]
		}
		if err := rows.Scan(cells...); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
		var line []string
		for _, text := range texts {
			line = append(line, text.String)
		}
		out = append(out, strings.Join(line, "|"))
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return out
}

// TestFailedStartStaysOnThisMachine pins that a failure which says something of this
// machine alone gates here and leaves the shared database as it was: no row, no line in
// its history, and no step of its clock.
func TestFailedStartStaysOnThisMachine(t *testing.T) {
	t.Parallel()
	d := stepNow(testDeps(t))
	before := dumpFile(t, db.SharedPath(d.History.Dir()))

	RecordSpawnFailure(d, testAgyRef, "webshop", errors.New("no such file"))
	for _, kind := range []Kind{ExitedNoReport, RolesMissing, SkillMissing} {
		if err := AppendEntryLocked(d, Entry{Kind: kind, Subject: testClaudeRef, At: d.Now(), Source: "relevo"}); err != nil {
			t.Fatalf("record %s: %v", kind, err)
		}
	}

	if after := dumpFile(t, db.SharedPath(d.History.Dir())); after != before {
		t.Errorf("the shared database is\n%s\nwant it as it was:\n%s", after, before)
	}
	private := dumpFile(t, db.PrivatePath(d.History.Dir()))
	for _, want := range []string{"local_limit: |" + testAgyRef, "local_limit_event: "} {
		if !strings.Contains(private, want) {
			t.Errorf("the private database has no %q:\n%s", want, private)
		}
	}
	if h := readHistory(t, d); len(h.Events) != 4 || h.Events[0].Kind != SpawnFailed {
		t.Errorf("history = %+v, want the four failures", h.Events)
	}
	gated := false
	for _, g := range Gates(d) {
		gated = gated || (g.Kind == SpawnFailed && g.Token == testAgyRef)
	}
	if !gated {
		t.Error("the failed start gates nothing on its own machine")
	}
}

// TestClearedLimitKeepsItsStamp pins both directions of a gate edit: recording a limit
// stamps its subject and no other, and clearing it leaves the row, empty, with a later
// stamp, so that an older reading of the limit from another machine cannot bring it
// back. A clear that finds no gate writes nothing, or it would beat another machine's
// real limit.
func TestClearedLimitKeepsItsStamp(t *testing.T) {
	t.Parallel()
	d := testDeps(t)

	if _, err := Unavailable(d, "test", baseTime.Add(time.Hour), "quota"); err != nil {
		t.Fatalf("Unavailable: %v", err)
	}
	set, ok := limitRow(t, d, "", "test")
	if !ok || set.Stamp == 0 || set.Machine != "m1" || set.Value == nil {
		t.Fatalf("row = %+v, want the limit with a stamp of this machine", set)
	}
	if _, ok := limitRow(t, d, "", "other"); ok {
		t.Error("an untouched subject has a row")
	}

	if _, removed, err := Available(d, "test", ClearedByMasterMind); err != nil || removed != 1 {
		t.Fatalf("Available = (%d, %v), want the gate lifted", removed, err)
	}
	cleared, ok := limitRow(t, d, "", "test")
	if !ok || cleared.Value != nil || cleared.Stamp <= set.Stamp {
		t.Errorf("row after the clear = %+v, want it empty and later than %d", cleared, set.Stamp)
	}

	if err := d.History.Tx(func(tx *db.Tx) error {
		older := set
		older.Machine = "m9"
		kept, err := tx.LimitPut(older)
		if kept {
			t.Error("an older reading of the limit replaced the clear")
		}
		return err
	}); err != nil {
		t.Fatalf("LimitPut: %v", err)
	}
	if gates := Gates(d); len(gates) != 0 {
		t.Errorf("gates = %+v, want none after the clear", gates)
	}

	before := dumpFile(t, db.SharedPath(d.History.Dir()))
	if _, removed, err := Available(d, "test", ClearedByMasterMind); err != nil || removed != 0 {
		t.Fatalf("second Available = (%d, %v), want nothing left to lift", removed, err)
	}
	if after := dumpFile(t, db.SharedPath(d.History.Dir())); after != before {
		t.Errorf("a clear that lifted nothing wrote:\n%s\nwant\n%s", after, before)
	}

	// The same subject is gated again as if it had never been.
	if _, err := Unavailable(d, "test", baseTime.Add(time.Hour), "again"); err != nil {
		t.Fatalf("Unavailable: %v", err)
	}
	if again, _ := limitRow(t, d, "", "test"); again.Stamp <= cleared.Stamp || again.Value == nil {
		t.Errorf("row after a new limit = %+v, want it set and later than the clear", again)
	}
}

// TestAnExpiredLimitIsNotCleared pins that a clear counts what still gates: lifting a
// limit that ran out by itself is neither a removal nor an edit.
func TestAnExpiredLimitIsNotCleared(t *testing.T) {
	t.Parallel()
	d := testDeps(t)
	seedLimits(t, d,
		Entry{Kind: RateLimited, Subject: "test", At: baseTime.Add(-time.Hour), Until: baseTime.Add(-time.Minute), Source: "relevo"},
		Entry{Kind: RateLimited, Subject: "test@cp1", At: baseTime.Add(-2 * time.Hour), Source: "relevo"},
		Entry{Kind: RateLimited, Subject: "test@cp2", At: baseTime.Add(-3 * time.Hour), Source: "relevo"},
	)
	before, _ := limitRow(t, d, "", "test")
	if _, removed, err := Available(d, "test", ClearedByMasterMind); err != nil || removed != 2 {
		t.Fatalf("Available = (%d, %v), want the two live ones", removed, err)
	}
	if after, _ := limitRow(t, d, "", "test"); after.Stamp != before.Stamp {
		t.Errorf("the expired limit's row moved from %d to %d", before.Stamp, after.Stamp)
	}
	h := readHistory(t, d)
	if len(h.Events) != 1 || h.Events[0].Note != "cleared 2 entries" || !h.Events[0].Since.Equal(baseTime.Add(-3*time.Hour)) {
		t.Errorf("history = %+v, want one clear of 2 since the oldest", h.Events)
	}
}

// TestALimitItsStampAndItsHistoryAreOneWrite pins that an edit which cannot be written
// whole is not written at all: a limit or a clear kept without its stamp could lose to
// an older edit from another machine, and one without its line hides from the history.
func TestALimitItsStampAndItsHistoryAreOneWrite(t *testing.T) {
	t.Parallel()
	for _, refuse := range []string{
		"INSERT ON usage_limit_event", "UPDATE ON usage_limit", "INSERT ON usage_limit", "INSERT ON store_meta",
	} {
		d := testDeps(t)
		if _, err := Unavailable(d, "test", baseTime.Add(time.Hour), "first"); err != nil {
			t.Fatalf("Unavailable: %v", err)
		}
		shared := db.SharedPath(d.History.Dir())
		raw := dbtest.RawOpen(t, shared)
		if _, err := raw.Exec(`CREATE TRIGGER refuse BEFORE ` + refuse + ` BEGIN SELECT RAISE(ABORT, 'refused'); END`); err != nil {
			t.Fatalf("add the trigger: %v", err)
		}
		before := dumpFile(t, shared)
		for _, edit := range []struct {
			name string
			do   func() error
		}{
			{"limit", func() error { _, err := Unavailable(d, "test", baseTime.Add(2*time.Hour), "second"); return err }},
			{"clear", func() error { _, _, err := Available(d, "test", ClearedByMasterMind); return err }},
			{"two accounts", func() error {
				_, err := Unavailable(d, testClaudeRef, time.Time{}, "window", "test@cp1", "test@cp2")
				return err
			}},
		} {
			if refuse == "UPDATE ON usage_limit" && edit.name == "two accounts" {
				continue // both rows are new, so nothing is refused
			}
			if err := edit.do(); err == nil || !strings.Contains(err.Error(), "refused") {
				t.Errorf("%s refused: %s = %v, want the refusal", refuse, edit.name, err)
			}
			if after := dumpFile(t, shared); after != before {
				t.Errorf("%s refused: after the %s the file is\n%s\nwant\n%s", refuse, edit.name, after, before)
			}
		}
	}
}

// TestALocalFailureAndItsHistoryAreOneWrite is the same for what stays private.
func TestALocalFailureAndItsHistoryAreOneWrite(t *testing.T) {
	t.Parallel()
	for _, table := range []string{"local_limit", "local_limit_event"} {
		d := testDeps(t)
		private := db.PrivatePath(d.History.Dir())
		raw := dbtest.RawOpen(t, private)
		if _, err := raw.Exec(`CREATE TRIGGER refuse BEFORE INSERT ON ` + table + ` BEGIN SELECT RAISE(ABORT, 'refused'); END`); err != nil {
			t.Fatalf("add the trigger: %v", err)
		}
		before := dumpFile(t, private)
		err := AppendEntryLocked(d, Entry{Kind: SpawnFailed, Subject: testAgyRef, At: baseTime, Source: "relevo"})
		if err == nil || !strings.Contains(err.Error(), "refused") {
			t.Errorf("%s refused: %v, want the refusal", table, err)
		}
		if after := dumpFile(t, private); after != before {
			t.Errorf("%s refused: the file is\n%s\nwant\n%s", table, after, before)
		}
	}
}

// TestAnEditThatLostIsAnError pins that a gate which a newer edit outranks is reported:
// its caller would otherwise say the provider is gated when it is not.
func TestAnEditThatLostIsAnError(t *testing.T) {
	t.Parallel()
	d := testDeps(t)
	if err := d.History.Tx(func(tx *db.Tx) error {
		_, err := tx.LimitPut(db.Limit{Subject: "test", Stamp: 1 << 62, UpdatedAt: baseTime})
		return err
	}); err != nil {
		t.Fatalf("LimitPut: %v", err)
	}
	if _, err := Unavailable(d, "test", time.Time{}, "quota"); !errors.Is(err, errStaleEdit) {
		t.Errorf("Unavailable = %v, want errStaleEdit", err)
	}
	if h := readHistory(t, d); len(h.Events) != 0 {
		t.Errorf("history = %+v, want no line of an edit that did not happen", h.Events)
	}
}

// TestScopesAreApart pins that a server's gates and the machine's own never meet, and
// that both are stamped.
func TestScopesAreApart(t *testing.T) {
	t.Parallel()
	own := testDeps(t)
	served := own
	served.Gates = ServeGates(own.History)

	for d, note := range map[*Deps]string{&own: "own", &served: "served"} {
		if _, err := Unavailable(*d, "test", time.Time{}, note); err != nil {
			t.Fatalf("Unavailable: %v", err)
		}
		RecordSpawnFailure(*d, testAgyRef, note, errors.New("boom"))
	}
	for scope, subject := range map[string]string{"": "test", db.ServeScope: "test"} {
		if row, ok := limitRow(t, own, scope, subject); !ok || row.Stamp == 0 {
			t.Errorf("row of scope %q = %+v, want it stamped", scope, row)
		}
	}
	if _, removed, err := Available(served, "test", ClearedByServer); err != nil || removed != 1 {
		t.Fatalf("Available = (%d, %v), want the server's one", removed, err)
	}
	if l := loadLedger(t, own); len(l.Entries) != 2 || l.Entries[0].Note != "own" {
		t.Errorf("the machine's own = %+v, want both kept", l.Entries)
	}
	if l := loadLedger(t, served); len(l.Entries) != 1 || l.Entries[0].Kind != SpawnFailed {
		t.Errorf("the server's = %+v, want its failed start", l.Entries)
	}
}

// TestTwoProcessesGateAtOnce pins that edits made together are all kept, whether of
// different subjects or of one, and that a clear among them is not undone: the callers
// of two processes, or of a server's two owners, hold no lock in common.
func TestTwoProcessesGateAtOnce(t *testing.T) {
	t.Parallel()
	const rounds = 8
	dir := filepath.Join(t.TempDir(), "stores")
	var processes []Deps
	for range 2 {
		stores, err := db.Open(dir, db.Options{Machine: "m1"})
		if err != nil {
			t.Fatalf("db.Open: %v", err)
		}
		t.Cleanup(func() { _ = stores.Close() })
		d := testDeps(t)
		d.Store, d.History, d.Gates = storetest.New(t), stores, MachineGates(stores)
		processes = append(processes, d)
	}
	seedLimits(t, processes[0], Entry{Kind: RateLimited, Subject: "test@lifted", At: baseTime, Source: "planner"})

	var wg sync.WaitGroup
	errs := make(chan error, 4*rounds)
	for i, d := range processes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for n := range rounds {
				_, err := Unavailable(d, testClaudeRef, time.Time{}, fmt.Sprintf("%d of %d", n, i), "test@both", fmt.Sprintf("test@own%d", i))
				errs <- err
				if i == 0 && n == rounds/2 {
					_, _, err := Available(d, "test@lifted", ClearedByMasterMind)
					errs <- err
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("an edit failed: %v", err)
		}
	}

	count := map[string]int{}
	for _, e := range loadLedger(t, processes[0]).Entries {
		count[e.Subject]++
	}
	if count["test@both"] != 2*rounds || count["test@own0"] != rounds || count["test@own1"] != rounds || count["test@lifted"] != 0 {
		t.Errorf("entries = %v, want every gate of both and the clear kept", count)
	}
	if rows, err := processes[0].History.LimitEvents(0); err != nil || len(rows) != 4*rounds+1 {
		t.Errorf("history has %d lines, %v, want one for each edit", len(rows), err)
	}
}

// TestNoAccountSecretIsInALimit pins what a reason may carry into the shared file: a
// harness prints where it was logged in and what it sent, and every machine reads it.
func TestNoAccountSecretIsInALimit(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if got, err := os.UserHomeDir(); err != nil || got != home {
		t.Skipf("the home directory is not $HOME here: %s, %v", got, err)
	}
	d := stepNow(testDeps(t))
	d.Accounts = account.Set{
		{Name: "work", Harness: account.Claude, Groups: []string{"test"}, ConfigDir: filepath.Join(home, ".claude")},
		{Name: "spare", Harness: account.Claude, Groups: []string{"test"}, ConfigDir: filepath.Join(home, ".claude-spare") + "/"},
		{Name: "cx", Harness: account.Codex, Groups: []string{"other"}, Home: "/srv/codex-login"},
		{Name: "oc", Harness: account.OpenCode, Groups: []string{"other"}},
	}
	const key = "sk-ant-" + "api03-AbCdEfGhIjKlMnOp"
	reason := fmt.Sprintf("429 in %s/.claude-spare/projects and ~/.claude/x by /srv/codex-login with %s", home, key)
	const clean = "429 in <account spare>/projects and <account work>/x by <account cx> with <redacted>"

	if _, err := Unavailable(d, "test", time.Time{}, reason); err != nil {
		t.Fatalf("Unavailable: %v", err)
	}
	if err := AppendEntryLocked(d, Entry{Kind: RateLimited, Subject: "test@work", At: d.Now(), Note: reason, Source: "relevo", Binding: "b"}); err != nil {
		t.Fatalf("AppendEntryLocked: %v", err)
	}
	if _, _, err := Available(d, "test@work", ClearedByMasterMind); err != nil {
		t.Fatalf("Available: %v", err)
	}

	shared := dumpFile(t, db.SharedPath(d.History.Dir()))
	for _, secret := range []string{home, ".claude", "/srv/codex-login", key} {
		if strings.Contains(shared, secret) {
			t.Errorf("the shared database holds %q:\n%s", secret, shared)
		}
	}
	for _, e := range readHistory(t, d).Events[:2] {
		if e.Note != clean {
			t.Errorf("note = %q, want %q", e.Note, clean)
		}
	}
}

// TestLimitRecordedOutlivesItsGate pins what answers whether a round's limit was
// already recorded: this machine's own history, also after a person lifted the gate,
// and only for the same binding, provider, account and reason.
func TestLimitRecordedOutlivesItsGate(t *testing.T) {
	t.Parallel()
	d := testDeps(t)
	entry := func(binding, subject, note string) Entry {
		return Entry{Kind: RateLimited, Subject: subject, At: baseTime, Note: note, Source: "relevo", Binding: binding}
	}
	const line = "429 with token=abc123"
	if err := AppendEntryLocked(d, entry("webshop", "test@work", line)); err != nil {
		t.Fatalf("AppendEntryLocked: %v", err)
	}
	RecordSpawnFailure(d, testAgyRef, "api", errors.New("boom"))
	if err := d.History.Tx(func(tx *db.Tx) error {
		return tx.UsageLimitEventAdd(db.LimitEvent{ID: db.NewID(), Machine: "m2", AtMS: db.UnixMS(baseTime), Kind: string(RateLimited), Provider: "test", Account: "work", Note: LimitNote(d, line), Binding: "elsewhere"})
	}); err != nil {
		t.Fatalf("add a peer's line: %v", err)
	}
	if _, _, err := Available(d, "test", ClearedByMasterMind); err != nil {
		t.Fatalf("Available: %v", err)
	}
	for _, tc := range []struct {
		e     Entry
		since time.Time
		want  bool
	}{
		{entry("webshop", "test@work", line), baseTime, true},
		{entry("webshop", "test@work", line), baseTime.Add(time.Millisecond), false},
		{entry("api", "test@work", line), baseTime, false},
		{entry("api", "test", "boom"), baseTime, false},
		{entry("elsewhere", "test@work", line), baseTime, false},
		{entry("webshop", "other@work", line), baseTime, false},
		{entry("webshop", "test@spare", line), baseTime, false},
		{entry("webshop", "test", line), baseTime, false},
		{entry("webshop", "test@work", "429"), baseTime, false},
	} {
		if got, err := LimitRecorded(d, tc.e, tc.since); err != nil || got != tc.want {
			t.Errorf("LimitRecorded(%+v, %s) = %v, %v, want %v", tc.e, tc.since, got, err, tc.want)
		}
	}
	none := d
	none.History = nil
	if got, err := LimitRecorded(none, entry("webshop", "test@work", line), baseTime); err != nil || got {
		t.Errorf("LimitRecorded with no stores = %v, %v, want false", got, err)
	}
	if err := d.History.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := LimitRecorded(d, entry("webshop", "test@work", line), baseTime); err == nil {
		t.Error("LimitRecorded on a closed store = nil error, want it reported")
	}
}

// TestNoStoreNoGate pins that a machine with no stores refuses a gate.
func TestNoStoreNoGate(t *testing.T) {
	t.Parallel()
	d := testDeps(t)
	d.Gates = nil
	if _, err := Unavailable(d, "test", time.Time{}, "quota"); !errors.Is(err, ErrNoGates) {
		t.Errorf("Unavailable = %v, want ErrNoGates", err)
	}
	if _, _, err := Available(d, "test", ClearedByMasterMind); !errors.Is(err, ErrNoGates) {
		t.Errorf("Available = %v, want ErrNoGates", err)
	}
}

// TestABadRowStopsAWrite pins that a row which does not decode is neither overwritten
// nor skipped, by any write that would touch it.
func TestABadRowStopsAWrite(t *testing.T) {
	t.Parallel()
	d := testDeps(t)
	seedShared(t, d.History, "test", `[{"kind":"rate_limited","subject":"test","source":"relevo"}]`)
	seedLocal(t, d.History, testAgyRef, `{}`)
	before := storedLimits(t, d)
	if err := d.Gates.Record(Entry{Kind: RateLimited, Subject: "test", At: baseTime, Source: "relevo"}); !errors.Is(err, ErrBadEntry) {
		t.Errorf("Record = %v, want ErrBadEntry", err)
	}
	if err := d.Gates.Record(Entry{Kind: SpawnFailed, Subject: testAgyRef, At: baseTime, Source: "relevo"}); err == nil {
		t.Error("Record over a bad local row = nil, want an error")
	}
	if _, err := d.Gates.Clear(clearedBy("test", ""), Event{At: baseTime, Kind: Cleared}); !errors.Is(err, ErrBadEntry) {
		t.Errorf("Clear = %v, want ErrBadEntry", err)
	}
	if got := storedLimits(t, d); got != before {
		t.Errorf("rows = %s, want %s", got, before)
	}
}

// TestEncodeOfNothingIsNil pins the value of a cleared subject, which every reader takes
// for "no limit": an empty list would be a limit nobody can name.
func TestEncodeOfNothingIsNil(t *testing.T) {
	t.Parallel()
	if v, err := encode(Ledger{}); err != nil || v != nil {
		t.Errorf("encode(empty) = %s, %v, want nil", v, err)
	}
	if l, err := decode("test", nil); err != nil || len(l.Entries)+len(l.Other) != 0 {
		t.Errorf("decode(nil) = %+v, %v, want nothing", l, err)
	}
	if _, err := encode(Ledger{Other: []json.RawMessage{json.RawMessage("{")}}); err == nil {
		t.Error("encode of a broken raw entry = nil error, want it refused")
	}
}
