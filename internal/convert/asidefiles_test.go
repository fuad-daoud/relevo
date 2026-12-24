package convert

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/fuad-daoud/relevo/internal/convert/oldfixture"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/remote"
)

// bothVersions is a converted root where the new version ran round 2 of the binding a and of
// a client's, whose round 1 the old version knows, with the files of both rounds and of
// others. It returns where the client's files are, and the files of round 2.
func bothVersions(t *testing.T) (root, client string, second []string) {
	t.Helper()
	id := remote.IDOf(make([]byte, 32))
	dir, ok := id.Dir()
	if !ok {
		t.Fatal("no folder for the client")
	}
	served := oldfixture.Binding{Name: "b", Owner: string(id), Machine: oldfixture.Self, Created: oldfixture.Start, RecordID: "rec-b", Events: oldfixture.Log(1)}
	// The record forgot round 1, and only the history still has it.
	short := oldfixture.Binding{Name: "a", Machine: oldfixture.Self, Created: oldfixture.Start, RecordID: "rec-a", HistoryID: "his-a", Rounds: []int{1}}
	root = stateRoot(t, oldfixture.Spec{Shared: slices.Concat(short.Rows(t), served.Rows(t))})
	client = filepath.Join("serve", "bindings", dir, "b")
	if err := os.MkdirAll(filepath.Join(root, client), 0o700); err != nil {
		t.Fatal(err)
	}
	requireRuns(t, quick(root))
	stores := db.StoresDir(root)
	addRound(t, stores, oldfixture.Self, "a", 2, "2026-11-20T10:00:00.000Z")
	addRound(t, stores, oldfixture.Self, "b", 2, "2026-11-20T10:00:00.000Z")
	for _, of := range []string{"a", client} {
		for _, name := range []string{"001-prompt.md", "out/001-done", "002-prompt.md", "002-diff.patch", "out/002-done", "out/002-shots/one.png", "out/003-done", "out/notes.md"} {
			path := filepath.Join(root, of, name)
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(of+" "+name), 0o600); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(name, "002-") {
				second = append(second, filepath.Join(of, name))
			}
		}
	}
	return root, client, second
}

// besideStores are the files below root that are not in a folder of the stores.
func besideStores(t *testing.T, root string) map[string]string {
	t.Helper()
	found := map[string]string{}
	for path, what := range onDisk(t, root) {
		if !strings.HasPrefix(path, "/.stores") {
			found[path] = what
		}
	}
	return found
}

// TestSettingAsideTakesTheFilesOfItsRounds is what the old version needs to send its own
// round 2: it refuses while files of that number lie there.
func TestSettingAsideTakesTheFilesOfItsRounds(t *testing.T) {
	root, _, second := bothVersions(t)
	before := besideStores(t, root)
	aside, err := SetAside(context.Background(), quick(root))
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range second {
		body, err := os.ReadFile(filepath.Join(aside, asideFiles, path))
		if err != nil || !strings.HasSuffix(path, strings.Fields(string(body))[1]) {
			t.Errorf("%s in the folder that was set aside: %q, %v", path, body, err)
		}
		if _, err := os.Stat(filepath.Join(root, path)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s is still there: %v", path, err)
		}
	}
	after := besideStores(t, root)
	for path := range before {
		if strings.Contains(path, "002-") {
			delete(before, path)
		}
	}
	if !slices.Equal(slices.Sorted(maps.Keys(before)), slices.Sorted(maps.Keys(after))) {
		t.Errorf("besides them there were\n%v\nand now\n%v", slices.Sorted(maps.Keys(before)), slices.Sorted(maps.Keys(after)))
	}
}

func TestSettingAsideThatIsCutShortIsDoneByTheNext(t *testing.T) {
	root, _, second := bothVersions(t)
	before := besideStores(t, root)
	o := quick(root)
	broken := errors.New("broken")
	o.Step = func(string) error { return broken }
	if _, err := SetAside(context.Background(), o); !errors.Is(err, broken) {
		t.Fatal(err)
	}
	if after := besideStores(t, root); !maps.Equal(before, after) {
		t.Errorf("an error left\n%v\nand there was\n%v", after, before)
	}

	// A killed one puts nothing back.
	if _, err := o.withDefaults().takeNewFiles(context.Background(), db.StoresDir(root)); err != nil {
		t.Fatal(err)
	}
	aside, err := SetAside(context.Background(), quick(root))
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range second {
		if _, err := os.Stat(filepath.Join(aside, asideFiles, path)); err != nil {
			t.Error(err)
		}
	}
}

// Stores that cannot be read are the best reason to go back.
func TestStoresThatCannotBeReadAreSetAside(t *testing.T) {
	root, _, second := bothVersions(t)
	if err := os.WriteFile(db.SharedPath(db.StoresDir(root)), []byte("no database"), 0o600); err != nil {
		t.Fatal(err)
	}
	var told []string
	o := quick(root)
	o.Progress = func(text string) { told = append(told, text) }
	if _, err := SetAside(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	if len(told) != 1 || !strings.Contains(told[0], "until they are moved away") {
		t.Errorf("it said %q", told)
	}
	if _, err := os.Stat(filepath.Join(root, second[0])); err != nil {
		t.Error(err)
	}
}

// A client's files are where the server had them, unless a person says otherwise.
func TestSettingAsideLooksWhereTheServerWas(t *testing.T) {
	root, client, _ := bothVersions(t)
	other := filepath.Join(t.TempDir(), "serve")
	if err := os.Rename(filepath.Join(root, "serve"), other); err != nil {
		t.Fatal(err)
	}
	setAside := func(o Options) {
		t.Helper()
		aside, err := SetAside(context.Background(), o)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(aside, asideFiles, client, "out", "002-done")); err != nil {
			t.Error(err)
		}
		if err := errors.Join(os.Rename(filepath.Join(aside, asideFiles, client, "out", "002-done"), filepath.Join(other, "bindings", filepath.Base(filepath.Dir(client)), "b", "out", "002-done")),
			os.Rename(aside, db.StoresDir(root))); err != nil {
			t.Fatal(err)
		}
	}
	o := quick(root)
	o.ServeRoot = other
	setAside(o)
	write(t, filepath.Join(root, oldSharedFile), `INSERT INTO kv (key, value_json, updated_at) VALUES ('`+serverPointer+`', '{"pid":1,"root":"`+other+`"}', '2026-01-01T00:00:00Z')`)
	setAside(quick(root))
}

func TestALinkedFolderIsNotFollowed(t *testing.T) {
	root, _, _ := bothVersions(t)
	other := t.TempDir()
	if err := os.WriteFile(filepath.Join(other, "002-mine"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(root, "a", outFolder)
	if err := os.RemoveAll(out); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, out); err != nil {
		t.Fatal(err)
	}
	if _, err := SetAside(context.Background(), quick(root)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(other, "002-mine")); err != nil {
		t.Error(err)
	}
}
