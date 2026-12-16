package convert

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/fuad-daoud/relevo/internal/convert/oldfixture"
	"github.com/fuad-daoud/relevo/internal/convert/oldschema"
)

// A table or column the reader does not know would be left behind without a
// word, so either file having one stops it, by name.
func TestAnUnknownTableOrColumnIsRefused(t *testing.T) {
	for _, tc := range []struct{ name, statement, say string }{
		{"a table", `CREATE TABLE surprise (a TEXT)`, "unknown table surprise"},
		{"a counter of an unknown table", `CREATE TABLE "` + engineCounter + `surprise" (value INTEGER PRIMARY KEY)`, "unknown table " + engineCounter + "surprise"},
		{"an empty view", `CREATE VIEW peek AS SELECT id FROM repo`, "unknown table peek"},
		{"a column", `ALTER TABLE binding ADD COLUMN mood TEXT`, "unknown column binding.mood"},
		{"a generated column", `ALTER TABLE round ADD COLUMN twice INTEGER GENERATED ALWAYS AS (number * 2) VIRTUAL`, "unknown column round.twice"},
		{"a table that went", `DROP TABLE ingest_cursor`, "no table ingest_cursor"},
		{"a column that went", `ALTER TABLE chains DROP COLUMN parent`, "no column chains.parent"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			oldfixture.Build(t, root, oldfixture.Spec{Extra: []string{tc.statement}})
			r, err := openOld(context.Background(), root)
			if err == nil {
				r.close()
			}
			if !errors.Is(err, errOldShape) || !strings.Contains(err.Error(), tc.say) {
				t.Errorf("err = %v, want one that says %q", err, tc.say)
			}
		})
	}
}

// A view whose table is gone breaks the list of columns half way. The tables
// listed by then are all that is expected, so the rest must not be missed.
func TestAShapeReadHalfWayIsAnError(t *testing.T) {
	root := t.TempDir()
	oldfixture.Build(t, root, oldfixture.Spec{Extra: []string{`CREATE VIEW lost AS SELECT a FROM nowhere`}})
	r, err := openOld(context.Background(), root)
	if err == nil {
		r.close()
	}
	if err == nil || !strings.Contains(err.Error(), "read the schema") || !strings.Contains(err.Error(), "relevo.db") {
		t.Errorf("err = %v, want one that names relevo.db", err)
	}
}

// The local file has the same schema and gets the same look.
func TestAnUnknownTableInTheLocalFileIsRefused(t *testing.T) {
	root, odd := t.TempDir(), t.TempDir()
	oldfixture.Build(t, root, oldfixture.Spec{})
	oldfixture.Build(t, odd, oldfixture.Spec{Extra: []string{`CREATE TABLE surprise (a TEXT)`}})
	copyFile(t, odd+"/relevo-local.db", root+"/relevo-local.db")
	if _, err := openOld(context.Background(), root); !errors.Is(err, errOldShape) || !strings.Contains(err.Error(), "relevo-local.db") {
		t.Errorf("err = %v, want %v for relevo-local.db", err, errOldShape)
	}
}

// The old engine's change log is in some files and gone from others, and where
// v0.27.3 dropped it the log's version is still there.
func TestTheEnginesOwnTablesAreNoReasonToRefuse(t *testing.T) {
	for name, spec := range map[string]oldfixture.Spec{
		"no log":        {Extra: []string{`ANALYZE`}},
		"a log":         {EngineLog: true, Extra: []string{`ANALYZE`}},
		"a dropped log": {EngineLog: true, Extra: []string{`DROP TABLE ` + cdcTable, `DROP TABLE "` + engineCounter + cdcTable + `"`}},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			oldfixture.Build(t, root, spec)
			mustOpen(t, root)
		})
	}
}

// The golden file is v0.27.3's own record of what its engine makes of a new
// file, the tables that engine adds by itself included. The reader must take
// exactly that, and the fixtures must be exactly that.
func TestTheShapeIsTheOneV0273Recorded(t *testing.T) {
	raw, err := os.ReadFile("testdata/schema-v0.27.3.golden")
	if err != nil {
		t.Fatal(err)
	}
	pool, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "golden.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pool.Close() }()
	for entry := range strings.SplitSeq(string(raw), "\n\n") {
		head, statement, _ := strings.Cut(strings.TrimSpace(entry), "\n")
		// SQLite makes sqlite_sequence itself, and refuses to be told to.
		if !strings.HasPrefix(head, "table ") || strings.HasPrefix(head, "table sqlite_sequence ") {
			continue
		}
		if _, err := pool.Exec(statement); err != nil {
			t.Fatalf("%s: %v", head, err)
		}
	}
	if err := checkShape(context.Background(), pool); err != nil {
		t.Error(err)
	}
	want, err := shapeOf(context.Background(), pool)
	if err != nil {
		t.Fatal(err)
	}
	if tables := strings.Count("\n"+string(raw), "\ntable "); len(want) != tables {
		t.Errorf("made %d tables of the %d recorded", len(want), tables)
	}
	root := t.TempDir()
	oldfixture.Build(t, root, oldfixture.Spec{})
	r := mustOpen(t, root)
	for name, file := range map[string]*sql.DB{"relevo.db": r.shared.pool, "relevo-local.db": r.local.pool} {
		got, err := shapeOf(context.Background(), file)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("the fixture's %s has the shape\n%v\nwant\n%v", name, got, want)
		}
	}
}

// The declared keys are what pairs a row with its twin in the other file, so
// each must be the table's own.
func TestDeclaredKeysAreTheSchemas(t *testing.T) {
	root := t.TempDir()
	oldfixture.Build(t, root, oldfixture.Spec{})
	r := mustOpen(t, root)
	for _, table := range oldTables {
		var keys []string
		for _, col := range columnsOf(t, r.shared.pool, table.name) {
			if col.key {
				keys = append(keys, col.name)
			}
		}
		want := slices.Clone(table.key)
		sort.Strings(keys)
		sort.Strings(want)
		if !slices.Equal(keys, want) {
			t.Errorf("%s: key %v, the schema says %v", table.name, want, keys)
		}
	}
}

// Every cell of every table gets a value of its own, and each must come back
// out, whichever file the row is in.
func TestEveryColumnOfEveryTableIsRead(t *testing.T) {
	probe := t.TempDir()
	oldfixture.Build(t, probe, oldfixture.Spec{})
	pool := mustOpen(t, probe).shared.pool

	want := map[string]map[string]any{}
	var rows []oldfixture.Row
	serial := 0
	for _, table := range oldTables {
		values := map[string]any{}
		for _, col := range columnsOf(t, pool, table.name) {
			serial++
			switch col.kind {
			case "INTEGER":
				values[col.name] = int64(1000 + serial)
			case "REAL":
				values[col.name] = float64(serial) + 0.1
			case "BLOB":
				values[col.name] = []byte(fmt.Sprintf("bytes %d \xff", serial))
			case "TEXT":
				// Invalid text too must come out as it went in.
				values[col.name] = fmt.Sprintf("text %d \xff", serial)
			default:
				t.Fatalf("%s.%s is %q", table.name, col.name, col.kind)
			}
		}
		for _, codec := range table.codecs {
			values[codec] = int64(0)
		}
		switch table.name {
		case "config_meta":
			values["id"] = int64(1) // the only one the schema allows
		case "schema_version":
			values["version"] = int64(0) // the others are taken, and a higher one is another version
		}
		want[table.name] = values
		rows = append(rows, oldfixture.Row{Table: table.name, Values: values})
	}

	for name, spec := range map[string]oldfixture.Spec{
		"in the shared file": {Shared: rows, KeepOutbox: true},
		"in the local file":  {Local: rows, KeepOutbox: true},
		"in the only file":   {Shared: rows, KeepOutbox: true, NoLocalFile: true},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			oldfixture.Build(t, root, spec)
			r := mustOpen(t, root)
			for _, table := range oldTables {
				read, _ := rowsOf(t, r, table.name)
				found := slices.ContainsFunc(read, func(row oldRow) bool {
					got := map[string]any{}
					for _, col := range row.table.cols {
						got[col] = row.cell(col)
					}
					return reflect.DeepEqual(got, want[table.name])
				})
				if !found {
					t.Errorf("%s: the row did not come back: %v", table.name, want[table.name])
				}
			}
		})
	}
}

// SCOPES.md is where the old version wrote down which file holds what. Every
// table it names local must be read so, and none it names shared.
func TestScopesFollowTheOldVersionsOwnList(t *testing.T) {
	raw, err := fs.ReadFile(oldschema.Files, "SCOPES.md")
	if err != nil {
		t.Fatal(err)
	}
	section := func(title string) string {
		_, rest, ok := strings.Cut(string(raw), "\n## "+title)
		if !ok {
			t.Fatalf("SCOPES.md has no section %q", title)
		}
		body, _, _ := strings.Cut(rest, "\n## ")
		return body
	}
	named := func(text, pattern string) map[string]bool {
		out := map[string]bool{}
		for _, m := range regexp.MustCompile(pattern).FindAllStringSubmatch(text, -1) {
			if _, err := oldTableNamed(m[1]); err == nil {
				out[m[1]] = true
			}
		}
		return out
	}
	shared := named(section("Shared history"), "(?m)^\\| (?:mirror )?`(\\w+)`")
	local := named(section("Machine-local, never synced")+section("Per-user config"), "(?m)^- `(\\w+)`")
	// The document speaks of these as local without listing them.
	for _, name := range strings.Fields(`config_local config_write_stamp shared_applied shared_export_state shared_outbox
		shared_pending sync_signed_from`) {
		local[name] = true
	}
	for _, table := range oldTables {
		switch {
		case table.name == "schema_version":
		case shared[table.name] == local[table.name]:
			t.Errorf("%s: SCOPES.md names it shared %v and local %v", table.name, shared[table.name], local[table.name])
		case shared[table.name] != (table.scope == scopeShared):
			t.Errorf("%s is read with scope %d, SCOPES.md names it shared: %v", table.name, table.scope, shared[table.name])
		}
	}
}

type column struct {
	name, kind string
	key        bool
}

func columnsOf(t *testing.T, pool *sql.DB, table string) []column {
	t.Helper()
	rows, err := pool.Query(`SELECT name, type, pk FROM pragma_table_xinfo(?)`, table)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var out []column
	for rows.Next() {
		var c column
		var pk int
		if err := rows.Scan(&c.name, &c.kind, &pk); err != nil {
			t.Fatal(err)
		}
		c.key = pk > 0
		out = append(out, c)
	}
	if err := rows.Err(); err != nil || len(out) == 0 {
		t.Fatalf("columns of %s: %d, %v", table, len(out), err)
	}
	return out
}
