package convert

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/fuad-daoud/relevo/internal/db"
)

// damage is one thing that went wrong between the build and the comparison, and what
// the comparison must name.
type damage struct {
	name, table, key string
	do               func(t *testing.T, dir string)
}

// TestConvertDetectsEveryKindOfLoss changes one thing at a time in stores that were
// just built: a row of each table, a value in each column, a file. The tables and
// columns come from the schema, so a new one joins by itself, and fails here until
// the comparison knows it and the fixture fills it.
func TestConvertDetectsEveryKindOfLoss(t *testing.T) {
	root := fixture(t, everything(t))
	_, _, err := convertTo(t, root, func(step string) error {
		if step != StepBuilt {
			return errors.New("compared no damage")
		}
		built := filepath.Join(root, ".stores.building-test")
		if found, err := compareOnce(root, built); err != nil || len(found) > 0 {
			t.Fatalf("before any damage: %v, %v", found, err)
		}
		all := damages(t, built)
		t.Run("damage", func(t *testing.T) {
			for _, d := range all {
				t.Run(d.name, func(t *testing.T) {
					t.Parallel()
					dir := filepath.Join(t.TempDir(), "stores")
					if err := os.CopyFS(dir, os.DirFS(built)); err != nil {
						t.Fatal(err)
					}
					d.do(t, dir)
					found, err := compareOnce(root, dir)
					if err != nil {
						t.Fatal(err)
					}
					if !slices.ContainsFunc(found, func(f Difference) bool {
						return f.Table == d.table && strings.Contains(f.Key, d.key)
					}) {
						t.Errorf("no difference names %s %q: %v", d.table, d.key, found)
					}
				})
			}
		})
		return errors.New("enough")
	})
	if err == nil || err.Error() != "enough" {
		t.Fatalf("convert: %v", err)
	}
}

// TestConvertRefusesStoresThatDiffer is the same through the whole conversion.
func TestConvertRefusesStoresThatDiffer(t *testing.T) {
	dir, rep, err := convertTo(t, released(t), func(step string) error {
		if step != StepBuilt {
			t.Errorf("went on to %q", step)
		}
		return nil
	}, func(t testing.TB, dir string) {
		change(t, db.SharedPath(dir), `UPDATE round SET model = 'x' WHERE number = 1 AND binding_id = (SELECT MIN(binding_id) FROM round)`)
	})
	if !errors.Is(err, ErrDifferent) || len(rep.Differences) != 1 || rep.Differences[0].Table != "round" || rep.Differences[0].Field != "model" {
		t.Errorf("convert = %v, %v", rep.Differences, err)
	}
	pool, openErr := db.OpenRaw(db.SharedPath(dir))
	if openErr != nil {
		t.Fatal(openErr)
	}
	defer func() { _ = pool.Close() }()
	if rows, err := query(context.Background(), pool, `SELECT * FROM store_meta WHERE key LIKE 'converted%'`); err != nil || len(rows) > 0 {
		t.Errorf("stores that differ are marked as whole: %v, %v", rows, err)
	}
}

func change(t testing.TB, path, statement string, args ...any) {
	t.Helper()
	pool, err := sql.Open("sqlite", "file:"+filepath.ToSlash(path)+"?_pragma=foreign_keys(0)&_pragma=ignore_check_constraints(1)")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pool.Close() }()
	res, err := pool.ExecContext(context.Background(), statement, args...)
	if err != nil {
		t.Fatalf("%s: %v", statement, err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		t.Fatalf("%s changed %d rows", statement, n)
	}
}

// alwaysEmpty are filled by machines that are paired and exchange changes, which no old one did,
// and by processes relevo started.
var alwaysEmpty = []string{"setting_conflict", "list", "entry", "peer", "peer_head", "invite", "runner"}

func damages(t *testing.T, dir string) []damage {
	t.Helper()
	var out []damage
	for _, path := range []string{db.SharedPath(dir), db.PrivatePath(dir)} {
		pool, err := db.OpenRaw(path)
		if err != nil {
			t.Fatal(err)
		}
		tables, err := query(context.Background(), pool, `SELECT name FROM sqlite_schema WHERE type = 'table' AND name NOT LIKE 'sqlite_%' ORDER BY name`)
		if err != nil {
			t.Fatal(err)
		}
		for _, table := range tables {
			if name := table.text("name"); !slices.Contains(alwaysEmpty, name) {
				out = append(out, tableDamages(t, pool, filepath.Base(path), name)...)
			}
		}
		if err := pool.Close(); err != nil {
			t.Fatal(err)
		}
	}
	return append(append(out, fileDamages(t, dir)...), craftedDamages(t)...)
}

// tableDamages deletes each row of a table once, and changes each column once in a row
// that has a value there and once in a row that has none.
func tableDamages(t *testing.T, pool *sql.DB, file, table string) []damage {
	t.Helper()
	ctx := context.Background()
	infos, err := query(ctx, pool, `SELECT name, type, pk FROM pragma_table_info(?) ORDER BY cid`, table)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := query(ctx, pool, `SELECT rowid AS the_row, * FROM "`+table+`"`)
	if err != nil || len(rows) == 0 {
		t.Fatalf("the fixture fills no row of %s: %v", table, err)
	}
	var key []string
	for _, info := range infos {
		if info.number("pk") > 0 {
			key = append(key, info.text("name"))
		}
	}
	named := func(r newRow) string {
		if table == "live" {
			return r.text("binding_id")
		}
		return keyOfRow(r, key)
	}
	var out []damage
	for _, r := range slices.CompactFunc([]newRow{rows[0], rows[len(rows)-1]}, func(a, b newRow) bool { return a["the_row"] == b["the_row"] }) {
		out = append(out, damage{name: table + "/a row/" + named(r), table: table, do: func(t *testing.T, dir string) {
			change(t, filepath.Join(dir, file), `DELETE FROM "`+table+`" WHERE rowid = ?`, r["the_row"])
		}})
	}
	out = append(out, oneMore(table, file, infos, rows[0], key))
	for _, info := range infos {
		col := info.text("name")
		with := slices.IndexFunc(rows, func(r newRow) bool { return r[col] != nil })
		without := slices.IndexFunc(rows, func(r newRow) bool { return r[col] == nil })
		if with < 0 && !slices.Contains(neverSaid, table+"."+col) {
			t.Errorf("the fixture has no value for %s.%s", table, col)
		}
		for _, i := range []int{with, without} {
			if i < 0 {
				continue
			}
			to := another(rows[i][col], info.text("type"))
			out = append(out, damage{name: fmt.Sprintf("%s/%s/%s/%v", table, col, named(rows[i]), rows[i][col] == nil), table: table, do: func(t *testing.T, dir string) {
				change(t, filepath.Join(dir, file), `UPDATE "`+table+`" SET "`+col+`" = ? WHERE rowid = ?`, to, rows[i]["the_row"])
			}})
		}
	}
	return out
}

// oneMore adds a row that no old one stands for: a copy under another key.
func oneMore(table, file string, infos []newRow, row newRow, key []string) damage {
	var cols, marks []string
	var args []any
	for _, info := range infos {
		col := info.text("name")
		v := row[col]
		if slices.Contains(key, col) || slices.Contains([]string{"name", "origin_url", "session_id"}, col) {
			v = another(v, info.text("type")) // the second ones are unique as well
		}
		cols, marks, args = append(cols, `"`+col+`"`), append(marks, "?"), append(args, v)
	}
	return damage{name: table + "/one more", table: table, do: func(t *testing.T, dir string) {
		change(t, filepath.Join(dir, file), `INSERT INTO "`+table+`" (`+strings.Join(cols, ", ")+`) VALUES (`+strings.Join(marks, ", ")+`)`, args...)
	}}
}

// craftedDamages are those that leave every row and column in its place and say
// something else all the same.
func craftedDamages(t *testing.T) []damage {
	t.Helper()
	var out []damage
	shared := func(name, table, key, statement string) {
		out = append(out, damage{name: name, table: table, key: key, do: func(t *testing.T, dir string) { change(t, db.SharedPath(dir), statement) }})
	}
	out = append(out, damage{name: "runner/one of nobody", table: "runner", do: func(t *testing.T, dir string) {
		change(t, db.PrivatePath(dir), `INSERT INTO runner (binding_id, round, part, owner, token, unit, site, state, log_path, at) VALUES ('b', 1, 'round', '', 't', '', 's', 'running', '', '')`)
	}})
	shared("list/one of nobody", "list", "l1", `INSERT INTO list (id, machine, public_key) VALUES ('l1', 'm1', 'k')`)
	shared("entry/one of nobody", "entry", "", `INSERT INTO entry (list, number, at, kind, key, value, files, hash, signature, applied)
		VALUES ('l1', 1, '', 'setting', 'k', x'00', '[]', x'00', x'00', 1)`)
	private := func(name, table, key, statement string) {
		out = append(out, damage{name: name, table: table, key: key, do: func(t *testing.T, dir string) { change(t, db.PrivatePath(dir), statement) }})
	}
	private("peer/one of nobody", "peer", "m1", `INSERT INTO peer (machine, dials, paired_at) VALUES ('m1', 0, '')`)
	private("peer_head/one of nobody", "peer_head", "m1 l1", `INSERT INTO peer_head (machine, list, number) VALUES ('m1', 'l1', 1)`)
	private("invite/one of nobody", "invite", "i1", `INSERT INTO invite (id, code, expires_at) VALUES ('i1', x'00', '')`)
	binding := func(name, set, id string) {
		shared("binding/"+name, "binding", id, `UPDATE binding SET `+set+` WHERE id = '`+id+`'`)
	}
	binding("left over that was never there", `old_row = json_set(old_row, '$.record_json.new', 1)`, "rec-full")
	binding("live left over that was never there", `old_row = json_set(old_row, '$.live.new', 1)`, "rec-full")
	binding("left over with another value", `old_row = json_set(old_row, '$.record_json."nobody.knows"', 1, '$.record_json.from_the_future', 2)`, "rec-full")
	binding("an unknown value of the record", `old_row = json_set(old_row, '$.record_json."runner.nobody_knows"', 'x')`, "rec-full")
	binding("left over that has a place", `old_row = json_set(old_row, '$.record_json.round', doc -> '$.round'), doc = json_set(doc, '$.round', 99)`, "rec-full")
	binding("left over is gone", `old_row = json_remove(old_row, '$.record_json')`, "rec-full")
	binding("left over of an unknown kind", `old_row = json_set(old_row, '$.more', 1)`, "rec-full")
	binding("another history", `old_row = json_set(old_row, '$.history.id', 'his-api')`, "rec-full")
	shared("binding/no history", "binding", "his-full", `UPDATE binding SET old_row = json_remove(old_row, '$.history') WHERE id = 'rec-full'`)
	binding("a history that is not there", `old_row = json_set(old_row, '$.history.id', 'his-none')`, "rec-full")
	binding("a column of the history", `old_row = json_set(old_row, '$.history.archive_path', 'x')`, "rec-full")
	binding("no column of the history", `old_row = json_remove(old_row, '$.history.archive_path')`, "rec-full")
	binding("an empty value of the record", `old_row = json_remove(old_row, '$.record_json.subdir')`, "rec-full")
	binding("an empty list of the record", `old_row = json_remove(old_row, '$.record_json.edges')`, "rec-full")
	binding("where the record was made", `old_row = json_set(old_row, '$.record.origin', 'x')`, "rec-done")
	binding("where the record was made is gone", `old_row = json_remove(old_row, '$.record.origin')`, "rec-done")
	binding("when it was viewed", `old_row = json_remove(old_row, '$.record.viewed_at')`, "rec-working")
	binding("the document's state", `old_row = json_set(old_row, '$.record', json('{"document''s state":"x"}'))`, "rec-full")
	binding("another shape", `doc = json_set(doc, '$.shape', 'reader')`, "rec-api")
	binding("another label", `doc = json_set(doc, '$.feature', 'x')`, "his-lost")
	binding("no label", `doc = json_remove(doc, '$.feature')`, "his-lost")
	binding("a place in the shared half", `doc = json_set(doc, '$.worktree', '/w/full')`, "rec-full")
	binding("two live ones of a name", `removed_at = NULL, name = name || ' ', owner = owner`, "rec-twin-a")
	binding("left the list at another time", `removed_at = '2030-01-01T00:00:00.000Z'`, "rec-twin-a")
	binding("off the list without a reason", `removed_at = updated_at`, "rec-full")
	event := func(name, set, where string) {
		shared("event/"+name, "event", "", `UPDATE event SET `+set+` WHERE rowid = (SELECT MIN(rowid) FROM event WHERE `+where+`)`)
	}
	full := `binding_id = 'rec-full' AND seq = `
	event("a column of the history", `old_entry = json_set(old_entry, '$.columns.note', 'x')`, full+"2")
	event("the history's entry", `old_entry = json_set(old_entry, '$.entry', json('{"round":1}'))`, full+"2")
	event("no history's entry", `old_entry = NULL`, full+"2")
	event("an unknown key", `old_entry = json_set(old_entry, '$.live.kind', 'x')`, full+"2")
	event("another value of the entry's own", `old_entry = json_set(old_entry, '$.live.delivered_at', 'x')`, full+"2")
	event("nothing of the entry's own", `old_entry = json_remove(old_entry, '$.live')`, full+"2")
	event("another number in the history", `old_entry = json_set(old_entry, '$.columns.seq', 99)`, "old_entry ->> '$.columns.seq' IS NOT NULL")
	event("not its number in the history", `old_entry = json_remove(old_entry, '$.columns.seq')`, "old_entry ->> '$.columns.seq' IS NOT NULL")
	event("no object", `old_entry = '[]'`, full+"2")
	event("nothing in it", `old_entry = '{}'`, full+"2")
	event("of no history", `old_entry = '{"round":1,"kind":"x"}'`, "binding_id = 'rec-bare'")
	event("a key less", `entry = json_remove(entry, '$.unknown_to_us')`, full+"1")
	event("the history's alone", `entry = json_set(entry, '$.candidate', 'x')`, "binding_id = 'rec-full' AND kind = 'pick'")
	event("the history's alone, where it was", `path = 'x'`, "binding_id = 'rec-full' AND kind = 'pick'")
	event("the history's alone, when", `ts = '2030-01-01T00:00:00.000Z'`, "binding_id = 'rec-full' AND kind = 'pick'")
	event("the history's alone, its number", `seq = seq + 5`, "binding_id = 'rec-full' AND kind = 'pick'")
	event("the history's alone, another direction", `direction = 'to_runner'`, "binding_id = 'rec-words' AND kind = 'pick'")
	event("the history's word for the direction", `old_entry = json_remove(old_entry, '$.columns.direction')`, "old_entry ->> '$.columns.direction' IS NOT NULL")
	event("another word of the history", `old_entry = json_set(old_entry, '$.columns.direction', 'to_planner')`, "old_entry ->> '$.columns.direction' IS NOT NULL")
	for _, name := range []string{"004-report.md", "001-report.history2.md", "003-transcript.jsonl"} {
		shared("round_file/time of "+name, "round_file", name, `UPDATE round_file SET mtime = '2030-01-01T00:00:00Z' WHERE binding_id = 'rec-full' AND name = '`+name+`'`)
	}
	shared("round_file/another length than the same contents have", "round_file", "001-copy.jsonl", `UPDATE round_file SET bytes = bytes + 1 WHERE binding_id = 'rec-api' AND name = '001-copy.jsonl'`)
	shared("round_file/of another round", "round_file", "004-report.md", `UPDATE round_file SET round = 1 WHERE binding_id = 'rec-full' AND name = '004-report.md'`)
	shared("setting/a place in the shared half", "setting", "accounts/work", `UPDATE setting SET value = json_set(value, '$.CONFIG_DIR', 'x') WHERE key = 'accounts/work'`)
	shared("setting/no object", "setting", "policy", `UPDATE setting SET value = '{' WHERE key = 'policy'`)
	shared("setting_local/less", "setting_local", "policy", `UPDATE setting_local SET patch = json_remove(patch, '$.label') WHERE key = 'policy'`)
	shared("setting_local/not as deep", "setting_local", "policy", `UPDATE setting_local SET patch = json_set(patch, '$.serve', 1) WHERE key = 'policy'`)
	shared("setting_local/no object", "setting_local", "policy", `UPDATE setting_local SET patch = '[' WHERE key = 'policy'`)
	shared("chain/rounds' settings", "chain", "ch-1", `UPDATE chain SET round_settings = '{"tier":"x"}' WHERE id = 'ch-1'`)
	shared("chain/rounds' settings twice", "chain", "ch-1", `UPDATE chain SET settings = json_set(settings, '$.round_settings', 1) WHERE id = 'ch-1'`)
	shared("chain/a new one off the list", "chain", "chain", `UPDATE chain SET removed_at = updated_at WHERE id = 'ch-1'`)
	shared("usage_limit/an entry less", "usage_limit", "anthropic@work", `UPDATE usage_limit SET value = json_remove(value, '$[0]') WHERE subject = 'anthropic@work' AND scope = ''`)
	shared("usage_limit/no list", "usage_limit", "anthropic@work", `UPDATE usage_limit SET value = '{}' WHERE subject = 'anthropic@work' AND scope = ''`)
	shared("round_file/a name more", "round_file", "004-nobody.md", `CREATE TEMP TABLE one AS SELECT * FROM round_file WHERE binding_id = 'rec-full' LIMIT 1;
		UPDATE one SET name = '004-nobody.md'; INSERT INTO round_file SELECT * FROM one`)
	out = append(out, damage{name: "live/of no binding", table: "live", key: "rec-nobody", do: func(t *testing.T, dir string) {
		change(t, db.PrivatePath(dir), `UPDATE live SET doc = '{"stream_offset":2}' WHERE binding_id = 'rec-nobody'`)
	}})
	out = append(out, damage{name: "a chain is gone and its parts are not", table: "chain_member", key: "rowid", do: func(t *testing.T, dir string) {
		write(t, db.SharedPath(dir), `DELETE FROM chain WHERE id = 'ch-1'`) // which the store's own connection would not do
	}})
	statement := func(name, table, what string) {
		out = append(out, damage{name: name, table: table, do: func(t *testing.T, dir string) {
			pool, err := db.OpenRaw(db.SharedPath(dir))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = pool.Close() }()
			if _, err := pool.Exec(what); err != nil {
				t.Fatal(err)
			}
		}})
	}
	statement("a table nobody knows", "mystery", `CREATE TABLE mystery (a)`)
	statement("a column nobody knows", "round", `ALTER TABLE round ADD COLUMN mystery TEXT`)
	statement("another format", "shared.db", `PRAGMA user_version = 99`)
	statement("an index that does not fit", "shared.db", `PRAGMA writable_schema = 1; UPDATE sqlite_schema SET sql = replace(sql, '(binding_id, seq)', '(binding_id)') WHERE name = 'event'; DELETE FROM sqlite_schema WHERE type = 'index' AND name LIKE '%round%'`)
	return out
}

// neverSaid are the columns nothing in an old database speaks of.
var neverSaid = []string{"machine.introduced_by", "machine.removed_at", "served_round.confirmed_at", "served_round.confirmed_by"}

// another is a value of the same kind that is not v.
func another(v any, kind string) any {
	switch v := v.(type) {
	case nil:
		if kind == "TEXT" {
			return "something"
		}
		return 77
	case int64:
		return v + 1000
	case float64:
		return v + 0.01
	case []byte:
		return append([]byte("x"), v...)
	case string:
		if rest, ok := strings.CutPrefix(v, "{"); ok && len(v) > 2 {
			return `{"added":1,` + rest
		}
		if strings.HasSuffix(v, "Z") && len(v) == len(yearOne) {
			return "2031" + v[4:]
		}
		return v + "x"
	}
	return v
}

func fileDamages(t *testing.T, dir string) []damage {
	t.Helper()
	var files []string
	if err := filepath.WalkDir(db.FilesDir(dir), func(path string, e fs.DirEntry, err error) error {
		if err == nil && e.Type().IsRegular() && len(e.Name()) > 64 {
			rel, _ := filepath.Rel(dir, path)
			files = append(files, rel)
		}
		return err
	}); err != nil || len(files) < 2 {
		t.Fatalf("files: %v, %v", files, err)
	}
	hash := filepath.Base(files[0])[:64]
	must := func(t *testing.T, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	return []damage{
		{name: "a file is gone", table: "files", key: hash, do: func(t *testing.T, dir string) { must(t, os.Remove(filepath.Join(dir, files[0]))) }},
		{name: "a file is cut off", table: "files", key: hash, do: func(t *testing.T, dir string) { must(t, os.Truncate(filepath.Join(dir, files[0]), 3)) }},
		{name: "a file is empty", table: "files", key: hash, do: func(t *testing.T, dir string) { must(t, os.Truncate(filepath.Join(dir, files[0]), 0)) }},
		{name: "a file holds another", table: "files", key: hash, do: func(t *testing.T, dir string) {
			body, err := os.ReadFile(filepath.Join(dir, files[1]))
			must(t, err)
			must(t, os.WriteFile(filepath.Join(dir, files[0]), body, 0o600))
		}},
		{name: "a file nothing names", table: "files", do: func(t *testing.T, dir string) {
			change(t, db.SharedPath(dir), `DELETE FROM round_file WHERE rowid = (SELECT MIN(rowid) FROM round_file WHERE hash IN (SELECT hash FROM round_file GROUP BY hash HAVING COUNT(*) = 1))`)
		}},
		{name: "two names swapped", table: "round_file", do: func(t *testing.T, dir string) {
			change(t, db.SharedPath(dir), `UPDATE round_file SET hash = (SELECT hash FROM round_file WHERE name = '002-prompt.md' AND binding_id = 'rec-full')
				WHERE name = '001-plan.md' AND binding_id = 'rec-full'`)
		}},
	}
}
