package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/convert"
	"github.com/fuad-daoud/relevo/internal/convert/oldfixture"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/store"
)

// oldData gives the machine the state root of an older relevo, and returns a check
// that it is still as it was.
func oldData(t *testing.T, s oldfixture.Spec) (root string, same func()) {
	t.Helper()
	root = verbHome(t)
	// Zen has bindings of clients, whose folder is there as long as the server is.
	if err := os.MkdirAll(filepath.Join(root, "serve", "bindings"), 0o700); err != nil {
		t.Fatal(err)
	}
	oldfixture.Build(t, root, s)
	files := func() map[string]string {
		found := treeOf(t, root)
		maps.DeleteFunc(found, func(path, _ string) bool {
			return path == root || path == filepath.Join(root, "tmp") || strings.Contains(path, string(filepath.Separator)+".stores") || strings.HasSuffix(path, ".lock")
		})
		return found
	}
	before := files()
	return root, func() {
		t.Helper()
		after := files()
		for path := range maps.Clone(after) {
			if after[path] == before[path] {
				delete(after, path)
			}
		}
		if len(after) > 0 || len(files()) != len(before) {
			t.Errorf("the old data changed: %q are new or changed, of %d files", slices.Collect(maps.Keys(after)), len(before))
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

func TestConvertTakesTheStoresIntoUse(t *testing.T) {
	starts := countStarts(t)
	root, same := oldData(t, oldfixture.Zen(t))
	stdout, stderr, err := captureOutput(t, func() error { return run([]string{"convert"}) })
	if err != nil {
		t.Fatal(err)
	}
	same()
	if !strings.Contains(string(stdout), "in use, in "+db.StoresDir(root)) || !strings.Contains(string(stdout), "9  bindings\n") {
		t.Errorf("it printed\n%s", stdout)
	}
	if !strings.Contains(string(stderr), "comparing with the old data") {
		t.Errorf("the progress is %q", stderr)
	}
	if got := starts(); len(got) != 0 {
		t.Errorf("it started %v", got)
	}
	if needed, err := convert.Needed(root); needed || err != nil {
		t.Errorf("needed after it = %v, %v", needed, err)
	}
}

func TestConvertJSON(t *testing.T) {
	root, _ := oldData(t, oldfixture.Zen(t))
	stdout, _, err := captureOutput(t, func() error {
		return run([]string{"convert", "--json", "--state", filepath.Join(t.TempDir(), "other")})
	})
	if err != nil {
		t.Fatal(err)
	}
	var doc convert.Report
	if err := json.Unmarshal(stdout, &doc); err != nil {
		t.Fatalf("%v:\n%s", err, stdout)
	}
	if doc.Folder != db.StoresDir(root) || doc.Counts["bindings"] != 9 || doc.Differences == nil || len(doc.Differences) != 0 {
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

// A conversion that stops half way leaves the old data usable and no folder behind, and
// says in one line how to go on with either version.
func TestConvertThatFailsLeavesNothingBehind(t *testing.T) {
	spec := oldfixture.Zen(t)
	spec.Local = append(spec.Local, oldfixture.Row{Table: "kv", Values: map[string]any{"key": "who.knows", "value_json": "1", "updated_at": "2026-01-01T00:00:00Z"}})
	root, same := oldData(t, spec)
	_, _, err := captureOutput(t, func() error { return run([]string{"convert"}) })
	ce := requireCLIError(t, err, codeUnmigrated, "")
	for _, want := range []string{"who.knows", "is as it was", "run relevo convert to try again", goBack} {
		if !strings.Contains(ce.message, want) {
			t.Errorf("%q does not say %q", ce.message, want)
		}
	}
	if strings.Contains(ce.message, "\n") {
		t.Errorf("it says %q", ce.message)
	}
	same()
	if made := built(t, root); len(made) != 1 || filepath.Base(made[0]) != ".stores.lock" {
		t.Errorf("left %v", made)
	}
}

// Stores that differ are evidence. They are kept, and only a person who asks for it has
// the data converted again.
func TestConvertKeepsStoresThatDiffer(t *testing.T) {
	root, same := oldData(t, oldfixture.Zen(t))
	harm := convert.Options{Root: root, Step: func(step string) error {
		if step != convert.StepBuilt {
			return nil
		}
		found, err := filepath.Glob(filepath.Join(root, ".stores.building-*"))
		if err != nil || len(found) != 1 {
			return errors.Join(fmt.Errorf("it builds in %v", found), err)
		}
		pool, err := db.OpenRaw(db.SharedPath(found[0]))
		if err != nil {
			return err
		}
		_, err = pool.Exec(`UPDATE binding SET cwd = 'elsewhere' WHERE id = 'rec-api'`)
		return errors.Join(err, pool.Close())
	}}
	stdout, _, err := captureOutput(t, func() error { return runConvert(context.Background(), harm, true) })
	same()
	kept, globErr := filepath.Glob(filepath.Join(root, ".stores.failed-*"))
	if globErr != nil || len(kept) != 1 {
		t.Fatalf("it kept %v after %v", kept, err)
	}
	if ce := requireCLIError(t, err, codeUnmigrated, ""); !strings.Contains(ce.message, kept[0]) || strings.Contains(ce.message, "\n") {
		t.Errorf("it says %q, and the stores are in %s", ce.message, kept[0])
	}
	var doc convert.Report
	if err := json.Unmarshal(stdout, &doc); err != nil || doc.Folder != kept[0] || len(doc.Differences) != 1 {
		t.Errorf("the document is %s, %v", stdout, err)
	}
	_, _, err = captureOutput(t, func() error { return run([]string{"status", "--all"}) })
	if ce := requireCLIError(t, err, codeUnmigrated, ""); !strings.Contains(ce.message, kept[0]) {
		t.Errorf("a command after it says %q", ce.message)
	}
	if _, _, err := captureOutput(t, func() error { return run([]string{"convert"}) }); err != nil {
		t.Errorf("the next run: %v", err)
	}
	same()
	if _, err := os.Stat(kept[0]); err != nil {
		t.Errorf("the next run removed it: %v", err)
	}
}

func TestConvertTakesNoArguments(t *testing.T) {
	_, _, err := captureOutput(t, func() error { return run([]string{"convert", "now"}) })
	_ = requireCLIError(t, err, codeUsage, "")
}

func TestConvertWithoutWhatWasNotExchanged(t *testing.T) {
	spec := oldfixture.Zen(t)
	spec.Shared = append(spec.Shared, oldfixture.Row{Table: "shared_pending", Values: map[string]any{"origin": oldfixture.Other, "seq": 1, "entry": "{}", "parked_at": "2026-01-01T00:00:00Z"}})
	root, same := oldData(t, spec)
	_, _, err := captureOutput(t, func() error { return run([]string{"convert"}) })
	if ce := requireCLIError(t, err, codeUnmigrated, ""); !strings.Contains(ce.message, "--leave-unsent") {
		t.Errorf("it says %q", ce.message)
	}
	if _, _, err := captureOutput(t, func() error { return run([]string{"convert", "--leave-unsent"}) }); err != nil {
		t.Error(err)
	}
	same()
	if needed, err := convert.Needed(root); needed || err != nil {
		t.Errorf("needed = %v, %v", needed, err)
	}
}

func TestSetAside(t *testing.T) {
	root, same := oldData(t, oldfixture.Zen(t))
	_, _, err := captureOutput(t, func() error { return run([]string{"convert", "--set-aside"}) })
	_ = requireCLIError(t, err, codeRefused, "")
	if _, _, err := captureOutput(t, func() error { return run([]string{"convert", "--json"}) }); err != nil {
		t.Fatal(err)
	}

	lock, err := store.New(root).AcquireDaemonLock()
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = captureOutput(t, func() error { return run([]string{"convert", "--set-aside"}) })
	_ = requireCLIError(t, err, codeConflict, "relevo daemon stop")
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}

	d, err := openDBDirect(root)
	if err != nil {
		t.Fatal(err)
	}
	server := db.DaemonPointer{Root: filepath.Join(root, "serve"), PID: os.Getpid(), StartedAt: time.Now()}
	refused := func() {
		t.Helper()
		if err := db.WriteDaemonPointer(d, server); err != nil {
			t.Fatal(err)
		}
		_, _, err := captureOutput(t, func() error { return run([]string{"convert", "--set-aside"}) })
		if ce := requireCLIError(t, err, codeConflict, ""); !strings.Contains(ce.message, fmt.Sprintf("the server (process %d)", server.PID)) {
			t.Errorf("it says %q", ce.message)
		}
	}
	refused()
	// A killed server left its row, and its number went to a process that began later. As
	// long as nobody can say when that one began, it could be the server.
	server.PID, _, _ = sleeper(t)
	server.StartedAt = time.Now().Add(-time.Hour)
	path := os.Getenv("PATH")
	t.Setenv("PATH", t.TempDir())
	refused()
	t.Setenv("PATH", path)
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}

	stdout, _, err := captureOutput(t, func() error { return run([]string{"convert", "--set-aside"}) })
	if err != nil {
		t.Fatal(err)
	}
	aside, err := filepath.Glob(filepath.Join(root, ".stores.aside-*"))
	if err != nil || len(aside) != 1 || !strings.Contains(string(stdout), aside[0]) || !strings.Contains(string(stdout), goBack) {
		t.Errorf("set aside in %v, %v, and it says\n%s", aside, err, stdout)
	}
	same()

	if _, _, err := captureOutput(t, func() error { return run([]string{"convert", "--json"}) }); err != nil {
		t.Fatal(err)
	}
	stdout, _, err = captureOutput(t, func() error { return run([]string{"convert", "--set-aside", "--json"}) })
	var doc convert.Report
	if jerr := json.Unmarshal(stdout, &doc); err != nil || jerr != nil || !strings.Contains(doc.Folder, ".stores.aside-") {
		t.Errorf("the document is %s, %v", stdout, err)
	}
	same()
}

// sleeper is a process of the test that ends with it, as long as it runs.
func sleeper(t *testing.T) (pid int, started int64, end func()) {
	t.Helper()
	p := exec.Command("sleep", "60")
	if err := p.Start(); err != nil {
		t.Fatal(err)
	}
	end = sync.OnceFunc(func() {
		_ = p.Process.Kill()
		_ = p.Wait()
	})
	t.Cleanup(end)
	return p.Process.Pid, time.Now().Unix(), end
}

// A runner goes on writing to its round's files, which the older relevo would take for
// those of its own. So do a gate, a check and a consult.
func TestSetAsideWaitsForARunner(t *testing.T) {
	root, _ := oldData(t, oldfixture.Zen(t))
	if _, _, err := captureOutput(t, func() error { return run([]string{"convert", "--json"}) }); err != nil {
		t.Fatal(err)
	}
	runner, started, endRunner := sleeper(t)
	gate, gateStarted, endGate := sleeper(t)
	check, checkStarted, endCheck := sleeper(t)
	d, err := openDBDirect(root)
	if err != nil {
		t.Fatal(err)
	}
	for owner, name := range map[string]string{"": "api", "laptop": "web"} {
		if err := store.NewShared(root, owner, d).WithLock(func(tx *store.Tx) error {
			b, err := tx.Load(name)
			if err != nil {
				return err
			}
			b.Builder.PID, b.Builder.StartedAt = runner, started
			return tx.Save(b)
		}); err != nil {
			t.Fatal(err)
		}
	}
	var api string
	if err := d.QueryReadOnly(context.Background(), `SELECT id FROM binding WHERE name = 'api' AND owner = ''`, func(_ []string, v []any) error {
		api = fmt.Sprint(v[0])
		return nil
	}); err != nil || api == "" {
		t.Fatal(api, err)
	}
	for _, r := range []struct {
		key db.RunnerKey
		pid int
		at  int64
	}{
		{db.RunnerKey{Binding: api, Round: 7, Part: "gate"}, gate, gateStarted},
		{db.RunnerKey{Binding: "ch-busy", Round: 2, Part: "check"}, check, checkStarted},
		// The runner is named once, by its binding.
		{db.RunnerKey{Binding: api, Round: 7, Part: "round"}, runner, started},
	} {
		if err := errors.Join(d.RunnerStart(db.Runner{Key: r.key, Token: "t", At: time.Now()}), d.RunnerRunning(r.key, r.pid, r.at)); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	_, _, err = captureOutput(t, func() error { return run([]string{"convert", "--set-aside"}) })
	ce := requireCLIError(t, err, codeConflict, "")
	for _, want := range []string{"api round ", "web round ", "api round 7 (gate)", "check 2 of chain ch-busy"} {
		if !strings.Contains(ce.message, want) {
			t.Errorf("it says %q, without %q", ce.message, want)
		}
	}
	if strings.Contains(ce.message, "(round)") {
		t.Errorf("it names the runner twice: %q", ce.message)
	}
	// Each one alone is enough.
	for _, end := range []func(){endRunner, endGate} {
		end()
		_, _, err = captureOutput(t, func() error { return run([]string{"convert", "--set-aside"}) })
		_ = requireCLIError(t, err, codeConflict, "")
	}
	endCheck()
	if _, _, err := captureOutput(t, func() error { return run([]string{"convert", "--set-aside"}) }); err != nil {
		t.Errorf("after every process ended: %v", err)
	}
}

func TestSetAsideOfStoresThatCannotBeRead(t *testing.T) {
	root, same := oldData(t, oldfixture.Zen(t))
	if _, _, err := captureOutput(t, func() error { return run([]string{"convert", "--json"}) }); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(db.SharedPath(db.StoresDir(root)), []byte("no database"), 0o600); err != nil {
		t.Fatal(err)
	}
	stdout, stderr, err := captureOutput(t, func() error { return run([]string{"convert", "--set-aside"}) })
	if err != nil || !strings.Contains(string(stdout), ".stores.aside-") || !strings.Contains(string(stderr), "make sure yourself") {
		t.Errorf("it ended with %v and says\n%s%s", err, stdout, stderr)
	}
	same()
}
