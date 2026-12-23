package dbtest

import (
	"database/sql"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
)

// TestEveryColumnIsToldOrSaidNotToBe fails for a table or a column of the shared database
// that nobody decided on: either the other machines are told of it, or ToldColumns says why
// not.
func TestEveryColumnIsToldOrSaidNotToBe(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "stores")
	d, err := db.Open(dir, db.Options{})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	raw := RawOpen(t, db.SharedPath(dir))

	tables := texts(t, raw, `SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%' ORDER BY name`)
	if known := slices.Sorted(maps.Keys(ToldColumns)); !slices.Equal(tables, known) {
		t.Errorf("tables = %v\nToldColumns has %v", tables, known)
	}
	for _, table := range tables {
		columns := texts(t, raw, `SELECT name FROM pragma_table_info('`+table+`') ORDER BY name`)
		if known := ToldColumns[table]; known != nil && !slices.Equal(columns, slices.Sorted(maps.Keys(known))) {
			t.Errorf("%s has the columns %v\nToldColumns has %v", table, columns, slices.Sorted(maps.Keys(known)))
		}
	}
}

// TestAChangeOfAnyToldColumnIsFound changes every told column of every table behind the
// back of the list, one at a time.
func TestAChangeOfAnyToldColumnIsFound(t *testing.T) {
	t.Parallel()
	d := oneOfEach(t)
	raw := RawOpen(t, db.SharedPath(d.Dir()))
	raw.SetMaxOpenConns(1)
	if found := missing(t, raw, d); len(found) > 0 {
		t.Fatalf("what was written with its entries is not told:\n%s", strings.Join(found, "\n"))
	}
	for table, columns := range ToldColumns {
		for column, path := range columns {
			if strings.HasPrefix(path, "-") {
				continue
			}
			if found := changed(t, raw, d, table, column); len(found) == 0 {
				t.Errorf("a change of %s.%s is not found", table, column)
			}
		}
	}
	mustExec(t, raw, `DELETE FROM entry WHERE kind = 'binding'`)
	if _, err := entries(d); err == nil {
		t.Error("a list with a gap is accepted")
	}
}

// TestALoginOrADirectoryInARemoteIsNotMissed: an entry leaves both out, and that is all it
// may leave out of a remote.
func TestALoginOrADirectoryInARemoteIsNotMissed(t *testing.T) {
	t.Parallel()
	for _, url := range []string{"https://me:s3cret@example.com/a/b", "git@example.com:a/b.git", "/home/me/b.git", "file:///home/me/b.git", "b"} {
		d, err := db.Open(filepath.Join(t.TempDir(), "stores"), db.Options{Machine: "01THIS"})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = d.Close() })
		at := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
		if err := d.Tx(func(tx *db.Tx) error {
			p, err := tx.ProjectSeen(url, "/repo/.git", at)
			if err != nil {
				return err
			}
			return tx.BindingSave(db.BindingWrite{Binding: db.Binding{ID: "b1", Name: "shop", Project: p.ID, ProjectURL: url, State: "done", Round: 1,
				Doc: `{"repo_ref":{"origin_url":"` + url + `"}}`, CreatedAt: at}})
		}); err != nil {
			t.Fatal(err)
		}
		if found, err := Untold(d); err != nil || len(found) > 0 {
			t.Errorf("%s: untold %q, %v", url, found, err)
		}
		raw := RawOpen(t, db.SharedPath(d.Dir()))
		for _, change := range []string{
			`UPDATE project SET origin_url = 'https://example.com/a/other'`,
			`UPDATE binding SET project_url = 'https://example.com/a/other'`,
			`UPDATE binding SET doc = '{"repo_ref":{"origin_url":"https://example.com/a/other"}}'`,
		} {
			before := len(missing(t, raw, d))
			mustExec(t, raw, change)
			if after := len(missing(t, raw, d)); after <= before {
				t.Errorf("%s: after %s %d things are missed, as before", url, change, after)
			}
		}
	}
}

func missing(t *testing.T, raw *sql.DB, d *db.DB) []string {
	t.Helper()
	found, err := compare(raw, d.Machine(), Entries(t, d), false)
	if err != nil {
		t.Fatalf("compare: %v", err)
	}
	return found
}

// changed returns what is found after a change of one column, which it takes back.
func changed(t *testing.T, raw *sql.DB, d *db.DB, table, column string) []string {
	t.Helper()
	for _, stmt := range []string{`PRAGMA ignore_check_constraints = 1`, `PRAGMA foreign_keys = 0`, `BEGIN`} {
		mustExec(t, raw, stmt)
	}
	defer mustExec(t, raw, `ROLLBACK`)
	to := `'other://x'` // also as a remote, where other alone would be a directory
	if kind := texts(t, raw, `SELECT type FROM pragma_table_info('`+table+`') WHERE name = '`+column+`'`); kind[0] != "TEXT" {
		to = `COALESCE(` + column + `, 0) + 1`
	}
	mustExec(t, raw, `UPDATE `+table+` SET `+column+` = `+to)
	return missing(t, raw, d)
}

// oneOfEach is a database with a row in each table that is told of, all of them over.
func oneOfEach(t *testing.T) *db.DB {
	t.Helper()
	d, err := db.Open(filepath.Join(t.TempDir(), "stores"), db.Options{Machine: "01THIS", Label: "laptop"})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	at := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	if err := d.Tx(func(tx *db.Tx) error {
		p, err := tx.ProjectSeen("https://example.com/a/b", "/repo/.git", at)
		if err != nil {
			return err
		}
		if err := tx.SettingPut(db.Setting{Key: "policy", Value: []byte(`{"a":1}`), Stamp: 7, Machine: "01THIS"}); err != nil {
			return err
		}
		if _, err := tx.LimitPut(db.Limit{Subject: "anthropic", Value: []byte(`[{"kind":"x"}]`), Stamp: 8, Machine: "01THIS"}); err != nil {
			return err
		}
		b := db.Binding{ID: "b1", Name: "shop", Project: p.ID, State: "done", Round: 2, Doc: `{"name":"shop"}`, CreatedAt: at}
		if err := tx.BindingSave(db.BindingWrite{
			Binding: b,
			Rounds:  []db.Round{{BindingID: "b1", Number: 1, StartedAt: at, ClosedAt: &at, Outcome: "reported"}},
			Events:  []db.Event{{BindingID: "b1", Seq: 1, Round: 1, TS: at, Kind: "prompt", Direction: "to_runner", Entry: `{"seq":1}`}},
			Files:   []db.RoundFile{{Name: "001-report.md", Round: 1, Hash: strings.Repeat("a", 64), Bytes: 3, MTime: at}},
		}); err != nil {
			return err
		}
		if err := tx.BindingRemove("b1", at); err != nil {
			return err
		}
		if err := tx.ChainPut(db.ChainRow{ID: "c1", Name: "shop", Status: "done", Phase: "finished", Step: "x", Plan: 1, Plans: 1, CreatedAt: at, UpdatedAt: at}); err != nil {
			return err
		}
		if err := tx.ChainMembersPut("c1", []db.ChainMemberRow{{ChainID: "c1", Binding: "shop", Actor: "builder"}}); err != nil {
			return err
		}
		if err := tx.ChainCheckPut(db.ChainCheckRow{ChainID: "c1", Run: 1, Result: "green", Log: "/state/shop/001-check-001.log", CreatedAt: at}); err != nil {
			return err
		}
		return tx.ChainEventAppend("c1", db.ChainEventRow{TS: at, Event: `{"Log":"/state/shop/001-check-001.log"}`})
	}); err != nil {
		t.Fatalf("write one of each: %v", err)
	}
	return d
}

// TestWhatIsStillOpenIsComparedByWhatItTells: an open round is told at its beginning and when
// it waits for its owner, a running chain at its start, and the rest of them may change
// without news. Each case starts from a list that tells of all there is.
func TestWhatIsStillOpenIsComparedByWhatItTells(t *testing.T) {
	t.Parallel()
	d, err := db.Open(filepath.Join(t.TempDir(), "stores"), db.Options{Machine: "01THIS", Label: "laptop"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	at := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	binding := db.BindingWrite{
		Binding: db.Binding{ID: "b1", Name: "shop", State: "active", Round: 1, Doc: `{}`, CreatedAt: at},
		Rounds:  []db.Round{{BindingID: "b1", Number: 1, StartedAt: at, Outcome: "open"}},
	}
	raw := RawOpen(t, db.SharedPath(d.Dir()))
	untold := func(when, change string, want ...string) {
		t.Helper()
		if change != "" {
			mustExec(t, raw, change)
		}
		got, err := Untold(d)
		if err != nil || len(got) != len(want) {
			t.Fatalf("%s: untold %q, %v, want %q", when, got, err, want)
		}
		for i := range want {
			if !strings.Contains(got[i], want[i]) {
				t.Errorf("%s: untold %q, want it to name %q", when, got[i], want[i])
			}
		}
	}
	write := func(fn func(tx *db.Tx) error) {
		t.Helper()
		if err := d.Tx(fn); err != nil {
			t.Fatal(err)
		}
	}

	write(func(tx *db.Tx) error { return tx.BindingSave(binding) })
	untold("a round without a prompt", "")
	binding.Events = []db.Event{{BindingID: "b1", Seq: 1, Round: 1, TS: at, Kind: "prompt", Direction: "to_runner", Entry: `{"seq":1}`}}
	write(func(tx *db.Tx) error {
		if err := tx.BindingSave(binding); err != nil {
			return err
		}
		return tx.ChainPut(db.ChainRow{ID: "c1", Name: "shop", Status: "running", Phase: "build", Step: "x", Plan: 1, Plans: 1, CreatedAt: at, UpdatedAt: at})
	})
	untold("a started round and a chain", "")
	untold("news of neither", `UPDATE round SET switches = 3; UPDATE chain SET phase = 'review'`)
	untold("a round that waits", `UPDATE round SET needs_owner = 'why'`, "needs_owner")
	untold("a round that closed", `UPDATE round SET needs_owner = NULL; UPDATE binding SET round = 2`, "the end of round b1/1")
	untold("a chain with another name", `UPDATE binding SET round = 1; UPDATE chain SET name = 'other'`, "chain.name")

	write(func(tx *db.Tx) error {
		binding.Binding.Round, binding.Events = 2, nil
		return tx.BindingSave(binding)
	})
	untold("another event that is owed", `UPDATE chain SET name = 'shop'; UPDATE round SET owes_entry = 1;
		INSERT INTO event (binding_id, seq, round, ts, kind, direction, entry) VALUES ('b1', 2, 1, '', 'note', 'to_planner', '{}')`)
	untold("and one that nobody owes", `UPDATE round SET owes_entry = 0`, "2 rows of event")

	_ = raw.Close()
	if _, err := compare(raw, "01THIS", nil, false); err == nil {
		t.Error("a database that cannot be read has nothing untold")
	}
}

// TestTheWatchFailsABinaryForWhatIsMissing pins the exit code beside the child's test below.
func TestTheWatchFailsABinaryForWhatIsMissing(t *testing.T) {
	t.Parallel()
	for want, missing := range [][]string{nil, {"/a/stores: setting.value"}} {
		w := toldWatch{missing: missing}
		if got := w.check(); got != want {
			t.Errorf("check with %v missing = %d, want %d", missing, got, want)
		}
	}
}

const untoldRowEnv = "RELEVO_DBTEST_UNTOLD_ROW"

// TestMainFailsABinaryThatLeftARowUntold pins that Main acts on the record: the child's only
// test passes, so nothing but the watch can fail it.
func TestMainFailsABinaryThatLeftARowUntold(t *testing.T) {
	if os.Getenv(untoldRowEnv) != "" {
		d := oneOfEach(t)
		raw, err := db.OpenRaw(db.SharedPath(d.Dir()))
		if err != nil {
			t.Fatalf("OpenRaw: %v", err)
		}
		mustExec(t, raw, `UPDATE setting SET value = '{"a":2}'`)
		_ = raw.Close()
		return
	}
	child := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$")
	child.Env = append(os.Environ(), untoldRowEnv+"=1")
	out, err := child.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "PASS") || !strings.Contains(string(out), t.Name()) || !strings.Contains(string(out), "setting.value") {
		t.Errorf("a binary whose passing test left a row untold: %v, want a failure that names the column\n%s", err, out)
	}
}
