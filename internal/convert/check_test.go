package convert

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/convert/oldfixture"
)

// requireRefused runs a conversion that must not happen: it says why, in one sentence with
// each of says, asks nobody to stop, and changes nothing.
func requireRefused(t *testing.T, o Options, says ...string) {
	t.Helper()
	before := oldFiles(t, o.Root)
	o.stopOld = func(context.Context, []process) error {
		t.Error("the old version was stopped for a conversion that cannot be")
		return nil
	}
	rep, err := Run(context.Background(), o)
	if rep != nil || !errors.Is(err, ErrNotNow) {
		t.Fatalf("Run = %v, %v, want a refusal", rep, err)
	}
	for _, want := range says {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("%q does not say %q", err, want)
		}
	}
	if strings.Contains(err.Error(), "\n") {
		t.Errorf("%q is more than one line", err)
	}
	if left := leftOver(t, o.Root); len(left) > 0 {
		t.Errorf("it left %q", left)
	}
	if needed, err := Needed(o.Root); err != nil || !needed {
		t.Errorf("needed = %v, %v", needed, err)
	}
	requireUntouched(t, o.Root, before)
}

func requireRuns(t *testing.T, o Options) *Report {
	t.Helper()
	rep, err := Run(context.Background(), o)
	if err != nil || rep == nil {
		t.Fatalf("Run = %v, %v", rep, err)
	}
	requireWhole(t, o.Root)
	return rep
}

// lostRound makes a difference that the comparison finds.
const lostRound = `UPDATE round SET outcome = 'lost' WHERE rowid = (SELECT min(rowid) FROM round)`

func TestNotEnoughSpaceChangesNothing(t *testing.T) {
	s := everything(t)
	// The files beside the databases are more than the tenth that is added.
	s.Loose["full/out/004-runner.log"] = make([]byte, 4<<20)
	s.Loose["serve/bindings/"+clientDir+"/served/out/002-runner.log"] = make([]byte, 4<<20)
	root := stateRoot(t, s)
	kept := filepath.Join(root, failedPrefix+"20261201T000000.000Z")
	if err := os.Mkdir(kept, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(kept, "shared.db"), make([]byte, 3<<20), 0o600); err != nil {
		t.Fatal(err)
	}
	// What the two databases, their logs and the files of rounds have, measured without the
	// code under test.
	var size uint64
	for _, pattern := range []string{"relevo*.db*", "*/*", "*/*/*", "*/*/*/*", "*/*/*/*/*", "*/*/*/*/*/*", "*/*/*/*/*/*/*", "*/*/*/*/*/*/*/*"} {
		paths, err := filepath.Glob(filepath.Join(root, pattern))
		if err != nil {
			t.Fatal(err)
		}
		for _, path := range paths {
			if info, err := os.Lstat(path); err == nil && info.Mode().IsRegular() && !strings.HasPrefix(path, kept) && !strings.Contains(path, "/.hidden") {
				size += uint64(info.Size())
			}
		}
	}
	o := quick(root)
	o.Asked = true
	o.Free = func(string) (uint64, error) { return size, nil }
	requireRefused(t, o, "make room", kept, "3 MB", "can be deleted")
	if _, err := os.Stat(filepath.Join(kept, "shared.db")); err != nil {
		t.Errorf("what a person may want to look at is gone: %v", err)
	}

	o.Free = func(string) (uint64, error) { return 0, errors.New("no such disk") }
	if _, err := Run(context.Background(), o); err == nil || !strings.Contains(err.Error(), "no such disk") {
		t.Errorf("Run = %v", err)
	}

	o.Free = func(string) (uint64, error) { return size + size/10 + 1, nil }
	requireRuns(t, o)
}

func TestWhatTakesThePlaceOfTheStoresStays(t *testing.T) {
	root := stateRoot(t, oldfixture.Spec{})
	stores := filepath.Join(root, ".stores")
	if err := os.Mkdir(stores, 0o700); err != nil {
		t.Fatal(err)
	}
	theirs := filepath.Join(stores, "theirs")
	if err := os.WriteFile(theirs, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	requireRefused(t, quick(root), stores, "move it away")
	if body, err := os.ReadFile(theirs); err != nil || string(body) != "x" {
		t.Errorf("%q, %v", body, err)
	}
	if err := os.Remove(theirs); err != nil {
		t.Fatal(err)
	}
	if rep, err := Run(context.Background(), quick(root)); err != nil || rep == nil {
		t.Errorf("an empty folder stops it: %v, %v", rep, err)
	}
}

// TestAFileAmongTheClientsFoldersIsNoClient has something that is no folder where the server
// keeps one for each client.
func TestAFileAmongTheClientsFoldersIsNoClient(t *testing.T) {
	s := everything(t)
	s.Loose["serve/bindings/notes.txt"] = []byte("x")
	root := stateRoot(t, s)
	before := oldFiles(t, root)
	requireRuns(t, quick(root))
	requireUntouched(t, root, before)
}

// TestWhatTakesThePlaceOfTheStoresMeanwhileStays has something else write there while the
// stores are built, and then a file of that name.
func TestWhatTakesThePlaceOfTheStoresMeanwhileStays(t *testing.T) {
	root := stateRoot(t, oldfixture.Spec{})
	before := oldFiles(t, root)
	stores := filepath.Join(root, ".stores")
	theirs := filepath.Join(stores, "theirs")
	o := quick(root)
	o.Step = func(step string) error {
		if step != StepAside {
			return nil
		}
		return errors.Join(os.Mkdir(stores, 0o700), os.WriteFile(theirs, []byte("x"), 0o600))
	}
	if rep, err := Run(context.Background(), o); err == nil || !strings.Contains(err.Error(), "make room for the stores") {
		t.Errorf("Run = %v, %v", rep, err)
	}
	if body, err := os.ReadFile(theirs); err != nil || string(body) != "x" {
		t.Errorf("%q, %v", body, err)
	}
	if left := leftOver(t, root); len(left) > 0 {
		t.Errorf("it left %q", left)
	}
	requireUntouched(t, root, before)

	if err := errors.Join(os.Remove(theirs), os.Remove(stores), os.WriteFile(stores, []byte("x"), 0o600)); err != nil {
		t.Fatal(err)
	}
	o = quick(root)
	o.stopOld = func(context.Context, []process) error { t.Error("the old version was stopped"); return nil }
	if rep, err := Run(context.Background(), o); err == nil || !strings.Contains(err.Error(), stores) {
		t.Errorf("Run = %v, %v", rep, err)
	}
	if body, err := os.ReadFile(stores); err != nil || string(body) != "x" {
		t.Errorf("%q, %v", body, err)
	}
	requireUntouched(t, root, before)
}

// TestWhatAKilledRunLeftAndCannotBeRemovedChangesNothing: its space is needed, and nothing
// is stopped for a conversion that cannot have it.
func TestWhatAKilledRunLeftAndCannotBeRemovedChangesNothing(t *testing.T) {
	if os.Getuid() == 0 || runtime.GOOS == "windows" {
		t.Skip("root, and every user of Windows, removes a folder that may not be written")
	}
	root := stateRoot(t, oldfixture.Spec{})
	stuck := filepath.Join(root, buildingPrefix+"KILLED", "files")
	if err := os.MkdirAll(stuck, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stuck, "a"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(stuck, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(stuck, 0o700) })
	before := oldFiles(t, root)
	o := quick(root)
	o.stopOld = func(context.Context, []process) error { t.Error("the old version was stopped"); return nil }
	if rep, err := Run(context.Background(), o); err == nil || !strings.Contains(err.Error(), "an interrupted conversion left") {
		t.Errorf("Run = %v, %v", rep, err)
	}
	if needed, err := Needed(root); err != nil || !needed {
		t.Errorf("needed = %v, %v", needed, err)
	}
	if Converting(root) {
		t.Error("the turn was kept")
	}
	requireUntouched(t, root, before)
}

func TestOnlyAPersonTriesAgainAfterAFailure(t *testing.T) {
	root := stateRoot(t, everything(t))
	before := oldFiles(t, root)
	o := quick(root)
	o.Step = func(step string) error {
		if step == StepBuilt {
			building, err := foldersNamed(root, buildingPrefix)
			if err != nil || len(building) != 1 {
				t.Fatalf("building in %q, %v", building, err)
			}
			change(t, filepath.Join(root, building[0], "shared.db"), lostRound)
		}
		return nil
	}
	rep, err := Run(context.Background(), o)
	kept := filepath.Join(root, failedPrefix+clock().UTC().Format(folderTime))
	if rep == nil || len(rep.Differences) == 0 || !errors.Is(err, ErrDifferent) || !strings.Contains(err.Error(), kept) {
		t.Fatalf("Run = %v, %v", rep, err)
	}
	if _, err := os.Stat(filepath.Join(kept, "shared.db")); err != nil {
		t.Error(err)
	}
	o.Step = func(string) error { return nil }
	requireRefused(t, o, kept, "relevo convert")
	o.Asked = true
	requireRuns(t, o)
	if _, err := os.Stat(filepath.Join(kept, "shared.db")); err != nil {
		t.Errorf("a later run removed what is for a person: %v", err)
	}
	requireUntouched(t, root, before)
}

// TestAFailureThatCannotBeKeptSaysWhereItIs has something in the way of the name.
func TestAFailureThatCannotBeKeptSaysWhereItIs(t *testing.T) {
	root := stateRoot(t, everything(t))
	if err := os.WriteFile(filepath.Join(root, failedPrefix+clock().UTC().Format(folderTime)), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	var building string
	o := quick(root)
	o.Step = func(step string) error {
		if step == StepBuilt {
			names, _ := foldersNamed(root, buildingPrefix)
			building = filepath.Join(root, names[0])
			change(t, filepath.Join(building, "shared.db"), lostRound)
		}
		return nil
	}
	if _, err := Run(context.Background(), o); !errors.Is(err, ErrDifferent) || !strings.Contains(err.Error(), building) ||
		!strings.Contains(err.Error(), "the next conversion removes") {
		t.Errorf("Run = %v", err)
	}
	if _, err := os.Stat(building); err != nil {
		t.Error(err)
	}
}

func TestAnErrorLeavesNoHalfConversion(t *testing.T) {
	root := stateRoot(t, everything(t))
	before := oldFiles(t, root)
	broken := errors.New("broken")
	for _, at := range []string{StepLocked, StepSwept, StepChecked, StepStopped, StepHeld, StepBuilt, StepCompared, StepListed, StepFinished, StepAside} {
		o := quick(root)
		o.Step = func(step string) error {
			if step == at {
				return broken
			}
			return nil
		}
		if _, err := Run(context.Background(), o); !errors.Is(err, broken) {
			t.Errorf("%s: %v", at, err)
		}
		if needed, err := Needed(root); err != nil || !needed {
			t.Errorf("%s: needed = %v, %v", at, needed, err)
		}
		if left := leftOver(t, root); len(left) > 0 {
			t.Errorf("%s: it left %q", at, left)
		}
		if Converting(root) || o.oldAtWork() {
			t.Errorf("%s: a lock is still held", at)
		}
	}
	requireUntouched(t, root, before)
}

func TestUnsentChangesAreAPersonsDecision(t *testing.T) {
	s := everything(t)
	s.Shared = append(s.Shared, row("shared_pending", fieldz{"origin": oldfixture.Other, "seq": 77, "entry": "{}", "parked_at": later(0)}))
	root := stateRoot(t, s)
	requireRefused(t, quick(root), "1 changes", "--leave-unsent")
	o := quick(root)
	o.LeaveUnsent = true
	requireRuns(t, o)
}

func TestAnUnreadableOldFileChangesNothing(t *testing.T) {
	root := stateRoot(t, oldfixture.Spec{})
	path := filepath.Join(root, oldLocalFile)
	if err := os.WriteFile(path, []byte(strings.Repeat("no database", 1000)), 0o600); err != nil {
		t.Fatal(err)
	}
	before := oldFiles(t, root)
	began := time.Now()
	o := quick(root)
	o.stopOld = func(context.Context, []process) error { t.Error("the old version was stopped"); return nil }
	if rep, err := Run(context.Background(), o); rep != nil || err == nil || !strings.Contains(err.Error(), path) {
		t.Errorf("Run = %v, %v", rep, err)
	}
	if took := time.Since(began); took > checkTries*checkAgain+10*time.Second {
		t.Errorf("it took %s", took)
	}
	requireUntouched(t, root, before)
}

// TestALookIsRepeatedWhenTheOldVersionWrote lets the first looks fail while a file changes.
func TestALookIsRepeatedWhenTheOldVersionWrote(t *testing.T) {
	root := stateRoot(t, everything(t))
	path := filepath.Join(root, oldLocalFile)
	looks := 0
	o := quick(root)
	o.Free = func(string) (uint64, error) {
		if looks++; looks > 2 {
			return 1 << 40, nil
		}
		write(t, path, fmt.Sprintf(`UPDATE kv SET updated_at = '%d'`, looks))
		return 0, errors.New("it changed under the look")
	}
	requireRuns(t, o)
	if looks < 3 {
		t.Errorf("looked %d times", looks)
	}

	looks = 0
	root = stateRoot(t, oldfixture.Spec{})
	o = quick(root)
	o.Free = func(string) (uint64, error) { looks++; return 0, errors.New("always") }
	if _, err := Run(context.Background(), o); err == nil || looks != 1 {
		t.Errorf("%d looks at files that do not change, %v", looks, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	path = filepath.Join(root, oldLocalFile)
	o.Free = func(string) (uint64, error) {
		write(t, path, `INSERT OR REPLACE INTO kv (key, value_json, updated_at) VALUES ('x', '1', '1')`)
		cancel()
		return 0, errors.New("it changed")
	}
	if _, err := Run(ctx, o); !errors.Is(err, context.Canceled) {
		t.Errorf("an interrupted look = %v", err)
	}
}

func TestWhereTheClientsFilesAre(t *testing.T) {
	told := filepath.Join(t.TempDir(), "state", "serve")
	at := func(root string) oldfixture.Row { return says(serverPointer, 0, clock(), root) }
	t.Run("a server that kept them elsewhere", func(t *testing.T) {
		root := emptyRoot(t)
		oldData(t, root, at(told))
		requireRefused(t, quick(root), "--state "+filepath.Dir(told))
		o := quick(root)
		o.ServeRoot = filepath.Join(root, "serve")
		requireRuns(t, o)
	})
	t.Run("a server that kept them here", func(t *testing.T) {
		root := emptyRoot(t)
		oldData(t, root, at(filepath.Join(root, "serve")))
		requireRuns(t, quick(root))
	})
	t.Run("no folder where they should be", func(t *testing.T) {
		root := emptyRoot(t)
		oldData(t, root)
		if err := os.Rename(filepath.Join(root, "serve"), filepath.Join(t.TempDir(), "moved")); err != nil {
			t.Fatal(err)
		}
		requireRefused(t, quick(root), "bindings of clients", "--state")
	})
}

// TestAServerRootConvertsTheSameWay has the clients' folders under a state directory of
// the server's own, as --state names it.
func TestAServerRootConvertsTheSameWay(t *testing.T) {
	root := emptyRoot(t)
	oldData(t, root)
	serve := filepath.Join(t.TempDir(), "serve")
	if err := os.Rename(filepath.Join(root, "serve"), serve); err != nil {
		t.Fatal(err)
	}
	before, theirs := oldFiles(t, root), oldFiles(t, serve)
	o := quick(root)
	o.ServeRoot = serve
	requireRuns(t, o)
	if n := one(t, filepath.Join(root, ".stores", "shared.db"), `SELECT COUNT(*) AS n FROM round_file WHERE name LIKE '%new.md'`)["n"]; n != int64(1) {
		t.Errorf("%v files of a client's round are in the stores, want 1", n)
	}
	requireUntouched(t, root, before)
	requireUntouched(t, serve, theirs)
}

func TestNothingToConvert(t *testing.T) {
	for name, root := range map[string]string{"no folder": filepath.Join(t.TempDir(), "none"), "an empty one": t.TempDir()} {
		if rep, err := Run(context.Background(), Options{Root: root}); rep != nil || err != nil {
			t.Errorf("%s: %v, %v", name, rep, err)
		}
		if _, err := os.Stat(filepath.Join(root, lockFile)); err == nil {
			t.Errorf("%s: it left a lock where there is nothing", name)
		}
		if Converting(root) {
			t.Errorf("%s: somebody converts", name)
		}
	}
}

func TestConvertingIsSeenAndWaitedFor(t *testing.T) {
	root := stateRoot(t, oldfixture.Spec{})
	waits := make(chan string, 8)
	second := make(chan error)
	o := quick(root)
	o.Step = func(step string) error {
		if !Converting(root) {
			t.Errorf("%s: nobody sees that it converts", step)
		}
		if step == StepHeld {
			ctx, cancel := context.WithCancel(context.Background())
			go func() {
				_, err := Run(ctx, Options{Root: root, Progress: func(doing string) { waits <- doing }})
				second <- err
			}()
			if said := <-waits; !strings.Contains(said, "waiting") {
				t.Errorf("the second one said %q", said)
			}
			cancel()
			if err := <-second; !errors.Is(err, context.Canceled) {
				t.Errorf("an interrupted wait = %v", err)
			}
		}
		return nil
	}
	if _, err := Run(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	// The wait that was given up gets its turn after all, and lets go of it at once.
	for end := time.Now().Add(10 * time.Second); Converting(root); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("it still converts")
		}
	}
}

// TestALookGetsPastTheOldEnginesLock looks while a daemon of the old version runs: what it
// finds decides whether that daemon is stopped at all.
//
// The rows are in the databases' logs alone, so what is in the way there is found too.
func TestALookGetsPastTheOldEnginesLock(t *testing.T) {
	busy, unsent := everything(t), everything(t)
	busy.Shared = append(busy.Shared, working(t, fieldz{"runner": fieldz{"mode": "headless", "pid": os.Getpid(), "started_at": startOf(t).Unix()}})...)
	unsent.Shared = append(unsent.Shared, row("shared_pending", fieldz{"origin": oldfixture.Other, "seq": 77, "entry": "{}", "parked_at": later(0)}))
	for name, tc := range map[string]struct {
		spec oldfixture.Spec
		says string
	}{
		"nothing in the way": {spec: everything(t)},
		"a running round":    {spec: busy, says: "still running: busy round 2"},
		"a change not sent":  {spec: unsent, says: "1 changes"},
	} {
		// Not side by side: a copy of the program that another test still writes cannot be started.
		t.Run(name, func(t *testing.T) {
			root := stateRoot(t, tc.spec)
			before := oldFiles(t, root)
			startChild(t, "engine", root, "daemon")
			err := Check(context.Background(), Options{Root: root})
			if tc.says == "" && err != nil || tc.says != "" && (!errors.Is(err, ErrNotNow) || !strings.Contains(err.Error(), tc.says)) {
				t.Errorf("Check = %v, want it to say %q", err, tc.says)
			}
			n, err := mustOpen(t, root).servedBindings(context.Background())
			if err != nil || len(n) == 0 {
				t.Errorf("it read %v, %v", n, err)
			}
			requireUntouched(t, root, before)
		})
	}
}

// TestALookWhileTheOldVersionWritesIsRepeated has it write at the end of a look, which then
// saw a mix of two states although nothing failed.
func TestALookWhileTheOldVersionWritesIsRepeated(t *testing.T) {
	for name, tc := range map[string]struct {
		writes, looks int
		want          error
	}{
		"once":     {writes: 1, looks: 2},
		"for ever": {writes: 100, looks: checkTries, want: ErrNotNow},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := stateRoot(t, oldfixture.Spec{})
			looks := 0
			o := quick(root)
			o.Free = func(string) (uint64, error) {
				if looks++; looks <= tc.writes {
					appendTo(t, filepath.Join(root, oldSharedFile+"-wal"), "more")
				}
				return 1 << 40, nil
			}
			err := Check(context.Background(), o)
			if !errors.Is(err, tc.want) || looks != tc.looks {
				t.Errorf("Check = %v after %d looks, want %v after %d", err, looks, tc.want, tc.looks)
			}
			if tc.want != nil && !strings.Contains(err.Error(), "end every daemon") {
				t.Errorf("%q does not say what to do", err)
			}
		})
	}
}
