package convert

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/convert/oldfixture"
	"github.com/fuad-daoud/relevo/internal/db"
)

// prepared is a builder of the stores for root, which are still empty.
func prepared(t *testing.T, root string) *builder {
	t.Helper()
	ctx := context.Background()
	old, err := openOld(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(old.close)
	o := Options{Root: root, Now: clock}.withDefaults()
	b := &builder{old: old, dir: filepath.Join(t.TempDir(), ".stores"), serve: o.ServeRoot, now: o.Now(), progress: o.Progress,
		rep: &Report{Counts: map[string]int{}, Dropped: map[string]int{}, Changed: map[string]int{}}}
	if err := b.prepare(ctx); err != nil {
		t.Fatal(err)
	}
	return b
}

// A disk can be full at any row. One that was not written must end the conversion,
// whichever table it is of: the comparison is no reason to go on.
func TestARowThatCannotBeWrittenIsAnError(t *testing.T) {
	root := fixture(t, everything(t))
	whole, _ := mustConvert(t, fixture(t, everything(t)))
	for _, pathOf := range []func(string) string{db.SharedPath, db.PrivatePath} {
		pool, err := db.OpenRaw(pathOf(whole))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = pool.Close() }()
		tables, err := query(context.Background(), pool, `SELECT name FROM sqlite_schema WHERE type = 'table' AND name NOT LIKE 'sqlite_%'`)
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range tables {
			table := row.text("name")
			if one(t, pathOf(whole), `SELECT COUNT(*) AS n FROM "`+table+`"`)["n"] == int64(0) {
				continue // nothing old goes there
			}
			t.Run(table, func(t *testing.T) {
				t.Parallel()
				b := prepared(t, root)
				write(t, pathOf(b.dir), `CREATE TRIGGER full BEFORE INSERT ON "`+table+`" BEGIN SELECT RAISE(ABORT, 'no room'); END`)
				err := b.write(context.Background())
				if err == nil || !strings.Contains(err.Error(), "no room") || !strings.Contains(err.Error(), "write "+table) {
					t.Errorf("write = %v", err)
				}
			})
		}
	}
}

// A folder of the old version that cannot be read may hold a round's only report.
// Neither half may take it for an empty one.
func TestWhatCannotBeReadOnTheDiskIsAnError(t *testing.T) {
	s := everything(t)
	s.Loose["api/004-work/a.txt"], s.Loose["api/out/004-b.md"] = []byte("a"), []byte("b")
	client := filepath.Join("serve", "bindings")
	for _, name := range []string{"api/004-work", "api/004-work/a.txt", "api/out", "api", client, "a client"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := fixture(t, s)
			dir, _ := mustConvert(t, root)
			stores := filepath.Join(t.TempDir(), "stores")
			if err := os.Rename(dir, stores); err != nil {
				t.Skip(err)
			}
			path := filepath.Join(root, filepath.FromSlash(name))
			if name == "a client" {
				clients, err := os.ReadDir(filepath.Join(root, client))
				if err != nil || len(clients) == 0 {
					t.Fatalf("the fixture has no client: %v", err)
				}
				path = filepath.Join(root, client, clients[0].Name())
			}
			was, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(path, 0); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(path, was.Mode()) })
			if f, err := os.Open(path); err == nil {
				_ = f.Close()
				t.Skip("everything can be read here")
			}
			if _, err := compareOnce(root, stores); !errors.Is(err, fs.ErrPermission) {
				t.Errorf("compare = %v", err)
			}
			if _, _, err := convertTo(t, root, func(step string) error { return errors.New("went on to " + step) }); !errors.Is(err, fs.ErrPermission) {
				t.Errorf("convert = %v", err)
			}
		})
	}
}

// Each pair says the same, or does not, in one of the spellings the old version had.
func TestWhatCountsAsTheSame(t *testing.T) {
	number := func(text string) any { return json.Number(text) }
	for name, tc := range map[string]struct{ got, want bool }{
		"a number as text":                      {sameStored(int64(5), "5"), true},
		"a decimal as text":                     {sameStored(0.1, "0.10"), true},
		"two whole numbers that are one double": {sameStored(int64(9007199254740993), "9007199254740992"), false},
		"a number and a word":                   {sameStored(int64(5), "five"), false},
		"nothing and an empty text":             {sameStored(nil, ""), false},
		"a repaired text":                       {sameStored("a�b", "a\xff\xfeb"), true},
		"a repaired text, one for each byte":    {sameStored("a��b", "a\xff\xfeb"), true},
		"a text that was not repaired":          {sameStored("a�b", "axb"), false},
		"a list with one less":                  {equalValues([]any{number("1")}, []any{number("1"), number("2")}), false},
		"a list with another":                   {equalValues([]any{number("1")}, []any{number("2")}), false},
		"a list and an object":                  {equalValues([]any{}, map[string]any{}), false},
		"objects with other keys":               {equalValues(map[string]any{"a": nil}, map[string]any{"b": nil}), false},
		"a column and a list":                   {columnHolds("x", []any{"x"}), false},
		"a column and its number":               {columnHolds(int64(5), number("5.0")), true},
		"a column that is empty":                {columnHolds(nil, number("5")), false},
		"built, a column and a list":            {columnIn("x", []any{"x"}), false},
		"built, a column and its number":        {columnIn(int64(5), number("5")), true},
		"built, a column and no JSON":           {rowSays("x", json.RawMessage(`{`)), false},
		"built, a column and an object":         {rowSays("x", json.RawMessage(`{}`)), false},
		"a patch that takes something away":     {equalValues(patched(map[string]any{"a": "1", "b": "2"}, map[string]any{"a": nil}), map[string]any{"b": "2"}), true},
		"a patch with another field inside":     {holdsPatch(map[string]any{"a": map[string]any{"b": "1"}}, map[string]any{"a": map[string]any{"b": "2"}}), false},
	} {
		if tc.got != tc.want {
			t.Errorf("%s: %v, want %v", name, tc.got, tc.want)
		}
	}
}

// A document with one key twice holds a value that a decoder never shows.
func TestADocumentIsReadWholeOrNotAtAll(t *testing.T) {
	for _, text := range []string{`{"a":1,"a":2}`, `{"a":`, `{"a":[1,}`, `[1,2`, `{"a":1`, `{"a":1} {}`, `{,}`} {
		if v, err := document(text); err == nil {
			t.Errorf("document(%s) = %v", text, v)
		}
	}
}

// Two old rows that would be one new row are a loss, even where the new one is right.
func TestTwoOldRowsForOneNewAreADifference(t *testing.T) {
	c, want := &comparer{}, expected{}
	c.add(want, "kv", "a", map[string]any{"value": 1})
	c.add(want, "kv", "a", map[string]any{"value": 1})
	if len(c.found) != 1 || c.found[0].Key != "a" {
		t.Errorf("found %v", c.found)
	}
}

// Settings of this machine that were still in the shared half stand below those it
// had already: the old version asked its own first.
func TestOwnSettingsStandAboveTheSharedOnes(t *testing.T) {
	for _, tc := range [][3]string{
		{`{"a":{"x":1,"y":1}}`, `{"a":{"y":2}}`, `{"a":{"x":1,"y":2}}`},
		{`{"a":{"x":1}}`, `{"a":7}`, `{"a":7}`},
		{`{"a":7}`, `{"a":{"x":1}}`, `{"a":{"x":1}}`},
	} {
		got, err := underPatch(json.RawMessage(tc[0]), json.RawMessage(tc[1]))
		if err != nil || string(got) != tc[2] {
			t.Errorf("%s under %s = %s, %v", tc[0], tc[1], got, err)
		}
	}
}

// An edit whose time nobody wrote down must lose to every other one.
func TestAnEditWithoutATimeIsTheOldest(t *testing.T) {
	if s, err := stampOf(time.Time{}); s != 0 || err != nil {
		t.Errorf("stampOf nothing = %v, %v", s, err)
	}
	if s, err := stampOf(oldfixture.Start); s.Time() != oldfixture.Start.UTC().Truncate(time.Millisecond).Local() || err != nil {
		t.Errorf("stampOf = %v, %v", s.Time(), err)
	}
}

func TestANameThatClashesStaysInItsFolder(t *testing.T) {
	for _, tc := range []struct {
		name string
		n    int
		want string
	}{{"001-a.md", 1, "001-a.history.md"}, {"001-a.md", 2, "001-a.history2.md"}, {"001-a", 1, "001-a.history"}, {"001-a.d/b", 1, "001-a.d/b.history"},
		{"001-a.history.md", 1, "001-a.history.history.md"}, {"001-a.history2", 1, "001-a.history.history2"}, {"001-a.history", 2, "001-a.history2.history"}, {"001-a.b.c", 12, "001-a.b.history12.c"}} {
		if got := historyName(tc.name, tc.n); got != tc.want {
			t.Errorf("historyName(%s, %d) = %s, want %s", tc.name, tc.n, got, tc.want)
		}
		// Each half finds the name again in its own way.
		if built, compared := beforeClash(tc.want), clashed.ReplaceAllString(tc.want, "$1"); built != tc.name || compared != tc.name {
			t.Errorf("%s was %s for the build and %s for the comparison, want %s", tc.want, built, compared, tc.name)
		}
	}
	for _, name := range []string{"001-report.md", "001-history.md", "001-a.history.d/b.md", "001-a.historical.md", "001-a.history.tar.gz", "001-a"} {
		if built, compared := beforeClash(name), clashed.ReplaceAllString(name, "$1"); built != name || compared != name {
			t.Errorf("%s, which never clashed, was %s for the build and %s for the comparison", name, built, compared)
		}
	}
}

// A record can hold a field under its old name and under the new one. The new version
// reads one of them, and the other is kept beside.
func TestAFieldUnderBothItsNamesIsKeptTwice(t *testing.T) {
	root := fixture(t, oldfixture.Spec{Shared: []oldfixture.Row{row("binding_record", fieldz{"id": "rec", "name": "x", "state": "done", "created_at": later(0), "updated_at": later(0),
		"record_json": `{"format":3,"name":"x","state":"done","cwd":"/w","role":"from before","actor":"of today"}`})}})
	dir, _ := mustConvert(t, root)
	got := one(t, db.SharedPath(dir), `SELECT doc ->> '$.actor' AS actor, old_row -> '$.record_json' AS aside FROM binding`)
	if got["actor"] != "of today" || !strings.Contains(got.text("aside"), "from before") {
		t.Errorf("got %v", got)
	}
}
