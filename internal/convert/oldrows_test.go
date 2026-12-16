package convert

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fuad-daoud/relevo/internal/convert/oldfixture"
)

type fields = map[string]any

func build(t *testing.T, s oldfixture.Spec) *oldReader {
	t.Helper()
	root := t.TempDir()
	oldfixture.Build(t, root, s)
	return mustOpen(t, root)
}

// Where both files hold one key, the row the old version used must be handed
// out, once, and the other be reported when it said something else.
func TestRepeatsKeepTheRowTheOldVersionUsed(t *testing.T) {
	for _, tc := range []struct {
		name, table   string
		shared, local fields
		col           string
		want          any
		differs       bool
	}{
		{"shared history", "repo", fields{"id": "r", "origin_url": "shared"}, fields{"id": "r", "origin_url": "local"}, "origin_url", "shared", true},
		{"equal rows", "repo", fields{"id": "r", "origin_url": "one"}, fields{"id": "r", "origin_url": "one"}, "origin_url", "one", false},
		{"two columns in the key", "chain_event", fields{"chain_id": "c", "seq": 1, "reason": "shared"},
			fields{"chain_id": "c", "seq": 1, "reason": "local"}, "reason", "shared", true},
		{"local settings", "config_doc", fields{"name": "policy", "body": "shared"}, fields{"name": "policy", "body": "local"}, "body", "local", true},
		{"a kv key", "kv", fields{"key": "ui", "value_json": "1"}, fields{"key": "ui", "value_json": "2"}, "value_json", "2", true},
		{"a newer shared stamp", "config_write_stamp", fields{"key": "k", "stamp": "10"}, fields{"key": "k", "stamp": "9"}, "stamp", "10", true},
		{"a newer local stamp", "config_write_stamp", fields{"key": "k", "stamp": "9"}, fields{"key": "k", "stamp": "10"}, "stamp", "10", true},
		{"one stamp of two machines, shared higher", "shared_applied", fields{"doc": "d", "key": "k", "origin": "b", "stamp": "7"},
			fields{"doc": "d", "key": "k", "origin": "a", "stamp": "7"}, "origin", "b", true},
		{"one stamp of two machines, local higher", "shared_applied", fields{"doc": "d", "key": "k", "origin": "a", "stamp": "7"},
			fields{"doc": "d", "key": "k", "origin": "b", "stamp": "7"}, "origin", "b", true},
		{"a settings count only the shared file has", "config_meta", fields{"id": 1, "version": 5}, nil, "version", int64(5), true},
		{"a settings count only the local file has", "config_meta", nil, fields{"id": 1, "version": 5}, "version", int64(5), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := oldfixture.Spec{}
			if tc.shared != nil {
				s.Shared = []oldfixture.Row{{Table: tc.table, Values: tc.shared}}
			}
			if tc.local != nil {
				s.Local = []oldfixture.Row{{Table: tc.table, Values: tc.local}}
			}
			rows, count := rowsOf(t, build(t, s), tc.table)
			var got []oldRow
			for _, row := range rows {
				if tc.table != "kv" || row.cell("key") == tc.shared["key"] {
					got = append(got, row)
				}
			}
			if len(got) != 1 {
				t.Fatalf("handed out %d rows, want 1", len(got))
			}
			if got[0].cell(tc.col) != tc.want {
				t.Errorf("%s = %v, want %v", tc.col, got[0].cell(tc.col), tc.want)
			}
			if len(count.Repeats) != 1 {
				t.Fatalf("%d repeats, want 1", len(count.Repeats))
			}
			repeat := count.Repeats[0]
			if repeat.Table != tc.table || repeat.Differs != tc.differs || (repeat.Lost.table != nil) != tc.differs {
				t.Errorf("repeat = %+v, want one that differs: %v", repeat, tc.differs)
			}
			if tc.differs && repeat.Lost.cell(tc.col) == tc.want {
				t.Errorf("the lost row is the one that was handed out")
			}
			if len(rows) != count.Shared+count.Local-len(count.Repeats) {
				t.Errorf("%d rows from %+v", len(rows), count)
			}
		})
	}
}

// What cloud sync kept among the settings must not come out as a setting, and
// is counted wherever it is. A name that only looks like one of the two stays.
func TestRowsNothingReadsAreDroppedAndCounted(t *testing.T) {
	doc := func(names ...string) (rows []oldfixture.Row) {
		for _, name := range names {
			rows = append(rows, oldfixture.Row{Table: "config_doc", Values: fields{"name": name, "body": "{}"}})
		}
		return rows
	}
	const swapped, sync = "config/client_key_replaced", "sync"
	for _, tc := range []struct {
		name             string
		shared, local    []oldfixture.Row
		dropped, repeats int
	}{
		{"in the local file", doc("policy"), doc(sync, swapped, "client_key_replaced"), 2, 0},
		{"in the shared file", doc(sync, "policy", swapped), doc("client_key_replaced"), 2, 0},
		{"in both", doc(sync, swapped, "policy"), doc("client_key_replaced", swapped, sync), 2, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows, count := rowsOf(t, build(t, oldfixture.Spec{Shared: tc.shared, Local: tc.local}), "config_doc")
			got := map[any]bool{}
			for _, row := range rows {
				got[row.cell("name")] = true
			}
			if len(rows) != 2 || !got["policy"] || !got["client_key_replaced"] {
				t.Errorf("handed out %v, want policy and client_key_replaced", got)
			}
			if count.Dropped != tc.dropped || len(count.Repeats) != tc.repeats || count.Shared != len(tc.shared) || count.Local != len(tc.local) {
				t.Errorf("count = %+v, want %d dropped, %d repeats and every row of both files", count, tc.dropped, tc.repeats)
			}
			if len(rows) != count.Shared+count.Local-len(count.Repeats)-count.Dropped {
				t.Errorf("%d rows from %+v", len(rows), count)
			}
		})
	}
	// Another table's row of that name is no setting.
	if rows, count := rowsOf(t, build(t, oldfixture.Spec{Local: []oldfixture.Row{kvRow(sync, "{}")}}), "kv"); len(rows) != 2 || count.Dropped != 0 {
		t.Errorf("kv gave %d rows, %+v", len(rows), count)
	}
}

// A queue's keys count up in each file on its own, so equal ones are two rows.
func TestAQueueKeepsTheRowsOfBothFiles(t *testing.T) {
	row := func(pk string) []oldfixture.Row {
		return []oldfixture.Row{{Table: "sync_outbox", Values: fields{"seq": 1, "tbl": "repo", "pk": pk, "op": "insert"}}}
	}
	rows, count := rowsOf(t, build(t, oldfixture.Spec{Shared: row("a"), Local: row("b"), KeepOutbox: true}), "sync_outbox")
	if len(rows) != 2 || rows[0].cell("pk") != "a" || rows[1].cell("pk") != "b" || len(count.Repeats) != 0 {
		t.Errorf("read %v, %+v", rows, count)
	}
}

// A text key may be NULL, and two such rows are no repeats of one another by
// "=". Both files having one must still hand out one.
func TestANullKeyHasItsTwin(t *testing.T) {
	row := []oldfixture.Row{{Table: "secret", Values: fields{"name": nil, "value": []byte("x")}}}
	root := t.TempDir()
	oldfixture.Build(t, root, oldfixture.Spec{Shared: row, Local: row})
	rows, count := rowsOf(t, mustOpen(t, root), "secret")
	if len(rows) != 1 || len(count.Repeats) != 1 {
		t.Errorf("%d rows, %d repeats, want 1 and 1", len(rows), len(count.Repeats))
	}
}

func TestEachStopsOnAnError(t *testing.T) {
	r := build(t, oldfixture.Zen(t))
	stop := errors.New("stop")
	calls := 0
	if _, err := r.each(context.Background(), "binding_event", func(oldRow) error { calls++; return stop }); !errors.Is(err, stop) || calls != 1 {
		t.Errorf("err = %v after %d calls, want %v after 1", err, calls, stop)
	}
	if _, err := r.each(context.Background(), "nothing", nil); !errors.Is(err, errOldShape) {
		t.Errorf("a table that is not there: %v", err)
	}
}

// A row belongs to the machine writing it now, else to the one that made it,
// else to this one.
func TestMachineOfARow(t *testing.T) {
	for _, tc := range []struct{ writer, origin, want string }{
		{"w", "o", "w"}, {"", "o", "o"}, {"", "", oldfixture.Self},
	} {
		r := build(t, oldfixture.Spec{Shared: []oldfixture.Row{{Table: "binding", Values: fields{"id": "b", "writer": tc.writer, "origin": tc.origin}}}})
		rows, _ := rowsOf(t, r, "binding")
		if got := r.machineOf(rows[0]); got != tc.want {
			t.Errorf("writer %q, origin %q: %q, want %q", tc.writer, tc.origin, got, tc.want)
		}
	}
	defer func() {
		if recover() == nil {
			t.Error("a table whose rows name no machine was answered for")
		}
	}()
	table, _ := oldTableNamed("round")
	(&oldReader{}).machineOf(oldRow{table: table, cells: make([]any, len(table.cols))})
}

// A compressed body is handed out as stored, so its frame can be kept, and
// reads as what went in. Raw bytes and text go through untouched.
func TestBodiesOfEveryCodec(t *testing.T) {
	r := build(t, oldfixture.Zen(t))
	stream := strings.Repeat(`{"type":"assistant","text":"a long line of history"}`+"\n", 200)
	want := map[string]struct {
		plain string
		zstd  bool
	}{
		"001-runner.jsonl": {stream, true}, "001-copy.jsonl": {stream, false}, "001-done": {"", false}, "001-gate.log": {"ok\xff\xfe", false},
		"tr-1 record_json": {stream, true}, "tr-1 rendered": {"plain", false}, "tr-2 record_json": {"{}", false}, "tr-2 rendered": {stream, true},
	}
	check := func(name string, row oldRow, col string) {
		t.Helper()
		body, err := row.body(col)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		plain, err := body.plain()
		if err != nil || string(plain) != want[name].plain || body.Zstd != want[name].zstd {
			t.Errorf("%s: %d bytes, zstd %v, %v; want %d, %v", name, len(plain), body.Zstd, err, len(want[name].plain), want[name].zstd)
		}
		if body.Zstd && len(body.Stored) >= len(plain) {
			t.Errorf("%s: the stored frame was not handed out", name)
		}
		delete(want, name)
	}
	files, _ := rowsOf(t, r, "round_file")
	for _, row := range files {
		check(row.cell("name").(string), row, "body")
	}
	lines, _ := rowsOf(t, r, "transcript")
	for _, row := range lines {
		for _, col := range []string{"record_json", "rendered"} {
			check(row.cell("id").(string)+" "+col, row, col)
		}
	}
	if len(want) != 0 {
		t.Errorf("not read: %v", want)
	}
}

func TestABodyThatCannotBeReadIsAnError(t *testing.T) {
	for name, values := range map[string]fields{
		"a codec nobody wrote": {"body": []byte("x"), "body_codec": 2},
		"a codec of no number": {"body": []byte("x"), "body_codec": "zstd"},
		"a body of no bytes":   {"body": 7, "body_codec": 0},
	} {
		values["record_id"], values["name"] = "r", "f"
		rows, _ := rowsOf(t, build(t, oldfixture.Spec{Shared: []oldfixture.Row{{Table: "round_file", Values: values}}}), "round_file")
		if _, err := rows[0].body("body"); !errors.Is(err, errOldCodec) && !errors.Is(err, errOldValue) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	table, _ := oldTableNamed("round_file")
	broken := oldRow{table: table, cells: []any{"r", "f", int64(1), []byte("no frame"), int64(8), "", "", "", int64(1)}}
	body, err := broken.body("body")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := body.plain(); err == nil {
		t.Error("a broken frame was read")
	}
}

// Empty and NULL are two things in the old files.
func TestEmptyIsNotNull(t *testing.T) {
	rows, _ := rowsOf(t, build(t, oldfixture.Spec{Shared: []oldfixture.Row{
		{Table: "binding", Values: fields{"id": "empty", "name": "a", "worktree": ""}},
		{Table: "binding", Values: fields{"id": "null", "name": "b", "worktree": nil}},
	}}), "binding")
	if rows[0].cell("worktree") != "" || rows[1].cell("worktree") != nil {
		t.Errorf("read %#v and %#v", rows[0].cell("worktree"), rows[1].cell("worktree"))
	}
	files, _ := rowsOf(t, build(t, oldfixture.Spec{Shared: []oldfixture.Row{
		{Table: "round_file", Values: fields{"record_id": "r", "name": "001-done", "body": []byte{}}},
	}}), "round_file")
	if body, ok := files[0].cell("body").([]byte); !ok || body == nil || len(body) != 0 {
		t.Errorf("an empty body = %#v, want no bytes and not NULL", files[0].cell("body"))
	}
	if sameCell("", nil) || sameCell(nil, []byte{}) || !sameCell(nil, nil) {
		t.Error("empty and NULL compare equal")
	}
}

// The reader keeps its first complaint and names the row and the column.
func TestCellReaderKeepsTheFirstError(t *testing.T) {
	table, _ := oldTableNamed("config_write_stamp")
	c := cellReader{row: oldRow{table: table, cells: []any{"policy", nil}}}
	if c.optional("stamp") != "" || c.err != nil {
		t.Fatalf("a NULL that may be one: %v", c.err)
	}
	c.text("stamp")
	c.integer("key")
	if !errors.Is(c.err, errOldValue) || !strings.Contains(c.err.Error(), `config_write_stamp ["policy"]: stamp holds <nil>`) {
		t.Errorf("err = %v", c.err)
	}
	c = cellReader{row: oldRow{table: table, cells: []any{"policy", "newest"}}}
	if c.stamp("stamp"); !errors.Is(c.err, errOldValue) {
		t.Errorf("a stamp that is no number: %v", c.err)
	}
}

func TestSameCell(t *testing.T) {
	for _, tc := range []struct {
		a, b any
		want bool
	}{
		{"a", []byte("a"), true},
		{"a", "b", false},
		{int64(3), int64(3), true},
		{int64(3), float64(3), true},
		{0.1, "0.10", true},
		{"0.1", "0.10", false}, // two texts are two texts
		{1e-07, "0.0000001", true},
		{0.1, 0.2, false},
		{int64(math.MaxInt64), int64(math.MaxInt64 - 1), false},
		{int64(0), nil, false},
	} {
		if got := sameCell(tc.a, tc.b); got != tc.want {
			t.Errorf("sameCell(%#v, %#v) = %v", tc.a, tc.b, got)
		}
		if got := sameCell(tc.b, tc.a); got != tc.want {
			t.Errorf("sameCell(%#v, %#v) = %v", tc.b, tc.a, got)
		}
	}
}

// Every way a query can fail once the files are open reaches the caller.
func TestReadingAClosedFileFails(t *testing.T) {
	r := build(t, oldfixture.Zen(t))
	_ = r.shared.pool.Close()
	for _, table := range oldTables {
		if _, err := r.each(context.Background(), table.name, func(oldRow) error { return nil }); err == nil {
			t.Errorf("%s was read from a closed file", table.name)
		}
	}
	if err := r.checkSettings(context.Background()); err == nil {
		t.Error("settings were read from a closed file")
	}
	if err := checkOldVersion(context.Background(), r.shared.pool); err == nil || errors.Is(err, errOldVersion) {
		t.Errorf("the version of a closed file: %v", err)
	}
	if err := checkShape(context.Background(), r.shared.pool); err == nil || errors.Is(err, errOldShape) {
		t.Errorf("the shape of a closed file: %v", err)
	}
	if _, _, err := r.kvValue(context.Background(), "none"); err == nil || errors.Is(err, sql.ErrNoRows) {
		t.Errorf("kv of a closed file: %v", err)
	}
}

// Rows already handed out are no excuse: the other file failing is an error.
func TestAFailingLocalFileStopsTheRead(t *testing.T) {
	r := build(t, oldfixture.Zen(t))
	_ = r.local.pool.Close()
	table, _ := oldTableNamed("availability_event")
	if _, err := r.hasRow(context.Background(), table, "x"); err == nil {
		t.Error("a row was looked up in a closed file")
	}
	if _, err := r.each(context.Background(), "binding", func(oldRow) error { return nil }); err == nil || !strings.Contains(err.Error(), "relevo-local.db") {
		t.Errorf("err = %v, want one that names relevo-local.db", err)
	}
}

// The kinds of b-tree page, as the first byte of each says.
const (
	indexLeaf = 0x0a
	tableLeaf = 0x0d
)

// damagePage overwrites the header of the page of that kind that holds text.
// Text in the middle of a large table is on a page no query reads first.
func damagePage(t *testing.T, path string, kind byte, text string) {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	size := int(binary.BigEndian.Uint16(body[16:]))
	for at := size; at < len(body); at += size {
		if page := body[at : at+size]; page[0] == kind && bytes.Contains(page, []byte(text)) {
			clear(page[:8])
			if err := os.WriteFile(path, body, 0o600); err != nil {
				t.Fatal(err)
			}
			return
		}
	}
	t.Fatalf("no page of kind %#x in %s holds %s", kind, path, text)
}

// manyRepos fills many pages, of the table and of the index of its key. The
// outbox notes each key too, so only the address tells the table's own pages.
func manyRepos() []oldfixture.Row {
	var rows []oldfixture.Row
	for i := range 400 {
		rows = append(rows, oldfixture.Row{Table: "repo", Values: fields{
			"id": fmt.Sprintf("repo-%04d-%040d", i, 0), "origin_url": fmt.Sprintf("url-%04d-%040d", i, 0)}})
	}
	return rows
}

// A damaged file gives some rows and then an error. The rows are no table.
func TestATableReadHalfWayIsAnError(t *testing.T) {
	for _, name := range []string{"relevo.db", "relevo-local.db"} {
		root, s := t.TempDir(), oldfixture.Spec{Shared: manyRepos()}
		if name == "relevo-local.db" {
			s.Shared, s.Local = nil, s.Shared
		}
		oldfixture.Build(t, root, s)
		damagePage(t, filepath.Join(root, name), tableLeaf, "url-0200-")
		read := 0
		_, err := mustOpen(t, root).each(context.Background(), "repo", func(oldRow) error { read++; return nil })
		if read == 0 || read >= 400 {
			t.Errorf("%s: %d rows came before the damage, so it was not met half way", name, read)
		}
		if err == nil || !strings.Contains(err.Error(), "read repo of ") || !strings.Contains(err.Error(), name) {
			t.Errorf("%s: err = %v after %d of 400 rows, want one that names the table and the file", name, err, read)
		}
	}
}

// Only the index of the key is damaged, which nothing but the search for a
// row's twin reads. A twin that cannot be looked for is not a twin that is not
// there: its row would be handed out twice.
func TestATwinThatCannotBeLookedForIsAnError(t *testing.T) {
	for _, name := range []string{"relevo.db", "relevo-local.db"} {
		root := t.TempDir()
		oldfixture.Build(t, root, oldfixture.Spec{Shared: manyRepos(), Local: manyRepos()})
		damagePage(t, filepath.Join(root, name), indexLeaf, "repo-0200-")
		_, err := mustOpen(t, root).each(context.Background(), "repo", func(oldRow) error { return nil })
		if err == nil || !strings.Contains(err.Error(), "read repo of ") || !strings.Contains(err.Error(), name) {
			t.Errorf("%s: err = %v, want one that names the table and the file", name, err)
		}
	}
}
