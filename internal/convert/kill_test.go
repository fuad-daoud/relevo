package convert

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/fuad-daoud/relevo/internal/convert/oldfixture"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/db/dbtest"
)

// stateRoot is the old data of s under the name relevo gives a state root, with part of it
// still in the databases' logs, as a killed daemon leaves them.
func stateRoot(t *testing.T, s oldfixture.Spec) string {
	t.Helper()
	root := filepath.Join(t.TempDir(), "relevo")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	s.KeepWAL = true
	oldfixture.Build(t, root, s)
	return root
}

// oldFiles is everything under root with its mode, its time and its contents, without what
// a conversion may make: names that start with .stores, and the locks of the old version.
func oldFiles(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	if err := filepath.WalkDir(root, func(path string, e fs.DirEntry, err error) error {
		if err != nil || path == root {
			return err
		}
		if filepath.Dir(path) == root {
			if strings.HasPrefix(e.Name(), ".stores") {
				if e.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			if e.Name() == oldSharedFile+".lock" || e.Name() == oldLocalFile+".lock" {
				return nil
			}
		}
		info, err := e.Info()
		if err != nil {
			return err
		}
		says := info.Mode().String() + " " + info.ModTime().String()
		if info.Mode().IsRegular() {
			body, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			says += fmt.Sprintf(" %x", sha256.Sum256(body))
		}
		out[path] = says
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

func requireUntouched(t *testing.T, root string, before map[string]string) {
	t.Helper()
	if after := oldFiles(t, root); !maps.Equal(before, after) {
		t.Errorf("the old data changed:\nbefore %v\nafter  %v", before, after)
	}
}

// requireWhole fails unless root has stores that are whole and usable: marked, with the
// list of changes from its first entry on, and as many rounds as the data has.
func requireWhole(t *testing.T, root string) {
	t.Helper()
	stores := db.StoresDir(root)
	if !marked(t, stores) {
		t.Fatal("there are stores, and they are not marked as whole")
	}
	if len(dbtest.Entries(t, openStores(t, stores))) == 0 {
		t.Error("the stores have no list of changes")
	}
	if n := one(t, db.SharedPath(stores), `SELECT COUNT(*) AS n FROM round`)["n"]; n == int64(0) {
		t.Error("the stores have no rounds")
	}
	if _, err := os.Stat(ReportPath(root)); err != nil {
		t.Error(err)
	}
}

// leftOver are the names in root that only a conversion at work has.
func leftOver(t *testing.T, root string) (names []string) {
	t.Helper()
	for _, prefix := range []string{buildingPrefix, shadowPrefix} {
		some, err := foldersNamed(root, prefix)
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, some...)
	}
	return names
}

// points are the places at which a whole conversion of root can be killed, in their order.
func points(t *testing.T, root string) []string {
	t.Helper()
	out, err := command(t, "converter", root).Output()
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if err != nil || lines[len(lines)-1] != "converted" {
		t.Fatalf("a whole conversion: %v\n%s", err, out)
	}
	for i, line := range lines {
		lines[i] = strings.TrimPrefix(line, "point ")
	}
	return lines[:len(lines)-1]
}

// TestConvertKilledAtEveryStepStartsAgain kills the process at each step, at each word of
// progress, and at the first, the middle and the last of every kind of file it writes.
func TestConvertKilledAtEveryStepStartsAgain(t *testing.T) {
	s := everything(t)
	all := points(t, stateRoot(t, s))
	at := map[string][]int{}
	for i, point := range all {
		at[point] = append(at[point], i)
	}
	for _, step := range []string{StepLocked, StepSwept, StepChecked, StepStopped, StepHeld, StepBuilt, StepCompared, StepListed, StepFinished,
		StepAside, StepRenamed, StepFlushed} {
		if len(at["step: "+step]) != 1 {
			t.Errorf("the step %s was told of %d times", step, len(at["step: "+step]))
		}
	}
	renamed := at["step: "+StepRenamed][0]
	for point, places := range at {
		for _, i := range slices.Compact([]int{places[0], places[len(places)/2], places[len(places)-1]}) {
			t.Run(fmt.Sprintf("%03d %s", i, point), func(t *testing.T) {
				t.Parallel()
				root := stateRoot(t, s)
				before := oldFiles(t, root)
				cmd := command(t, "converter", root)
				cmd.Env = append(cmd.Env, childAt+"="+strconv.Itoa(i))
				out, err := cmd.CombinedOutput()
				var exit *exec.ExitError
				if !errors.As(err, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
					t.Fatalf("the child was not killed: %v\n%s", err, out)
				}
				requireUntouched(t, root, before)
				needed, err := Needed(root)
				if err != nil || needed != (i < renamed) {
					t.Fatalf("after the kill: needed %v, %v", needed, err)
				}
				if !needed {
					requireWhole(t, root)
				}

				rep, err := Run(context.Background(), Options{Root: root})
				if err != nil || (rep != nil) != needed {
					t.Fatalf("the next run = %v, %v", rep, err)
				}
				requireWhole(t, root)
				requireUntouched(t, root, before)
				if left := leftOver(t, root); needed && len(left) > 0 {
					t.Errorf("the next run left %q", left)
				}
			})
		}
	}
}

// TestOldFilesAreUntouched runs a conversion to its end and looks at the old files at every
// step of it, the folder's own list of names included.
func TestOldFilesAreUntouched(t *testing.T) {
	for name, spec := range map[string]oldfixture.Spec{"split": everything(t), "never split": {Shared: everything(t).Shared, Loose: everything(t).Loose, NoLocalFile: true}} {
		t.Run(name, func(t *testing.T) {
			root := stateRoot(t, spec)
			before := oldFiles(t, root)
			rep, err := Run(context.Background(), Options{Root: root, Now: clock, Step: func(step string) error {
				requireUntouched(t, root, before)
				if _, err := os.Stat(filepath.Join(root, oldSharedFile+"-shm")); err == nil {
					t.Errorf("%s: there is a -shm beside the old database", step)
				}
				return nil
			}})
			if err != nil || rep == nil {
				t.Fatalf("Run = %v, %v", rep, err)
			}
			requireUntouched(t, root, before)
			requireWhole(t, root)
			// What v0.27.3 finds is what it left: it opens the same two files as before.
			r := mustOpen(t, root)
			if n, err := r.servedBindings(context.Background()); err != nil || len(n) == 0 {
				t.Errorf("the old files hold %v, %v", n, err)
			}
		})
	}
}

// TestTwoCommandsConvertOnce starts several at one moment. One converts, and the others wait
// and find it done.
func TestTwoCommandsConvertOnce(t *testing.T) {
	root := stateRoot(t, everything(t))
	before := oldFiles(t, root)
	said := make(chan string)
	for range 4 {
		cmd := command(t, "converter", root)
		go func() {
			out, err := cmd.CombinedOutput()
			lines := strings.Split(strings.TrimSpace(string(out)), "\n")
			last := lines[len(lines)-1]
			if err != nil {
				last = err.Error() + ": " + last
			}
			if strings.Contains(string(out), "point progress: another") {
				last += " after waiting"
			}
			said <- last
		}()
	}
	count := map[string]int{}
	for range 4 {
		word, _, _ := strings.Cut(<-said, " after waiting")
		count[word]++
	}
	if count["converted"] != 1 || count["nothing"] != 3 {
		t.Errorf("they said %v, want one that converted and three that found it done", count)
	}
	requireWhole(t, root)
	requireUntouched(t, root, before)
}
