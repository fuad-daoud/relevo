package convert

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/changes"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/installation"
	"github.com/fuad-daoud/relevo/internal/store"
)

var anything = Renewal{Ready: func(context.Context) error { return nil }}

// renewSteps are the steps of a renewal in their order.
var renewSteps = []string{StepHeld, StepMade, StepNamed, StepMoved, StepSwapped}

const (
	theClient  = "1111111111111111"
	theClients = `[{"id":"1111111111111111","label":"laptop"}]`
)

func must(t *testing.T, errs ...error) {
	t.Helper()
	if err := errors.Join(errs...); err != nil {
		t.Fatal(err)
	}
}

// usedRoot is the state root of a machine with a binding and its round, one that ended, and
// one of a client, whose server has a state directory of its own beside the root.
func usedRoot(t *testing.T) string {
	t.Helper()
	root := emptyRoot(t)
	st := store.New(root)
	at := clock()
	for _, name := range []string{"api", "old"} {
		must(t, st.Save(store.Binding{Name: name, CWD: filepath.Join(root, ".worktrees", name), State: store.StateActive, Round: 2, CreatedAt: at}),
			st.AppendLog(name, store.LogEntry{TS: at, Round: 1, Direction: store.DirToBuilder, Kind: store.KindPrompt}),
			st.AppendLog(name, store.LogEntry{TS: at, Round: 1, Direction: store.DirToMasterMind, Kind: store.KindReport}))
	}
	if _, err := st.Archive("old"); err != nil {
		t.Fatal(err)
	}
	d, err := st.DB()
	must(t, err)
	server := filepath.Join(filepath.Dir(root), "other", "serve")
	bare := filepath.Join(server, "repos", theClient, "repo.git")
	clients := store.NewShared(filepath.Join(server, "bindings", theClient), theClient, d)
	for closed := range 3 { // each close makes the server hold that round
		must(t, clients.Save(store.Binding{
			Name: "theirs", Owner: theClient, CWD: server, State: store.StateActive, Round: closed + 1, CreatedAt: at,
			Serve: &store.ServeFacts{BareRepo: bare, ClosedRound: closed},
		}))
	}
	theirs, err := clients.RecordID("theirs")
	must(t, err, d.Tx(func(tx *db.Tx) error { return tx.ServedConfirm(theirs, 1, "a-hash", []string{"laptop"}, 1, at) }))
	for path, body := range map[string]string{
		filepath.Join(root, "api", "002-draft.md"):             "a draft",
		filepath.Join(root, ".chains", "shop", "plan-1.md"):    "a plan",
		filepath.Join(root, "serve", "bindings", "x", "1.log"): "a log",
		filepath.Join(root, ".worktrees", "api", "main.go"):    "not committed",
		filepath.Join(root, "daemon.log"):                      "the daemon",
		filepath.Join(db.FilesDir(db.StoresDir(root)), "aa"):   "a report",
		filepath.Join(bare, "HEAD"):                            "commits of a client",
	} {
		must(t, os.MkdirAll(filepath.Dir(path), 0o700), os.WriteFile(path, []byte(body), 0o600))
	}
	secrets := db.SecretStore{DB: d}
	// The last three are named here and not read from pairing.OwnSecrets: one that is missing
	// there would be missing here too, and nobody would see it copied.
	for _, name := range []string{"serve.tls.key", "agy/creds", "client.key.old", "machine.tls.cert", "machine.tls.key"} {
		must(t, secrets.SecretPut(name, []byte("secret of "+name), at))
	}
	must(t, d.Tx(func(tx *db.Tx) error { return tx.SettingLocalPut("policy", []byte(`{"max":3}`), at) }),
		d.KVPut(clientsKey, []byte(theClients)), opensList(d), st.Close())
	return root
}

func opensList(d *db.DB) error {
	_, err := changes.Open(d, clock())
	return err
}

// contents are the contents of all files at and beside root but databases and locks, with
// how often each is there.
func contents(t *testing.T, root string) map[string]int {
	t.Helper()
	out := map[string]int{}
	must(t, filepath.WalkDir(filepath.Dir(root), func(path string, e fs.DirEntry, err error) error {
		if err != nil || !e.Type().IsRegular() || strings.Contains(e.Name(), ".db") || strings.HasPrefix(e.Name(), ".") {
			return err
		}
		body, err := os.ReadFile(path)
		out[string(body)]++
		return err
	}))
	return out
}

func identity(t *testing.T, root string) installation.Installation {
	t.Helper()
	inst, ok, err := installation.Read(root)
	if err != nil || !ok {
		t.Fatalf("no identity: %v", err)
	}
	return inst
}

// use opens the stores as any command does, writes, and returns the names of the bindings.
func use(t *testing.T, root string) (machine string, names []string) {
	t.Helper()
	st := store.New(root)
	d, err := st.DB()
	must(t, err)
	must(t, d.KVPut("used", []byte(`true`)))
	all, err := st.List()
	must(t, err, st.Close())
	for _, b := range all {
		names = append(names, b.Name)
	}
	return d.Machine(), names
}

// requireAside fails unless folder holds the old stores whole, with what lay beside them.
func requireAside(t *testing.T, folder, oldID string) {
	t.Helper()
	rounds := 0
	must(t, eachRound(context.Background(), folder, oldID, func(storedRound) { rounds++ }))
	if rounds != 2 {
		t.Errorf("%s has %d rounds, want 2", folder, rounds)
	}
	for path, want := range map[string]string{
		"files/aa":                             "a report",
		asideFiles + "/api/002-draft.md":       "a draft",
		asideFiles + "/.chains/shop/plan-1.md": "a plan",
		asideFiles + "/serve/bindings/x/1.log": "a log",
	} {
		if body, err := os.ReadFile(filepath.Join(folder, path)); string(body) != want {
			t.Errorf("%s = %q, %v", path, body, err)
		}
	}
	if body, err := os.ReadFile(filepath.Join(folder, asideFiles, installation.FileName)); !strings.Contains(string(body), oldID) {
		t.Errorf("the old identity = %q, %v", body, err)
	}
}

func asideFolders(t *testing.T, root string) []string {
	t.Helper()
	names, err := foldersNamed(root, renewedPrefix)
	must(t, err)
	return names
}

// TestARenewedMachineKeepsWhatIsOnlyThisComputers pins what the new stores begin with, and
// that all the rest is in the folder.
func TestARenewedMachineKeepsWhatIsOnlyThisComputers(t *testing.T) {
	t.Parallel()
	root := usedRoot(t)
	was, before := identity(t, root), contents(t, root)
	oldKey := keyAt(t, db.StoresDir(root))
	r := anything
	r.Servers = []string{"zen"}
	done, err := Renew(context.Background(), quick(root), r)
	must(t, err)
	is := identity(t, root)
	if is.ID == was.ID || is.Label != was.Label || done.ID != is.ID || done.OldID != was.ID || done.Name != was.Label {
		t.Errorf("%+v became %+v, told as %+v", was, is, done)
	}
	if done.Bindings != 2 || done.Rounds != 2 || done.Uncollected != 1 || !slices.Equal(done.Servers, r.Servers) || done.OldKey != oldKey {
		t.Errorf("told %+v", done)
	}
	requireAside(t, done.Folder, was.ID)
	if key := keyAt(t, db.StoresDir(root)); key == oldKey || key != done.Key {
		t.Errorf("the key is %s, told as %s, and was %s", key, done.Key, oldKey)
	}
	d, err := store.OpenStores(root, 0)
	must(t, err)
	defer func() { _ = d.Close() }()
	names, err := d.SecretNames()
	must(t, err)
	if want := []string{"agy/creds", db.ClientKey, "serve.tls.key"}; !slices.Equal(names, want) {
		t.Errorf("secrets %v, want %v", names, want)
	}
	patch, _, err := d.SettingLocalGet("policy")
	clients, _, kvErr := d.KVGet(clientsKey)
	must(t, err, kvErr)
	if string(patch) != `{"max":3}` || string(clients) != theClients {
		t.Errorf("settings %s and clients %s", patch, clients)
	}
	if heads, err := d.ListHeads(); err != nil || len(heads) != 0 {
		t.Errorf("lists %v, %v, want none", heads, err)
	}
	after := contents(t, root)
	delete(after, fileOf(t, filepath.Join(root, installation.FileName)))
	if !maps.Equal(before, after) {
		t.Errorf("files before %v\nand after %v", before, after)
	}
	if _, err := os.Stat(filepath.Join(root, ".worktrees", "api", "main.go")); err != nil {
		t.Errorf("a worktree moved: %v", err)
	}
	if moved, err := filepath.Glob(filepath.Join(filepath.Dir(root), "other", "serve.renewed-*", "repos", theClient, "repo.git", "HEAD")); err != nil || len(moved) != 1 {
		t.Errorf("the repositories of the server are at %v, %v", moved, err)
	}
	told, err := Unreported(root)
	if err != nil || told == nil || fmt.Sprint(*told) != fmt.Sprint(*done) {
		t.Errorf("Unreported = %+v, %v", told, err)
	}
}

func fileOf(t *testing.T, path string) string {
	t.Helper()
	body, err := os.ReadFile(path)
	must(t, err)
	return string(body)
}

func keyAt(t *testing.T, stores string) string {
	t.Helper()
	d, err := db.Open(stores, db.Options{ReadOnly: true})
	must(t, err)
	defer func() { _ = d.Close() }()
	key, err := storedKey(d)
	must(t, err)
	return key
}

// TestARenewalKilledAtEveryStepLosesNothing kills the process at each step, lets another
// command use what is there, and runs it again: it renews, or says what the killed one did.
func TestARenewalKilledAtEveryStepLosesNothing(t *testing.T) {
	for i, step := range renewSteps {
		t.Run(step, func(t *testing.T) {
			t.Parallel()
			root := usedRoot(t)
			was, before := identity(t, root), contents(t, root)
			cmd := command(t, "renewer", root)
			cmd.Env = append(cmd.Env, childAt+"="+step)
			out, err := cmd.CombinedOutput()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
				t.Fatalf("the child was not killed: %v\n%s", err, out)
			}
			swapped := i >= slices.Index(renewSteps, StepSwapped)
			machine, names := use(t, root)
			if swapped != (machine != was.ID) || swapped != (len(names) == 0) || machine != identity(t, root).ID {
				t.Errorf("a command after it is of the machine %s and has %v", machine, names)
			}
			if !swapped { // the binding goes on, and its folder is there again
				must(t, os.MkdirAll(filepath.Join(root, "api"), 0o700), os.WriteFile(filepath.Join(root, "api", "003-later.md"), []byte("later"), 0o600))
				before["later"]++
			}
			done, err := Unreported(root)
			must(t, err)
			if (done != nil) != swapped {
				t.Fatalf("Unreported = %+v", done)
			}
			if done == nil {
				done, err = Renew(context.Background(), quick(root), anything)
				must(t, err)
			}
			requireAside(t, done.Folder, was.ID)
			if folders := asideFolders(t, root); len(folders) != 1 || len(leftOver(t, root)) != 0 {
				t.Errorf("folders %v and %v", folders, leftOver(t, root))
			}
			if machine, names = use(t, root); machine != done.ID || len(names) != 0 {
				t.Errorf("the machine is %s with %v, want %s", machine, names, done.ID)
			}
			after := contents(t, root)
			for body, n := range before {
				if after[body] < n {
					t.Errorf("%q is there %d times, and was %d times", body, after[body], n)
				}
			}
			must(t, Reported(root))
			if done, err := Unreported(root); done != nil || err != nil {
				t.Errorf("Unreported = %+v, %v after it was told", done, err)
			}
		})
	}
}

// childRenews renews root and kills itself at the step it is told.
func childRenews(root string) error {
	o := Options{Root: root, Step: func(step string) error {
		if step == os.Getenv(childAt) {
			self, err := os.FindProcess(os.Getpid())
			if err != nil {
				return err
			}
			_ = self.Kill()
			select {}
		}
		return nil
	}}
	_, err := Renew(context.Background(), o, anything)
	return err
}

// childUses has the stores open until it is asked to end, as a daemon or a session has.
func childUses(root string) error {
	if len(os.Args) > 1 && os.Args[1] == "daemon" {
		lock, err := store.New(root).AcquireDaemonLock()
		if err != nil {
			return err
		}
		defer func() { _ = lock.Close() }()
	}
	d, err := store.OpenStores(root, 0)
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }()
	return untilAsked()
}

// TestSomethingThatHoldsTheStoresIsWaitedForInVain is a system that does not say who has them
// open: then the lock itself refuses, and nothing changed.
func TestSomethingThatHoldsTheStoresIsWaitedForInVain(t *testing.T) {
	root := usedRoot(t)
	was := identity(t, root)
	real := factsOf
	t.Cleanup(func() { factsOf = real })
	factsOf = func(int) (facts, bool) { return facts{}, false }
	d, err := store.OpenStores(root, 0)
	must(t, err)
	if _, err := Renew(context.Background(), quick(root), anything); !errors.Is(err, ErrNotNow) || !strings.Contains(err.Error(), "still has the data open") {
		t.Errorf("Renew = %v", err)
	}
	must(t, d.Close())
	if identity(t, root) != was {
		t.Error("the machine changed")
	}
}

// TestWhoOpensTheStoresMeanwhileIsTheNewMachine opens them at every step from where they are
// held: it waits, and is the new machine in the new stores.
func TestWhoOpensTheStoresMeanwhileIsTheNewMachine(t *testing.T) {
	t.Parallel()
	root := usedRoot(t)
	opened := make(chan string, len(renewSteps))
	o := quick(root)
	o.Step = func(step string) error {
		if step == StepStopped {
			return nil // they are not held yet
		}
		go func() {
			d, err := store.OpenStores(root, 0)
			if err != nil {
				opened <- err.Error()
				return
			}
			machine := d.Machine()
			_ = d.Close()
			opened <- machine
		}()
		select {
		case got := <-opened:
			t.Fatalf("the stores were opened by %s while they were replaced", got)
		case <-time.After(20 * time.Millisecond):
		}
		return nil
	}
	done, err := Renew(context.Background(), o, anything)
	must(t, err)
	for range renewSteps {
		if got := <-opened; got != done.ID {
			t.Errorf("a command is of the machine %s, want %s", got, done.ID)
		}
	}
	if _, err := store.OpenStores(filepath.Join(root, "daemon.log"), 0); err == nil {
		t.Error("stores were opened below a file")
	}
}

// TestARenewalThatFailsPutsEverythingBack ends it by an error at every step before the
// exchange, and at the exchange, which not every file system can do. Nothing is left that a
// person could take for the old data.
func TestARenewalThatFailsPutsEverythingBack(t *testing.T) {
	broken := errors.New("broken")
	for _, step := range append(slices.Clone(renewSteps[:len(renewSteps)-1]), "exchange") {
		root := usedRoot(t)
		was, before := identity(t, root), contents(t, root)
		o := quick(root)
		o.Step = func(at string) error {
			if at == step {
				return broken
			}
			return nil
		}
		if step == "exchange" {
			exchange = func(string, string) error { return broken }
		}
		_, err := Renew(context.Background(), o, anything)
		exchange = swap
		if !errors.Is(err, broken) {
			t.Fatalf("%s: Renew = %v", step, err)
		}
		if made := append(asideFolders(t, root), leftOver(t, root)...); len(made) != 0 {
			t.Errorf("%s: the new stores are still there: %v", step, made)
		}
		if fileOf(t, filepath.Join(root, "api", "002-draft.md")) != "a draft" || fileOf(t, filepath.Join(root, ".chains", "shop", "plan-1.md")) != "a plan" {
			t.Errorf("%s: what lay beside the stores is not back", step)
		}
		if machine, names := use(t, root); machine != was.ID || !slices.Equal(names, []string{"api"}) {
			t.Errorf("%s: the machine is %s with %v", step, machine, names)
		}
		for body, n := range contents(t, root) {
			if before[body] > n {
				t.Errorf("%s: %q is gone", step, body)
			}
		}
	}
}

// TestAnErrorAfterTheExchangeKeepsTheOldStores pins that only new stores are cleaned up.
func TestAnErrorAfterTheExchangeKeepsTheOldStores(t *testing.T) {
	t.Parallel()
	root := usedRoot(t)
	was, broken := identity(t, root), errors.New("broken")
	o := quick(root)
	o.Step = func(at string) error {
		if at == StepSwapped {
			return broken
		}
		return nil
	}
	if _, err := Renew(context.Background(), o, anything); !errors.Is(err, broken) {
		t.Fatalf("Renew = %v", err)
	}
	done, err := Unreported(root)
	must(t, err)
	if done == nil || identity(t, root).ID != done.ID {
		t.Fatalf("Unreported = %+v, and the machine is %+v", done, identity(t, root))
	}
	requireAside(t, done.Folder, was.ID)
}

// TestASecondRenewalKeepsBothFolders also has a binding of the same name in between.
func TestASecondRenewalKeepsBothFolders(t *testing.T) {
	t.Parallel()
	root := usedRoot(t)
	first := identity(t, root)
	one, err := Renew(context.Background(), quick(root), anything)
	must(t, err)
	st := store.New(root)
	must(t, st.Save(store.Binding{Name: "api", CWD: root, State: store.StateActive, Round: 1, CreatedAt: clock()}), st.Close())
	o := quick(root)
	o.Now = func() time.Time { return clock().Add(time.Hour) }
	two, err := Renew(context.Background(), o, anything)
	must(t, err)
	if two.OldID != one.ID || two.Folder == one.Folder || two.Bindings != 1 || len(asideFolders(t, root)) != 2 {
		t.Errorf("the second renewal did %+v after %+v", two, one)
	}
	requireAside(t, one.Folder, first.ID)
}

// TestARenewalIsAskedAgainWhenNothingCanBegin pins that what began after the first look still
// refuses it.
func TestARenewalIsAskedAgainWhenNothingCanBegin(t *testing.T) {
	t.Parallel()
	root := usedRoot(t)
	was, asked := identity(t, root), 0
	r := Renewal{Ready: func(context.Context) error {
		if asked++; asked == 2 {
			return refuse("a round began")
		}
		return nil
	}}
	if _, err := Renew(context.Background(), quick(root), r); !errors.Is(err, ErrNotNow) || asked != 2 || identity(t, root) != was {
		t.Errorf("Renew = %v, asked %d times", err, asked)
	}
}
