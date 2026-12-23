package convert

import (
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/fuad-daoud/relevo/internal/convert/oldfixture"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/db/dbtest"
)

// openStores opens converted stores as relevo does.
func openStores(t *testing.T, dir string) *db.DB {
	t.Helper()
	d, err := db.Open(dir, db.Options{Machine: oldfixture.Self})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d
}

// keysOf is the first column of a statement's rows.
func keysOf(t *testing.T, dir, statement string) []string {
	t.Helper()
	var out []string
	for _, row := range all(t, db.SharedPath(dir), statement) {
		out = append(out, row.text("key"))
	}
	return out
}

// TestTheOpenedListTellsOfThisMachinesRowsAlone holds the list against the rows it must
// tell of, read with other words than the opening's own. The whole list is checked from
// number 1 as another machine would.
func TestTheOpenedListTellsOfThisMachinesRowsAlone(t *testing.T) {
	dir, _ := mustConvert(t, fixture(t, everything(t)))
	got := map[string][]string{}
	for _, e := range dbtest.Entries(t, openStores(t, dir)) {
		got[string(e.Kind)] = append(got[string(e.Kind)], e.Key)
	}
	const self, own = ` machine = '` + oldfixture.Self + `'`, ` machine = '` + oldfixture.Self + `' AND owner = ''`
	for kind, statement := range map[string]string{
		"machine": `SELECT id AS key FROM machine WHERE id = '` + oldfixture.Self + `'`,
		// What only a client's work is of is no news of this machine.
		"project": `SELECT id AS key FROM project p WHERE` + self + ` AND (EXISTS (SELECT 1 FROM binding WHERE project = p.id AND owner = '')
			OR EXISTS (SELECT 1 FROM chain WHERE project = p.id AND owner = '') OR NOT EXISTS (SELECT 1 FROM binding WHERE project = p.id))`,
		"setting": `SELECT key FROM setting WHERE` + self,
		// What a server keeps for its clients is for none of this owner's other machines.
		"limit":   `SELECT scope || '/' || subject AS key FROM usage_limit WHERE` + self + ` AND scope <> 'serve'`,
		"binding": `SELECT id AS key FROM binding WHERE` + own,
		"chain":   `SELECT id AS key FROM chain WHERE` + own,
		// A round that began and neither ended nor waits for its owner is told as one that
		// was sent; one nothing was sent for is no news.
		"round": `SELECT binding_id || '/' || number AS key FROM round r WHERE binding_id IN (SELECT id FROM binding WHERE` + own + `)
			AND (outcome <> 'open' OR needs_owner IS NOT NULL OR EXISTS (SELECT 1 FROM event e WHERE e.binding_id = r.binding_id AND e.round = r.number AND e.kind IN ('plan', 'prompt')))`,
	} {
		want := keysOf(t, dir, statement)
		if len(want) == 0 {
			t.Fatalf("the fixture has no %s of this machine", kind)
		}
		told := slices.Sorted(slices.Values(got[kind]))
		if slices.Sort(want); !slices.Equal(told, want) {
			t.Errorf("%s: the list tells of %q, want %q", kind, told, want)
		}
		delete(got, kind)
	}
	if len(got) > 0 {
		t.Errorf("the list also tells of %v", got)
	}
	for _, statement := range []string{`SELECT id AS key FROM binding WHERE machine <> '` + oldfixture.Self + `'`, `SELECT id AS key FROM binding WHERE owner <> ''`,
		`SELECT subject AS key FROM usage_limit WHERE scope = 'serve' AND` + self} {
		if len(keysOf(t, dir, statement)) == 0 {
			t.Errorf("the fixture has nothing the list must leave out: %s", statement)
		}
	}
}

// TestTheListIsInTheOrderThingsWereMade: a binding is told before its rounds and before
// every binding that was made later.
func TestTheListIsInTheOrderThingsWereMade(t *testing.T) {
	dir, _ := mustConvert(t, fixture(t, everything(t)))
	made := map[string]string{}
	for _, row := range all(t, db.SharedPath(dir), `SELECT 'binding ' || id AS what, created_at AS at FROM binding
		UNION ALL SELECT 'chain ' || id, created_at FROM chain
		UNION ALL SELECT 'round ' || r.binding_id || '/' || r.number, MAX(r.started_at, b.created_at) FROM round r JOIN binding b ON b.id = r.binding_id`) {
		made[row.text("what")] = row.text("at")
	}
	last, kinds := "", []string{}
	for _, e := range dbtest.Entries(t, openStores(t, dir)) {
		at, work := made[string(e.Kind)+" "+e.Key]
		if work && at < last {
			t.Errorf("%s %s of %s comes after one of %s", e.Kind, e.Key, at, last)
		}
		last = max(last, at)
		kind := string(e.Kind)
		if work {
			kind = "work"
		}
		if len(kinds) == 0 || kinds[len(kinds)-1] != kind {
			kinds = append(kinds, kind)
		}
	}
	if want := []string{"machine", "project", "setting", "limit", "work"}; !slices.Equal(kinds, want) {
		t.Errorf("the list has %v, want %v", kinds, want)
	}
}

// everyRow is every row of both databases in dir, as text.
func everyRow(t *testing.T, dir string) map[string]bool {
	t.Helper()
	out := map[string]bool{}
	for _, path := range []string{db.SharedPath(dir), db.PrivatePath(dir)} {
		for _, table := range all(t, path, `SELECT name FROM sqlite_schema WHERE type = 'table' AND name NOT LIKE 'sqlite_%'`) {
			for _, row := range all(t, path, `SELECT * FROM "`+table.text("name")+`"`) {
				var cells []string
				for _, col := range slices.Sorted(maps.Keys(row)) {
					cells = append(cells, fmt.Sprintf("%s=%v", col, row[col]))
				}
				out[table.text("name")+" "+strings.Join(cells, " ")] = true
			}
		}
	}
	return out
}

// TestOpeningTheListChangesNothingThatWasCompared: the opening writes to stores that were
// already compared, so what it may write there is written down here row by row.
func TestOpeningTheListChangesNothingThatWasCompared(t *testing.T) {
	for name, spec := range map[string]func(testing.TB) oldfixture.Spec{"with a key": everything, "without a key": withoutKey} {
		t.Run(name, func(t *testing.T) {
			var before map[string]bool
			root := fixture(t, spec(t))
			dir, _, err := convertTo(t, root, func(step string) error {
				if step == StepCompared {
					before = everyRow(t, filepath.Join(root, ".stores.building-test"))
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			after := everyRow(t, dir)
			var gone, come []string
			for row := range before {
				if !after[row] {
					gone = append(gone, row)
				}
			}
			for row := range after {
				if !before[row] {
					come = append(come, row)
				}
			}
			if len(gone) != 1 || !strings.HasPrefix(gone[0], "machine ") || !strings.Contains(gone[0], oldfixture.Self) {
				t.Errorf("the opening took away %q, want this machine's row alone", gone)
			}
			allowed := []string{"machine ", "list ", "entry ", "setting key=order/", "store_meta key=own_list ", "store_meta key=converted_"}
			if name == "without a key" {
				allowed = append(allowed, "secret name=client.key ")
			}
			for _, row := range come {
				if !slices.ContainsFunc(allowed, func(prefix string) bool { return strings.HasPrefix(row, prefix) }) {
					t.Errorf("the opening wrote %s", row)
				}
			}
		})
	}
}

func withoutKey(t testing.TB) oldfixture.Spec {
	s := everything(t)
	s.Local = slices.DeleteFunc(s.Local, func(r oldfixture.Row) bool { return r.Table == "secret" && r.Values["name"] == "client.key" })
	return s
}

// TestTheListTellsTheOrderOfTheSettings: the old version kept the order of candidates in
// each row's place. Other machines only learn of it from an entry of its own.
func TestTheListTellsTheOrderOfTheSettings(t *testing.T) {
	dir, _ := mustConvert(t, fixture(t, everything(t)))
	for _, e := range dbtest.Entries(t, openStores(t, dir)) {
		if e.Kind == "setting" && e.Key == "order/candidates" {
			return
		}
	}
	t.Error("no entry tells the order of the candidates")
}

// TestAListThatCannotBeOpenedEndsTheConversion breaks what the opening needs, after the
// comparison: neither may leave stores marked as whole.
func TestAListThatCannotBeOpenedEndsTheConversion(t *testing.T) {
	const noEntry = `CREATE TRIGGER t BEFORE INSERT ON entry BEGIN SELECT RAISE(ABORT, 'no room'); END`
	for name, tc := range map[string]struct {
		spec      func(testing.TB) oldfixture.Spec
		orders    bool
		path      func(string) string
		statement string
	}{
		"the key":   {everything, true, db.PrivatePath, `UPDATE secret SET value = X'00' WHERE name = 'client.key'`},
		"the order": {everything, true, db.SharedPath, `CREATE TRIGGER t BEFORE INSERT ON setting BEGIN SELECT RAISE(ABORT, 'no room'); END`},
		"the list":  {everything, true, db.SharedPath, noEntry},
		// The first write opens the list by itself. Without an order to write there is
		// none before the opening, which then is what fails.
		"the list, with no order to write": {oldfixture.Zen, false, db.SharedPath, noEntry},
		"the file":                         {everything, true, db.SharedPath, `PRAGMA user_version = 99`},
	} {
		t.Run(name, func(t *testing.T) {
			root := fixture(t, tc.spec(t))
			dir, _, err := convertTo(t, root, func(step string) error {
				if step == StepCompared {
					building := filepath.Join(root, ".stores.building-test")
					if in := keysOf(t, building, `SELECT key FROM setting WHERE key LIKE 'candidates/%' OR key LIKE 'accounts/%'`); (len(in) > 0) != tc.orders {
						t.Errorf("the stores have %q, want any: %v", in, tc.orders)
					}
					write(t, tc.path(building), tc.statement)
				}
				return nil
			})
			if err == nil || !strings.HasPrefix(err.Error(), "open the list of changes: ") || marked(t, dir) {
				t.Errorf("convert = %v, marked %v", err, marked(t, dir))
			}
		})
	}
}
