package convert

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"testing"

	"github.com/fuad-daoud/relevo/internal/convert/oldfixture"
)

// releaseDir holds what the released v0.27.3 binary itself wrote.
const releaseDir = "testdata/old-v0.27.3"

// The fixtures are this package's idea of the old files. These files are the
// old version's own, so they prove the idea: its engine's file format, its
// schema and its way of writing a value.
//
// The folder must hold, copied after a clean stop of the daemon:
//
//	relevo.db, relevo-local.db  the pair, and each one's -wal if it is there
//	installation.json           the same folder's
//	expect.json                 {"shared": {"<table>": <count>, ...}, "local": {...}},
//	                            SELECT count(*) of each table of relevo.db and
//	                            of relevo-local.db, asked of a copy with
//	                            another SQLite client
//
// No -shm may be among them. The pair must hold at least one binding with a
// finished round, so that its record, its history and a sealed round file are
// all there, and no name, path or secret of a real machine.
func TestFilesOfTheRealOldVersion(t *testing.T) {
	if _, err := os.Stat(releaseDir); errors.Is(err, fs.ErrNotExist) {
		t.Skipf("%s is not there: it takes relevo.db, relevo-local.db, installation.json and expect.json made by the released v0.27.3 binary", releaseDir)
	}
	// SQLite's side files and the reading folder go where the files are, and
	// the repository is no place for them.
	root := t.TempDir()
	if err := os.CopyFS(root, os.DirFS(releaseDir)); err != nil {
		t.Fatal(err)
	}
	checkReleaseFolder(t, root)
}

// The check itself must work before the files are there.
func TestTheReleaseCheckHoldsForAFixture(t *testing.T) {
	root := t.TempDir()
	b := oldfixture.Binding{Name: "n", Machine: oldfixture.Self, Created: oldfixture.Start, RecordID: "r", HistoryID: "h",
		Events: oldfixture.Log(1), Rounds: []int{1}}
	body := []byte("a sealed file")
	oldfixture.Build(t, root, oldfixture.Spec{KeepWAL: true, Shared: append(b.Rows(t), oldfixture.Row{Table: "round_file",
		Values: fields{"record_id": "r", "name": "001-report.md", "body": oldfixture.Zstd(t, body), "body_codec": 1, "bytes": len(body), "sha256": fmt.Sprintf("%x", sha256.Sum256(body))}})})
	overwrite("expect.json",
		`{"shared":{"binding_record":1,"binding":1,"binding_event":2,"event":2,"round":1,"round_file":1,"kv":0},"local":{"kv":1,"schema_version":33}}`)(t, root)
	checkReleaseFolder(t, root)
}

// checkReleaseFolder checks that the files in root say what expect.json says.
func checkReleaseFolder(t *testing.T, root string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(root, "expect.json"))
	if err != nil {
		t.Fatal(err)
	}
	var expect struct {
		Shared map[string]int `json:"shared"`
		Local  map[string]int `json:"local"`
	}
	if err := json.Unmarshal(raw, &expect); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"binding_record", "binding", "binding_event", "event", "round", "round_file"} {
		if expect.Shared[table] == 0 {
			t.Errorf("expect.json names no row of %s in relevo.db, so the files prove nothing about it", table)
		}
	}
	before := onDisk(t, root)
	r := mustOpen(t, root)
	for _, table := range oldTables {
		_, count := rowsOf(t, r, table.name)
		if want, ok := expect.Shared[table.name]; ok && count.Shared != want {
			t.Errorf("%s: read %d rows of relevo.db, want %d", table.name, count.Shared, want)
		}
		if want, ok := expect.Local[table.name]; ok && count.Local != want {
			t.Errorf("%s: read %d rows of relevo-local.db, want %d", table.name, count.Local, want)
		}
	}
	old, err := r.bindings(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	all, err := matchBindings(old)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range all {
		if m.Unclear != "" {
			t.Errorf("%s: %s", m.ID, m.Unclear)
		}
	}
	files, _ := rowsOf(t, r, "round_file")
	for _, row := range files {
		body, err := row.body("body")
		if err != nil {
			t.Fatal(err)
		}
		plain, err := body.plain()
		if sum := fmt.Sprintf("%x", sha256.Sum256(plain)); err != nil || int64(len(plain)) != row.cell("bytes") || sum != row.cell("sha256") {
			t.Errorf("%s: %d bytes, %v, hash %s; the row says %v and %v", row.keyText(), len(plain), err, sum, row.cell("bytes"), row.cell("sha256"))
		}
	}
	r.close()
	if after := onDisk(t, root); !maps.Equal(before, after) {
		t.Errorf("reading changed the folder:\n%v\nwant\n%v", after, before)
	}
}
