package main

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/convert"
	"github.com/fuad-daoud/relevo/internal/convert/oldfixture"
	"github.com/fuad-daoud/relevo/internal/db"
)

// oldData gives the machine the state root of an older relevo, and returns a check
// that it is still as it was.
func oldData(t *testing.T, s oldfixture.Spec) (root string, same func()) {
	t.Helper()
	root = verbHome(t)
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	oldfixture.Build(t, root, s)
	files := func() map[string]string {
		found := treeOf(t, root)
		maps.DeleteFunc(found, func(path, _ string) bool {
			return path == root || strings.Contains(path, string(filepath.Separator)+".stores.")
		})
		return found
	}
	before := files()
	return root, func() {
		t.Helper()
		if after := files(); !maps.Equal(before, after) {
			t.Errorf("the old data changed:\n%v\nwant\n%v", after, before)
		}
	}
}

func built(t *testing.T, root string) []string {
	t.Helper()
	found, err := filepath.Glob(filepath.Join(root, ".stores*"))
	if err != nil {
		t.Fatal(err)
	}
	return found
}

func TestConvertBuildsBesideTheOldData(t *testing.T) {
	starts := countStarts(t)
	root, same := oldData(t, oldfixture.Zen(t))
	stdout, stderr, err := captureOutput(t, func() error { return run([]string{"convert"}) })
	if err != nil {
		t.Fatal(err)
	}
	same()
	made := built(t, root)
	if len(made) != 1 || !strings.Contains(string(stdout), made[0]) || !strings.Contains(string(stdout), "9  bindings\n") {
		t.Errorf("made %v and printed\n%s", made, stdout)
	}
	if !strings.Contains(string(stderr), "comparing with the old data") {
		t.Errorf("the progress is %q", stderr)
	}
	// Nothing is in use yet, so every other verb still says what to do first.
	if err := refuseUnconverted([]string{"status"}); !errors.Is(err, db.ErrConvertFirst) {
		t.Errorf("status after it = %v", err)
	}
	if got := starts(); len(got) != 0 {
		t.Errorf("it started %v", got)
	}
}

func TestConvertJSON(t *testing.T) {
	root, _ := oldData(t, oldfixture.Zen(t))
	stdout, _, err := captureOutput(t, func() error { return run([]string{"convert", "--json", "--state", filepath.Join(root, "other")}) })
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Folder      string
		Counts      map[string]int
		Differences []any
	}
	if err := json.Unmarshal(stdout, &doc); err != nil {
		t.Fatalf("%v:\n%s", err, stdout)
	}
	if doc.Folder == "" || doc.Counts["bindings"] != 9 || doc.Differences == nil || len(doc.Differences) != 0 {
		t.Errorf("the document is %+v", doc)
	}
}

func TestConvertWithNothingToConvert(t *testing.T) {
	root := verbHome(t)
	for _, args := range [][]string{{"convert"}, {"convert", "--json"}} {
		stdout, _, err := captureOutput(t, func() error { return run(args) })
		if err != nil || len(stdout) == 0 {
			t.Errorf("%v = %q, %v", args, stdout, err)
		}
	}
	if made := built(t, root); len(made) != 0 {
		t.Errorf("made %v", made)
	}
}

// A conversion that stops half way leaves the old data usable and no folder behind.
func TestConvertThatFailsLeavesNothingBehind(t *testing.T) {
	spec := oldfixture.Zen(t)
	spec.Local = append(spec.Local, oldfixture.Row{Table: "kv", Values: map[string]any{"key": "who.knows", "value_json": "1", "updated_at": "2026-01-01T00:00:00Z"}})
	root, same := oldData(t, spec)
	_, _, err := captureOutput(t, func() error { return run([]string{"convert"}) })
	if ce := requireCLIError(t, err, codeUnmigrated, ""); !strings.Contains(ce.message, "who.knows") || strings.Contains(ce.message, "\n") {
		t.Errorf("it says %q", ce.message)
	}
	same()
	if made := built(t, root); len(made) != 0 {
		t.Errorf("left %v", made)
	}
}

// Stores that differ are evidence. They are kept under a name that no later run builds
// in, and neither they nor the old data are in the way of one.
func TestConvertKeepsStoresThatDiffer(t *testing.T) {
	root, same := oldData(t, oldfixture.Zen(t))
	harm := convert.Options{Root: root, Step: func(step string) error {
		if step != convert.StepBuilt {
			return errors.New("went on to " + step)
		}
		pool, err := db.OpenRaw(db.SharedPath(built(t, root)[0]))
		if err != nil {
			return err
		}
		_, err = pool.Exec(`UPDATE binding SET cwd = 'elsewhere' WHERE id = 'rec-api'`)
		return errors.Join(err, pool.Close())
	}}
	stdout, _, err := captureOutput(t, func() error { return runConvert(context.Background(), harm, true) })
	same()
	made := built(t, root)
	if len(made) != 1 || !strings.HasPrefix(filepath.Base(made[0]), ".stores.failed-") {
		t.Fatalf("it left %v after %v", made, err)
	}
	if ce := requireCLIError(t, err, codeUnmigrated, ""); !strings.Contains(ce.message, made[0]) || strings.Contains(ce.message, "\n") {
		t.Errorf("it says %q, and the stores are in %s", ce.message, made[0])
	}
	var doc convertDoc
	if err := json.Unmarshal(stdout, &doc); err != nil || doc.Folder != made[0] || len(doc.Differences) != 1 {
		t.Errorf("the document is %s, %v", stdout, err)
	}
	if _, _, err := captureOutput(t, func() error { return run([]string{"convert"}) }); err != nil {
		t.Errorf("the next run: %v", err)
	}
	same()
	if now := built(t, root); len(now) != 2 || !slices.Contains(now, made[0]) {
		t.Errorf("the next run left %v", now)
	}
}

func TestStoresThatCannotBeRenamedStayWhereTheyAre(t *testing.T) {
	root, now := t.TempDir(), time.Date(2026, 12, 17, 9, 0, 0, 0, time.UTC)
	for _, path := range []string{".stores.building-x/shared.db", ".stores.failed-20261217T090000.000Z/shared.db"} {
		if err := os.MkdirAll(filepath.Join(root, path), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	dir := filepath.Join(root, ".stores.building-x")
	if got := keepFailed(dir, now); got != dir {
		t.Errorf("they are said to be in %s", got)
	}
}

func TestConvertTakesNoArguments(t *testing.T) {
	_, _, err := captureOutput(t, func() error { return run([]string{"convert", "now"}) })
	_ = requireCLIError(t, err, codeUsage, "")
}
