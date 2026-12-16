package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/flock"
	"github.com/fuad-daoud/relevo/internal/mcp"
	"github.com/fuad-daoud/relevo/internal/relevo"
	"github.com/fuad-daoud/relevo/internal/store"
)

// countStarts puts a starter in place that starts nothing and returns the roots
// it was asked for. This process is made to look as if it had asked for no
// daemon yet.
func countStarts(t *testing.T) func() []string {
	t.Helper()
	var mu sync.Mutex
	var roots []string
	starter, args := daemonStarter, verbArgs
	daemonStarter = func(root string) error {
		mu.Lock()
		defer mu.Unlock()
		roots = append(roots, root)
		return nil
	}
	forgetStarts()
	t.Cleanup(func() {
		daemonStarter, verbArgs = starter, args
		forgetStarts()
	})
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), roots...)
	}
}

// keepEvery shortens the time between two looks of a verb that waits.
func keepEvery(t *testing.T, every time.Duration) {
	t.Helper()
	was := daemonKeepEvery
	daemonKeepEvery = every
	t.Cleanup(func() { daemonKeepEvery = was })
}

// leaveOnceSeen plays a daemon that runs when a verb begins and is gone while the
// verb still works. left is closed once its lock is free.
func leaveOnceSeen(t *testing.T, root string) (left <-chan struct{}) {
	t.Helper()
	lock, err := store.New(root).AcquireDaemonLock()
	if err != nil {
		t.Fatalf("hold the daemon lock: %v", err)
	}
	gone := make(chan struct{})
	go func() {
		defer close(gone)
		eventually(func() bool {
			ensured.Lock()
			defer ensured.Unlock()
			return ensured.root == root
		})
		_ = lock.Close()
	}()
	t.Cleanup(func() { <-gone })
	return gone
}

// eventually polls ok for as long as a loaded machine may need.
func eventually(ok func() bool) bool {
	for end := time.Now().Add(30 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if ok() {
			return true
		}
	}
	return false
}

// openRound stores a binding a wait blocks on, and returns what ends that wait.
func openRound(t *testing.T, root string) (end func()) {
	t.Helper()
	st := store.New(root)
	t.Cleanup(func() { _ = st.Close() })
	b := store.Binding{Name: "b", CWD: root, Round: 1, State: store.StateActive}
	if err := st.Save(b); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if err := st.AppendLog("b", store.LogEntry{
		TS: time.Now(), Round: 1, Direction: store.DirToBuilder, Kind: store.KindPrompt,
	}); err != nil {
		t.Fatalf("AppendLog: %v", err)
	}
	return func() {
		b.State = store.StateDone
		if err := st.Save(b); err != nil {
			t.Errorf("end the wait: %v", err)
		}
	}
}

func forgetStarts() {
	ensured.Lock()
	defer ensured.Unlock()
	ensured.root, ensured.started = "", time.Time{}
}

// verbHome points every root at a fresh directory and returns the state root.
func verbHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, "state"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	return filepath.Dir(machineDBPath())
}

func TestAVerbStartsAStoppedDaemon(t *testing.T) {
	starts := countStarts(t)
	root := verbHome(t)

	if _, _, err := captureOutput(t, func() error { return run([]string{"status"}) }); err != nil {
		t.Fatalf("status with no daemon: %v", err)
	}
	if got := starts(); len(got) != 1 || got[0] != root {
		t.Fatalf("starts = %v, want one for %s", got, root)
	}
	// The daemon just asked for may not hold its lock yet.
	ensureDaemonAtExit([]string{"status"})
	if got := starts(); len(got) != 1 {
		t.Fatalf("starts = %v, want no second one at once", got)
	}

	forgetStarts()
	lock, err := store.New(root).AcquireDaemonLock()
	if err != nil {
		t.Fatalf("hold the daemon lock: %v", err)
	}
	if _, _, err := captureOutput(t, func() error { return run([]string{"status"}) }); err != nil {
		t.Fatalf("status beside a daemon: %v", err)
	}
	if got := starts(); len(got) != 1 {
		t.Fatalf("starts = %v, want none while a daemon runs", got)
	}

	// The daemon leaves while the verb still works.
	if err := lock.Close(); err != nil {
		t.Fatalf("let go of the daemon lock: %v", err)
	}
	ensureDaemonAtExit([]string{"status"})
	if got := starts(); len(got) != 2 {
		t.Fatalf("starts = %v, want another once the daemon is gone", got)
	}
}

// TestACommandLooksAgainWhenItIsDone runs a whole command line whose daemon leaves
// while the verb works: the look at the end brings one back.
func TestACommandLooksAgainWhenItIsDone(t *testing.T) {
	starts := countStarts(t)
	root := verbHome(t)
	end := openRound(t, root)
	left := leaveOnceSeen(t, root)
	go func() { <-left; end() }()

	_, _, _ = captureOutput(t, func() error {
		if code := runCommand([]string{"wait", "--name", "b", "--timeout", "1m"}); code != relevo.WaitGone {
			t.Errorf("wait on a binding marked done exits %d, want %d", code, relevo.WaitGone)
		}
		return nil
	})
	if got := starts(); len(got) != 1 || got[0] != root {
		t.Errorf("starts = %v, want one for %s after the verb", got, root)
	}
}

// TestAWaitBringsItsDaemonBack pins that a wait looks for the daemon while it
// waits: what it waits for is something only the daemon does.
func TestAWaitBringsItsDaemonBack(t *testing.T) {
	starts := countStarts(t)
	keepEvery(t, 10*time.Millisecond)
	root := verbHome(t)
	end := openRound(t, root)
	left := leaveOnceSeen(t, root)
	during := make(chan bool, 1)
	go func() {
		<-left
		during <- eventually(func() bool { return len(starts()) > 0 })
		end()
	}()

	_, _, _ = captureOutput(t, func() error {
		return run([]string{"wait", "--name", "b", "--timeout", "2m"})
	})
	if !<-during {
		t.Error("the wait started no daemon after its own left")
	}
}

// TestTheServerLooksForTheDaemonOnACall runs the MCP server itself. Its own start
// finds a daemon, which is gone by the time a tool is called.
func TestTheServerLooksForTheDaemonOnACall(t *testing.T) {
	starts := countStarts(t)
	root := verbHome(t)
	left := leaveOnceSeen(t, root)

	in, calls, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	stdin := os.Stdin
	os.Stdin = in
	t.Cleanup(func() { os.Stdin = stdin; _ = in.Close() })
	during := make(chan bool, 1)
	go func() {
		defer func() { _ = calls.Close() }()
		<-left
		_, _ = calls.WriteString(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"status","arguments":{"all":true}}}` + "\n")
		during <- eventually(func() bool { return len(starts()) > 0 })
	}()

	if _, stderr, err := captureOutput(t, func() error { return run([]string{"mcp", "--kind", "opencode"}) }); err != nil {
		t.Fatalf("mcp: %v: %s", err, stderr)
	}
	if !<-during {
		t.Error("a tool call started no daemon after the server's own left")
	}
}

// TestAFailedStartNeverFailsTheVerb pins that a verb answers without a daemon,
// and says why there is none only where a person reads it.
func TestAFailedStartNeverFailsTheVerb(t *testing.T) {
	for _, tc := range []struct {
		args []string
		says bool
	}{{[]string{"status"}, true}, {[]string{"status", "--json"}, false}} {
		_ = countStarts(t)
		verbHome(t)
		daemonStarter = func(string) error { return errors.New("no room for a daemon") }
		_, stderr, err := captureOutput(t, func() error { return run(tc.args) })
		if err != nil {
			t.Fatalf("%v with a starter that fails: %v", tc.args, err)
		}
		if got := strings.Contains(string(stderr), "no room for a daemon"); got != tc.says {
			t.Errorf("%v stderr = %q, want the reason in it %v", tc.args, stderr, tc.says)
		}
	}
}

func TestStatusLineNeverStartsADaemon(t *testing.T) {
	starts := countStarts(t)
	verbHome(t)
	devnull, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	stdin := os.Stdin
	os.Stdin = devnull
	t.Cleanup(func() { os.Stdin = stdin; _ = devnull.Close() })

	args := []string{"status", "--line"}
	if _, _, err := captureOutput(t, func() error { return run(args) }); err != nil {
		t.Fatalf("status --line: %v", err)
	}
	ensureDaemonAtExit(args)
	if got := starts(); len(got) != 0 {
		t.Fatalf("the statusline started %v", got)
	}
}

// TestStatusWaitsForNoWriter pins that the verbs that only look answer while
// another process holds the turn to write in both files.
func TestStatusWaitsForNoWriter(t *testing.T) {
	_ = countStarts(t)
	verbHome(t)
	// The first verb creates the files and settles what is written once.
	if _, _, err := captureOutput(t, func() error { return run([]string{"status"}) }); err != nil {
		t.Fatalf("status: %v", err)
	}
	const held = 20 * time.Second
	for _, path := range []string{machineDBPath(), db.SplitPath(machineDBPath())} {
		release, err := flock.Acquire(context.Background(), path+".lock", time.Second)
		if err != nil {
			t.Fatalf("hold the write turn of %s: %v", path, err)
		}
		t.Cleanup(release)
		time.AfterFunc(held, release)
	}
	for _, args := range [][]string{{"status"}, {"status", "--line"}, {"config"}, {"history"}} {
		start := time.Now()
		if _, _, err := captureOutput(t, func() error { return run(args) }); err != nil {
			t.Errorf("%v while another process writes = %v, want an answer", args, err)
		}
		if took := time.Since(start); took > held/2 {
			t.Errorf("%v waited %s for a writer", args, took)
		}
	}
}

func TestWantsDaemon(t *testing.T) {
	for line, want := range map[string]bool{
		"":                               false,
		"status":                         true,
		"send --name x --file y":         true,
		"wait --name x":                  true,
		"mcp":                            true,
		"db rename-repo --from a --to b": true,
		"db relabel --file f":            true,
		"db query SELECT":                false,
		"bugreport":                      false,
		"bugreport --name a --logs":      false,
		"sync-worker":                    false,
		"status --line":                  false,
		"mastermind notice --hook x":     false,
		"daemon":                         false,
		"daemon stop":                    false,
		"daemon --check":                 false,
		"serve":                          false,
		"serve gc":                       false,
	} {
		if got := wantsDaemon(strings.Fields(line)); got != want {
			t.Errorf("wantsDaemon(%q) = %v, want %v", line, got, want)
		}
	}
}

// TestOnlyTheMachineDatabaseHasADaemon covers a server's own database, which a
// verb opens through the same function.
func TestOnlyTheMachineDatabaseHasADaemon(t *testing.T) {
	starts := countStarts(t)
	verbHome(t)
	verbArgs = []string{"status"}
	d, err := openDB(filepath.Join(t.TempDir(), "relevo.db"))
	if err != nil {
		t.Fatalf("openDB: %v", err)
	}
	_ = d.Close()
	if got := starts(); len(got) != 0 {
		t.Errorf("another database started %v", got)
	}
}

// TestPeekLeavesNothingBehind pins the read-only verbs: they start nothing and
// create no database or installation file, even with an agy environment that
// would otherwise be captured.
func TestPeekLeavesNothingBehind(t *testing.T) {
	starts := countStarts(t)
	root := verbHome(t)
	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", "ses_peek")

	_, _, err := captureOutput(t, func() error { return run([]string{"daemon", "--check"}) })
	var ec exitCodeErr
	if !errors.As(err, &ec) || ec.code != 1 {
		t.Fatalf("daemon --check with no daemon = %v, want exitCodeErr{1}", err)
	}
	if got := starts(); len(got) != 0 {
		t.Errorf("the peek started %v", got)
	}
	for _, name := range []string{"relevo.db", "relevo.db-wal", "relevo.db-shm", "installation.json"} {
		if _, serr := os.Stat(filepath.Join(root, name)); !os.IsNotExist(serr) {
			t.Errorf("%s exists after the peek: stat error = %v, want not-exist", name, serr)
		}
	}
}

// stubVerbs answers every tool call with its own name; a wait lasts until its
// call is cancelled.
type stubVerbs struct{ waiting chan struct{} }

func (stubVerbs) Status(context.Context, string, mcp.StatusArgs) (any, error) { return "status", nil }
func (stubVerbs) Send(context.Context, string, mcp.SendArgs) (any, error)     { return "send", nil }
func (stubVerbs) Done(context.Context, string, mcp.DoneArgs) (any, error)     { return "done", nil }
func (stubVerbs) Show(context.Context, string, mcp.ShowArgs) (any, error)     { return "show", nil }
func (stubVerbs) Gate(context.Context, string, mcp.GateArgs) (any, error)     { return "gate", nil }
func (s stubVerbs) Wait(ctx context.Context, _ string, _ mcp.WaitArgs) (any, error) {
	close(s.waiting)
	<-ctx.Done()
	return "wait", ctx.Err()
}

// TestEveryToolCallLooksForTheDaemon pins that a server that outlived its daemon
// brings one back with the next call.
func TestEveryToolCallLooksForTheDaemon(t *testing.T) {
	looks := 0
	v := &daemonVerbs{Verbs: stubVerbs{waiting: make(chan struct{})}, ensure: func() { looks++ }}
	ctx := context.Background()
	for i, call := range []func() (any, error){
		func() (any, error) { return v.Status(ctx, "", mcp.StatusArgs{}) },
		func() (any, error) { return v.Send(ctx, "", mcp.SendArgs{}) },
		func() (any, error) { return v.Done(ctx, "", mcp.DoneArgs{}) },
		func() (any, error) { return v.Show(ctx, "", mcp.ShowArgs{}) },
		func() (any, error) { return v.Gate(ctx, "", mcp.GateArgs{}) },
	} {
		want := []string{"status", "send", "done", "show", "gate"}[i]
		if got, err := call(); err != nil || got != want {
			t.Errorf("call %d = %v, %v, want %s", i, got, err, want)
		}
		if looks != i+1 {
			t.Errorf("%s looked for the daemon %d times, want once", want, looks-i)
		}
	}

	waiting := make(chan struct{})
	v = &daemonVerbs{Verbs: stubVerbs{waiting: waiting}, ensure: func() { looks++ }}
	looks = 0
	wctx, cancel := context.WithCancel(ctx)
	go func() { <-waiting; cancel() }()
	if _, err := v.Wait(wctx, "", mcp.WaitArgs{}); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled wait = %v", err)
	}
	if looks != 1 {
		t.Errorf("the wait looked %d times before its first interval, want once", looks)
	}

	// A wait outlives the daemon its first look found.
	keepEvery(t, time.Millisecond)
	wctx, cancel = context.WithCancel(ctx)
	defer cancel()
	looks = 0
	v = &daemonVerbs{Verbs: stubVerbs{waiting: make(chan struct{})}, ensure: func() {
		if looks++; looks == 3 {
			cancel()
		}
	}}
	stuck := time.AfterFunc(30*time.Second, cancel)
	defer stuck.Stop()
	_, _ = v.Wait(wctx, "", mcp.WaitArgs{})
	if looks < 3 {
		t.Errorf("the wait looked %d times and then no more, want it to go on", looks)
	}
}

// TestKeepLooksUntilTheWaitIsOver pins both ends of a wait's look-out.
func TestKeepLooksUntilTheWaitIsOver(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	looks := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		keep(ctx, func() { looks <- struct{}{} }, time.Millisecond)
	}()
	for range 3 {
		select {
		case <-looks:
		case <-time.After(10 * time.Second):
			t.Fatal("keep stopped looking during the wait")
		}
	}
	cancel()
	for {
		select {
		case <-looks:
		case <-done:
			return
		case <-time.After(10 * time.Second):
			t.Fatal("keep went on after the wait")
		}
	}
}
