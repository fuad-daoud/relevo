package convert

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/convert/oldfixture"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/filestore"
)

// all are the rows a statement finds in a converted database.
func all(t *testing.T, path, statement string, args ...any) []newRow {
	t.Helper()
	pool, err := db.OpenRaw(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pool.Close() }()
	rows, err := query(context.Background(), pool, statement, args...)
	if err != nil {
		t.Fatalf("%s: %v", statement, err)
	}
	return rows
}

// one is the only row a statement finds in a converted database.
func one(t *testing.T, path, statement string, args ...any) newRow {
	t.Helper()
	rows := all(t, path, statement, args...)
	if len(rows) != 1 {
		t.Fatalf("%s: %v", statement, rows)
	}
	return rows[0]
}

// Every machine may have answered for a repository. This one's own answer stands,
// and without one the newest, in whatever order the rows are read.
func TestWhichAnswerForARepositoryStands(t *testing.T) {
	const third = "01JTHIRD000000000000000000"
	answered := func(id, machine, answer string, at int) oldfixture.Row {
		return row("repo", fieldz{"id": id, "origin_url": gitURL, "common_dir": "/" + id, "origin": machine, "first_seen": later(time.Duration(10-at) * time.Hour),
			"mastermind_consent": answer, "consent_at": later(time.Duration(at) * time.Hour)})
	}
	for name, tc := range map[string]struct {
		rows []oldfixture.Row
		want string
		at   int
	}{
		"the newer is read last":  {[]oldfixture.Row{answered("a", oldfixture.Other, "no", 1), answered("b", third, "yes", 9)}, "yes", 9},
		"the newer is read first": {[]oldfixture.Row{answered("a", oldfixture.Other, "no", 9), answered("b", third, "yes", 1)}, "no", 9},
		"our own is read last":    {[]oldfixture.Row{answered("a", oldfixture.Other, "no", 9), answered("b", oldfixture.Self, "yes", 1)}, "yes", 1},
		"our own is read first":   {[]oldfixture.Row{answered("a", oldfixture.Self, "yes", 1), answered("b", oldfixture.Other, "no", 9)}, "yes", 1},
	} {
		t.Run(name, func(t *testing.T) {
			s := oldfixture.Zen(t)
			s.Shared = append(s.Shared, tc.rows...)
			dir, rep := mustConvert(t, fixture(t, s))
			got := one(t, db.SharedPath(dir), `SELECT * FROM project WHERE origin_url = ?`, gitURL)
			if got["consent"] != tc.want || got["consent_at"] != later(time.Duration(tc.at)*time.Hour) || got["first_seen"] != later(time.Hour) {
				t.Errorf("the project is %v, want the answer %s of hour %d and the first sight of both", got, tc.want, tc.at)
			}
			if !strings.Contains(fmt.Sprint(rep.Notes), "gave way") {
				t.Errorf("nobody is told of the other answer: %q", rep.Notes)
			}
		})
	}
}

// The round a binding is halted at says why it waits, as it does once the store has
// written it, whether the history had the round or not.
func TestARoundSaysWhatItWaitsFor(t *testing.T) {
	dir, _ := mustConvert(t, fixture(t, everything(t)))
	if n := one(t, db.SharedPath(dir), `SELECT COUNT(*) AS n FROM round WHERE needs_owner IS NOT NULL`)["n"]; n != int64(2) {
		t.Errorf("%v rounds wait, want those two", n) // a halt in the record of one that is done is an old one
	}
	for id, want := range map[string]string{"rec-halted": "2 no report", "rec-alone": "2 no answer"} {
		if got := one(t, db.SharedPath(dir), `SELECT number || ' ' || needs_owner AS why FROM round WHERE binding_id = ? AND needs_owner IS NOT NULL`, id); got["why"] != want {
			t.Errorf("%s waits at round %v, want %s", id, got["why"], want)
		}
	}
}

// A record says itself which repository it is of. The history is asked only where it
// says nothing.
func TestARecordsOwnRepositoryStands(t *testing.T) {
	dir, _ := mustConvert(t, fixture(t, everything(t)))
	for id, want := range map[string]string{"rec-halted": "https://example.com/team/new.git", "rec-full": gitURL, "rec-closed": ""} {
		if got := one(t, db.SharedPath(dir), `SELECT COALESCE(project_url, '') AS url FROM binding WHERE id = ?`, id); got["url"] != want {
			t.Errorf("%s is of %q, want %q", id, got["url"], want)
		}
	}
}

// A name on the disk is bytes. Two that are no UTF-8 can become one, and both files
// must still be there.
func TestNamesThatAreNoUTF8AreKeptApart(t *testing.T) {
	s := oldfixture.Zen(t)
	for i, name := range []string{"001-caf\xe9.md", "001-caf\xe8.md"} {
		s.Shared = append(s.Shared, row("round_file", fieldz{"record_id": "rec-api", "name": name, "round": 1, "body": fmt.Append(nil, "row ", i)}))
	}
	root := fixture(t, s)
	for i, name := range []string{"004-caf\xe9.md", "004-caf\xe8.md"} {
		if err := os.WriteFile(filepath.Join(root, "api", name), fmt.Append(nil, "file ", i), 0o600); err != nil {
			t.Skip("no such names here: ", err)
		}
	}
	dir, rep := mustConvert(t, root)
	got := one(t, db.SharedPath(dir), `SELECT COUNT(DISTINCT hash) AS n, group_concat(name, ' ') AS names FROM round_file WHERE name LIKE '00_-caf%'`)
	if got["n"] != int64(4) || rep.Changed[changeText] != 4 {
		t.Errorf("of four files it made %v, %v", got, rep.Changed)
	}
}

// A directory had two repositories when its remote was changed. The one seen last is
// the one it has now, whichever row is read first.
func TestADirectoryIsOfTheRepositorySeenLast(t *testing.T) {
	for _, hours := range [][2]int{{1, 2}, {2, 1}} {
		s := oldfixture.Zen(t)
		for i, url := range []string{"https://example.com/a.git", "https://example.com/b.git"} {
			s.Shared = append(s.Shared, row("repo", fieldz{"id": fmt.Sprint("two-", i), "origin_url": url, "common_dir": "/w/two/.git",
				"origin": []string{"", oldfixture.Self}[i], "first_seen": later(time.Duration(hours[i]) * time.Hour)}))
		}
		dir, _ := mustConvert(t, fixture(t, s))
		want := "https://example.com/b.git"
		if hours[0] > hours[1] {
			want = "https://example.com/a.git"
		}
		if got := one(t, db.SharedPath(dir), `SELECT origin_url FROM project JOIN project_dir ON project_id = id WHERE common_dir = '/w/two/.git'`); got["origin_url"] != want {
			t.Errorf("seen at hours %v, it is of %v", hours, got["origin_url"])
		}
	}
}

// A server that was told to protect its rounds must still refuse to start, so the
// word that makes it do so is kept.
func TestAProtectionThatWasAskedForIsKept(t *testing.T) {
	for body, want := range map[string]string{
		`{"max_rounds":3,"serve":{"isolation":"container","isolation_image":"x"}}`: `"isolation":"container"`,
		`{"max_rounds":3,"serve":{"isolation":"none","isolation_image":"x"}}`:      "",
		`{"max_rounds":3,"serve":{"isolation":7}}`:                                 `"isolation":7`,
	} {
		s := oldfixture.Zen(t)
		for _, r := range s.Local {
			if r.Table == "config_doc" && r.Values["name"] == "policy" {
				r.Values["body"] = body
			}
		}
		dir, rep := mustConvert(t, fixture(t, s))
		got := one(t, db.SharedPath(dir), `SELECT value || COALESCE((SELECT patch FROM setting_local WHERE key = 'policy'), '') AS said FROM setting WHERE key = 'policy'`).text("said")
		if want != "" && !strings.Contains(got, want) || want == "" && strings.Contains(got, "isolation") || want == "" != (rep.Dropped["settings: policy.serve.isolation"] == 1) {
			t.Errorf("of %s it made %s, and dropped %v", body, got, rep.Dropped)
		}
	}
}

// A runner can put anything into its folder. A link could lead to any file of the
// owner, so it is not followed, and what is hidden is not a round's.
func TestWhatIsNotAFileOfARoundStaysOnTheDisk(t *testing.T) {
	s := oldfixture.Zen(t)
	for name, body := range map[string]string{"api/004-work/a.txt": "kept", "api/004-work/.git/config": "hidden", "api/004-work/.env": "hidden", "bare-out/004-x.md": "1"} {
		s.Loose[name] = []byte(body)
	}
	root := fixture(t, s)
	secret := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secret, []byte("of the owner"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, link := range []string{"api/004-link.md", "api/004-work/link.md", "bare-out/out"} {
		if err := os.Symlink(secret, filepath.Join(root, link)); err != nil {
			t.Skip("no links here: ", err)
		}
	}
	dir, rep := mustConvert(t, root)
	one(t, db.SharedPath(dir), `SELECT * FROM round_file WHERE name = '004-work/a.txt'`)
	if n := one(t, db.SharedPath(dir), `SELECT COUNT(*) AS n FROM round_file WHERE name LIKE '%link%' OR name LIKE '%/.%'`)["n"]; n != int64(0) {
		t.Errorf("%v files of no round were taken", n)
	}
	notes := strings.Join(rep.Notes, "\n")
	for _, name := range []string{"004-link.md", "link.md", ".git", ".env", "bare-out"} {
		if !strings.Contains(notes, name) {
			t.Errorf("nobody is told that %s stays:\n%s", name, notes)
		}
	}
}

func TestReadBackSaysWhatIsWrongWithAFile(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "files")
	store, err := filestore.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	put := func(body string) string {
		t.Helper()
		hash, _, err := store.Put(strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		return hash
	}
	path := func(hash string) string {
		t.Helper()
		found, err := filepath.Glob(filepath.Join(dir, "*", hash+"*"))
		if err != nil || len(found) != 1 {
			t.Fatalf("%s is in %v, %v", hash, found, err)
		}
		return found[0]
	}
	long := strings.Repeat("a line of a round's output\n", 5000)
	small, other, packed, otherPacked := put("a"), put("b"), put(long), put(long+"x")
	rewrite := func(hash string, with func(was []byte) []byte) {
		t.Helper()
		was, err := os.ReadFile(path(hash))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path(hash), with(was), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for hash, size := range map[string]int64{small: 1, packed: int64(len(long))} {
		if what := readBack(store, hash, size); what != "" {
			t.Errorf("a good file: %s", what)
		}
		if what := readBack(store, hash, size+1); what != "is not as long as its row says" {
			t.Errorf("a file with another size in its row: %q", what)
		}
	}
	if what := readBack(store, strings.Repeat("0", 64), 1); what != whatMissing {
		t.Errorf("no file: %q", what)
	}
	otherBody, err := os.ReadFile(path(otherPacked))
	if err != nil {
		t.Fatal(err)
	}
	rewrite(small, func([]byte) []byte { return []byte("b") })
	rewrite(other, func([]byte) []byte { return nil })
	rewrite(packed, func([]byte) []byte { return otherBody })
	rewrite(otherPacked, func(was []byte) []byte { return was[:len(was)-5] })
	for hash, size := range map[string]int64{small: 1, other: 1, packed: int64(len(long)), otherPacked: int64(len(long) + 1)} {
		if what := readBack(store, hash, size); what == "" {
			t.Errorf("a damaged file of %d bytes passes", size)
		}
	}
}

// The report is what the owner reads, so the comparison counts again what was
// dropped, and a number or a rule that is wrong is a difference.
func TestTheReportIsComparedToo(t *testing.T) {
	root := fixture(t, everything(t))
	_, whole := mustConvert(t, root)
	for name, harm := range map[string]func(dropped map[string]int){
		"one less":   func(d map[string]int) { d["table schema_version"]-- },
		"none":       func(d map[string]int) { delete(d, "kv: ui") },
		"a new rule": func(d map[string]int) { d["what nobody asked for"] = 1 },
	} {
		old, err := openOld(context.Background(), root)
		if err != nil {
			t.Fatal(err)
		}
		rep := NewReport()
		for rule, n := range whole.Dropped {
			rep.Dropped[rule] = n
		}
		compared := func() int {
			found, err := compareInto(context.Background(), old, filepath.Join(root, ".stores.building-test"), filepath.Join(root, "serve"), func(string) {}, rep)
			if err != nil {
				t.Fatal(err)
			}
			return len(slices.DeleteFunc(found, func(d Difference) bool { return d.Table != "report" }))
		}
		if n := compared(); n != 0 {
			t.Errorf("%d differences in the report as it was", n)
		}
		harm(rep.Dropped)
		if compared() != 1 {
			t.Errorf("%s: no difference", name)
		}
		old.close()
	}
}

// A record joined with another binding's history loses nothing that a look at each
// column would find, so the pairs themselves are compared.
func TestAWrongPairIsADifference(t *testing.T) {
	swap := `UPDATE binding SET old_row = json_set(COALESCE(old_row, '{}'), '$.history', json((SELECT json_extract(old_row, '$.history') FROM binding WHERE id = 'rec-web-l')))
			WHERE id = 'rec-web-p';
		UPDATE binding SET old_row = json_remove(old_row, '$.history') WHERE id = 'rec-web-l'`
	apart := `CREATE TEMP TABLE alone AS SELECT * FROM binding WHERE id = 'rec-api-0';
		UPDATE alone SET id = 'his-api-0', name = name || '-2';
		INSERT INTO binding SELECT * FROM alone;
		UPDATE binding SET old_row = json_remove(old_row, '$.history') WHERE id = 'rec-api-0'`
	// The two have one machine, name and time, and no event in common.
	record, history := at("r", "", oldfixture.Log(1)...), at("", "h", oldfixture.Event{Round: 7, After: 9 * time.Hour, Kind: "note", Direction: "to_planner"})
	strangers := `UPDATE binding SET old_row = json_set(COALESCE(old_row, '{}'), '$.history', json((SELECT json_extract(old_row, '$.history') FROM binding WHERE id = 'h')))
			WHERE id = 'r';
		DELETE FROM binding WHERE id = 'h'`
	for _, tc := range []struct {
		old             oldfixture.Spec
		statement, want string
	}{
		{oldfixture.Zen(t), swap, "fits rec-web-l as well"},
		{oldfixture.Zen(t), apart, "is kept apart from its own history, his-api-0"},
		{specOf(t, record, history), strangers, "binding r: old_row: has the history of a binding that did other things"},
	} {
		_, rep, err := convertTo(t, fixture(t, tc.old), nil, func(t testing.TB, dir string) { write(t, db.SharedPath(dir), tc.statement) })
		if !errors.Is(err, ErrDifferent) || !strings.Contains(fmt.Sprint(rep.Differences), tc.want) {
			t.Errorf("want a difference that says %q, got %v: %v", tc.want, err, rep.Differences)
		}
	}
}

// Of two live records with one name the newer stays live, and it alone. Each row below
// is one the build could have made, so only a look at both finds what is wrong.
func TestTheNewerOfOneNameStaysLive(t *testing.T) {
	older := oldfixture.Binding{Name: "twin", Created: oldfixture.Start, RecordID: "a", Record: fields{"updated_at": later(time.Hour)}}
	newer := oldfixture.Binding{Name: "twin", Machine: oldfixture.Self, Created: oldfixture.Start, RecordID: "b", Record: fields{"updated_at": later(2 * time.Hour)}}
	const off = `UPDATE binding SET removed_at = updated_at WHERE id = 'b';`
	for statement, want := range map[string]string{
		off: "binding a: removed_at: 0 bindings of its name are live",
		off + `UPDATE binding SET removed_at = NULL WHERE id = 'a'`: "binding a: removed_at: is live although a newer one has its name",
	} {
		_, rep, err := convertTo(t, fixture(t, specOf(t, older, newer)), nil, func(t testing.TB, dir string) { write(t, db.SharedPath(dir), statement) })
		if !errors.Is(err, ErrDifferent) || len(rep.Differences) != 1 || rep.Differences[0].String() != want {
			t.Errorf("want %q alone, got %v: %v", want, err, rep.Differences)
		}
	}
}

// What one half of a conversion leaves out, the other half must miss. Here the old
// files gain what the stores were not made from.
func TestWhatTheOldFilesGainIsMissed(t *testing.T) {
	root, dir := unmarked(t)
	path := filepath.Join(root, oldfixture.LocalFile)
	whole, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for statement, want := range map[string]string{
		`INSERT INTO config_write_stamp (key, stamp) VALUES ('consent/https://example.com/new.git', '7')`:   "the stamp of an answer taken back",
		`UPDATE config_doc SET body = '{' WHERE name = 'policy'`:                                            "cannot be read",
		`UPDATE kv SET value_json = '"x"' WHERE key = 'sync.hybrid_clock.v1'`:                               "is no stamp",
		`UPDATE kv SET value_json = json_set(value_json, '$.stream_offset', 5) WHERE key = 'live/rec-full'`: "rec-full",
	} {
		write(t, path, statement)
		found, err := compareOnce(root, dir)
		if err != nil || !strings.Contains(fmt.Sprint(found), want) {
			t.Errorf("after %s: %v, %v", statement, found, err)
		}
		if err := os.WriteFile(path, whole, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// Stores that are in use are not marked as settled: what is still in the log of one
// would not be in its file.
func TestSettlingAStoreInUseFails(t *testing.T) {
	dir, _ := mustConvert(t, fixture(t, oldfixture.Zen(t)))
	path := db.SharedPath(dir)
	reader, err := db.OpenRaw(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reader.Close() }()
	tx, err := reader.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	var n int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM binding`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	write(t, path, `UPDATE binding SET name = name || 'x'`)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := settle(ctx, path); err == nil {
		t.Error("a store somebody still reads was taken for settled")
	}
}

// A body larger than the room there is must still get through, alone.
func TestHeldBodiesAreBounded(t *testing.T) {
	room := newAllowance(10)
	var mu sync.Mutex
	held, most := 0, 0
	var wg sync.WaitGroup
	for _, n := range []int{4, 8, 100, 1, 10, 7} {
		body := room.take(strings.NewReader("x"), n)
		mu.Lock()
		held += min(n, 10)
		most = max(most, held)
		mu.Unlock()
		wg.Go(func() {
			_, _ = io.Copy(io.Discard, body)
			mu.Lock()
			held -= min(n, 10)
			mu.Unlock()
			_ = body.(io.Closer).Close()
		})
	}
	wg.Wait()
	if most > 10 || room.left != 10 {
		t.Errorf("%d bytes were held at once, and %d are free at the end", most, room.left)
	}

	jobs := newCrew()
	for range 5 {
		if err := jobs.run(crewHolds, func() error {
			mu.Lock()
			held++
			most = held
			mu.Unlock()
			time.Sleep(time.Millisecond)
			mu.Lock()
			defer mu.Unlock()
			if held--; most > 1 {
				return fmt.Errorf("%d at once", most)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := jobs.wait(); err != nil {
		t.Error(err)
	}
}

func TestALongReportIsCut(t *testing.T) {
	rep := NewReport()
	for n := range maxNotes + 3 {
		rep.note("note %d", n)
	}
	var out strings.Builder
	if err := rep.Write(&out); err != nil {
		t.Fatal(err)
	}
	if text := out.String(); !strings.Contains(text, "and 3 more") || strings.Contains(text, "Dropped") {
		t.Errorf("the report is\n%s", text)
	}
}

// The files are compared by several at once while another table is read, and each of
// them can find a difference. Not one may be lost.
func TestEveryDifferenceFoundAtOnceIsKept(t *testing.T) {
	const each = 2000
	c := &comparer{}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for n := range each {
				c.differ("round_file", strconv.Itoa(n), "", whatMissing)
			}
		})
	}
	wg.Wait()
	if len(c.found) != 8*each {
		t.Errorf("of %d differences %d are left", 8*each, len(c.found))
	}
}
