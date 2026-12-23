//go:build linux

package convert

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/convert/oldfixture"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/flock"
)

func TestTheOldDaemonAndServerAreStopped(t *testing.T) {
	root := emptyRoot(t)
	server := startChild(t, "idle", root, "serve")
	daemon := startChild(t, "old", root, "daemon")
	oldData(t, root, says(daemonPointer, daemon.cmd.Process.Pid, daemon.started, ""),
		says(serverPointer, server.cmd.Process.Pid, server.started, filepath.Join(root, "serve")))
	before := oldFiles(t, root)
	var order []string
	o := quick(root)
	o.Progress = func(doing string) {
		if strings.HasPrefix(doing, "stopping") {
			order = append(order, strings.Fields(doing)[4])
		}
	}
	o.Step = func(step string) error {
		if step == StepChecked && (!server.alive() || !daemon.alive()) {
			t.Error("a process was stopped before the checks were over")
		}
		if step == StepHeld { // only being asked ends them, so this does not wait for long
			server.ended(t)
			daemon.ended(t)
		}
		return nil
	}
	rep, err := Run(context.Background(), o)
	if err != nil || rep == nil {
		t.Fatalf("Run = %v, %v", rep, err)
	}
	if got := strings.Join(order, " "); got != "serve daemon" {
		t.Errorf("stopped %s, want the server first: it starts the daemon again", got)
	}
	for name, c := range map[string]*child{"server": server, "daemon": daemon} {
		if said := c.ended(t); !strings.Contains(said, "asked") {
			t.Errorf("the %s said %q: it was not asked to end", name, said)
		}
	}
	notes := strings.Join(rep.Notes, "\n")
	for _, want := range []string{"relevo serve was stopped: start it again", "relevo daemon was stopped: if a service ran it"} {
		if strings.Count(notes, want) != 1 {
			t.Errorf("the report does not say once that the %s: %q", want, rep.Notes)
		}
	}
	requireWhole(t, root)
	requireUntouched(t, root, before)
}

// TestOnlyTheOldProcessOfTheseFilesIsStopped has a process under the number that the rows
// name, which is not the one that wrote them.
func TestOnlyTheOldProcessOfTheseFilesIsStopped(t *testing.T) {
	for name, tc := range map[string]struct {
		part, verb string
		// elsewhere starts it for another state root.
		elsewhere bool
		// before is how long before its start the row was written.
		before time.Duration
		// locked has somebody else hold the files.
		locked bool
		key    string
	}{
		"a daemon of another root":            {part: "old", verb: "daemon", elsewhere: true, key: daemonPointer},
		"a daemon of another root, locked":    {part: "old", verb: "daemon", elsewhere: true, locked: true, key: daemonPointer},
		"a number used again":                 {part: "idle", verb: "daemon", before: time.Hour, locked: true, key: daemonPointer},
		"another program with that number":    {part: "idle", verb: "status", locked: true, key: daemonPointer},
		"a server of another root":            {part: "idle", verb: "serve", elsewhere: true, key: serverPointer},
		"a server's number used again":        {part: "idle", verb: "serve", before: time.Hour, key: serverPointer},
		"a daemon's row that nothing answers": {part: "idle", verb: "daemon", key: daemonPointer},
	} {
		t.Run(name, func(t *testing.T) {
			root := emptyRoot(t)
			its := root
			if tc.elsewhere {
				its = emptyRoot(t)
			}
			c := startChild(t, tc.part, its, tc.verb)
			oldData(t, root, says(tc.key, c.cmd.Process.Pid, c.started.Add(-tc.before), filepath.Join(root, "serve")))
			if tc.locked {
				f, err := os.OpenFile((Options{Root: root}).oldLocks()[0], os.O_CREATE|os.O_RDWR, 0o600)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = f.Close() }()
				if got, err := flock.Try(f); err != nil || !got {
					t.Fatal(got, err)
				}
			}
			before := oldFiles(t, root)
			rep, err := Run(context.Background(), quick(root))
			if !c.alive() {
				t.Error("a process that is none of these files' was ended")
			}
			switch {
			case tc.locked && (!errors.Is(err, ErrNotNow) || !strings.Contains(err.Error(), "still has the data open")):
				t.Errorf("Run = %v, want a refusal while somebody has the files", err)
			case !tc.locked && (err != nil || rep == nil):
				t.Errorf("Run = %v, %v", rep, err)
			}
			if _, err := os.Stat(filepath.Join(root, ".stores")); (err == nil) == tc.locked {
				t.Errorf("stores: %v", err)
			}
			requireUntouched(t, root, before)
		})
	}
}

// TestARunningServerSaysWhereItKeepsItsFiles: the server's own record names a folder of its
// own, and while the server is at work on these files the record is believed.
func TestARunningServerSaysWhereItKeepsItsFiles(t *testing.T) {
	root := emptyRoot(t)
	server := startChild(t, "idle", root, "serve")
	oldData(t, root, says(serverPointer, server.cmd.Process.Pid, server.started, filepath.Join(t.TempDir(), "serve")))
	rep, err := Run(context.Background(), quick(root))
	if err != nil || rep == nil {
		t.Fatalf("Run = %v, %v", rep, err)
	}
	if said := server.ended(t); !strings.Contains(said, "asked") {
		t.Errorf("the server said %q", said)
	}
	if notes := strings.Join(rep.Notes, "\n"); !strings.Contains(notes, "relevo serve was stopped") || strings.Contains(notes, "relevo daemon was stopped") {
		t.Errorf("only the server was stopped, and the report says %q", rep.Notes)
	}
}

// TestARowOfAProcessThatIsGoneStopsNothing has the server's row outlive it, as a killed one
// leaves it.
func TestARowOfAProcessThatIsGoneStopsNothing(t *testing.T) {
	root := emptyRoot(t)
	gone := exec.Command("true")
	if err := gone.Run(); err != nil {
		t.Fatal(err)
	}
	oldData(t, root, says(serverPointer, gone.Process.Pid, time.Now(), filepath.Join(root, "serve")))
	o := quick(root)
	o.stopOld = func(_ context.Context, found []process) error {
		if len(found) > 0 {
			t.Errorf("%s was to be stopped", names(found))
		}
		return nil
	}
	rep, err := Run(context.Background(), o)
	if err != nil || rep == nil {
		t.Fatalf("Run = %v, %v", rep, err)
	}
	if notes := strings.Join(rep.Notes, "\n"); strings.Contains(notes, "was stopped") {
		t.Errorf("the report says %q", notes)
	}
}

// TestAnInterruptedStopLetsGoOfEverything interrupts the wait for an old daemon that takes
// its time to end.
func TestAnInterruptedStopLetsGoOfEverything(t *testing.T) {
	root := emptyRoot(t)
	c := startChild(t, "stubborn", root, "daemon")
	oldData(t, root, says(daemonPointer, c.cmd.Process.Pid, c.started, ""))
	before := oldFiles(t, root)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	o := quick(root)
	o.Progress = func(doing string) {
		if strings.HasPrefix(doing, "stopping") {
			time.AfterFunc(200*time.Millisecond, cancel)
		}
	}
	rep, err := Run(ctx, o)
	if rep != nil || !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "start it again") {
		t.Errorf("Run = %v, %v", rep, err)
	}
	if !c.alive() {
		t.Error("it was killed")
	}
	if needed, err := Needed(root); err != nil || !needed {
		t.Errorf("needed = %v, %v", needed, err)
	}
	if Converting(root) {
		t.Error("the turn was kept")
	}
	if left := leftOver(t, root); len(left) > 0 {
		t.Errorf("it left %q", left)
	}
	requireUntouched(t, root, before)
}

func TestAProcessOfThisVersionIsNoOldOne(t *testing.T) {
	root := emptyRoot(t)
	p := process{serves: true, started: time.Now()}
	for part, want := range map[string]bool{"idle": true, "upgraded": false} {
		// The same root in its environment and the same verb: only the program differs.
		c := startChild(t, part, root, "serve")
		p.pid, p.started = c.cmd.Process.Pid, c.started
		if ours, _, err := (Options{Root: root}).proved(context.Background(), p); err != nil || ours != want {
			t.Errorf("%s: proved = %v, %v, want %v", part, ours, err, want)
		}
	}
}

func TestAProcessThatDoesNotEndIsNamed(t *testing.T) {
	root := emptyRoot(t)
	c := startChild(t, "stubborn", root, "daemon")
	oldData(t, root, says(daemonPointer, c.cmd.Process.Pid, c.started, ""))
	before := oldFiles(t, root)
	o := quick(root)
	o.stopLimit = 300 * time.Millisecond
	rep, err := Run(context.Background(), o)
	if rep != nil || !errors.Is(err, ErrNotNow) || !strings.Contains(err.Error(), "relevo daemon (process "+strconv.Itoa(c.cmd.Process.Pid)+") did not end") ||
		!strings.Contains(err.Error(), "start it again") {
		t.Errorf("Run = %v, %v", rep, err)
	}
	if !c.alive() {
		t.Error("it was killed, in the middle of whatever it did not want to leave")
	}
	if needed, err := Needed(root); err != nil || !needed {
		t.Errorf("needed = %v, %v", needed, err)
	}
	requireUntouched(t, root, before)
}

// TestAnEndedProcessNobodyAskedAboutHasEnded has a daemon whose parent leaves it in the
// list of processes, as the server of a harness's plugin does.
func TestAnEndedProcessNobodyAskedAboutHasEnded(t *testing.T) {
	root := emptyRoot(t)
	c := startChild(t, "harness", root, "mcp")
	raw, err := os.ReadFile(filepath.Join(filepath.Dir(root), "pid"))
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(string(raw))
	if err != nil {
		t.Fatal(err)
	}
	oldData(t, root, says(daemonPointer, pid, c.started, ""))
	if rep, err := Run(context.Background(), quick(root)); err != nil || rep == nil {
		t.Fatalf("Run = %v, %v", rep, err)
	}
	if !c.alive() {
		t.Error("the parent was ended too")
	}
}

// TestAnOldDaemonThatIsStartedMeanwhileCannotWrite starts one at every step from where the
// files are held, as a service manager or a harness does.
func TestAnOldDaemonThatIsStartedMeanwhileCannotWrite(t *testing.T) {
	root := emptyRoot(t)
	oldData(t, root)
	before := oldFiles(t, root)
	held, tried := false, 0
	o := quick(root)
	o.Step = func(step string) error {
		held = held || step == StepHeld
		if !held {
			return nil
		}
		tried++
		for _, path := range o.oldLocks() {
			f, err := os.OpenFile(path, os.O_RDWR, 0)
			if err != nil {
				return err
			}
			got, err := flock.Try(f)
			_ = f.Close()
			if err != nil || got {
				t.Errorf("%s: %s was free, %v", step, path, err)
			}
		}
		if step == StepHeld {
			c := startChild(t, "late", root, "daemon")
			if said := c.ended(t); !strings.Contains(said, "kept out") {
				t.Errorf("a daemon that started meanwhile said %q", said)
			}
		}
		return nil
	}
	if rep, err := Run(context.Background(), o); err != nil || rep == nil {
		t.Fatalf("Run = %v, %v", rep, err)
	}
	if tried < 8 {
		t.Errorf("looked %d times", tried)
	}
	if o.oldAtWork() {
		t.Error("the files are still held")
	}
	requireUntouched(t, root, before)
}

// TestWhatTheOldVersionDidLastIsLookedAt has the old daemon leave something in the way
// between the first look and its end. The look after its end finds each.
func TestWhatTheOldVersionDidLastIsLookedAt(t *testing.T) {
	for name, tc := range map[string]struct {
		leave func(t *testing.T, root string, full *bool)
		says  string
	}{
		"a change it did not send": {func(t *testing.T, root string, _ *bool) {
			write(t, filepath.Join(root, oldLocalFile), `INSERT INTO shared_pending (origin, seq, entry, parked_at) VALUES ('o', 1, '{}', 'x')`)
		}, "--leave-unsent"},
		"a chain it sent to a server": {func(t *testing.T, root string, _ *bool) {
			write(t, filepath.Join(root, oldSharedFile), `INSERT INTO chains (id, origin, name, status, phase, step, plan, plans, plan_paths, builder, server, created_at, updated_at)
				VALUES ('ch-late', '`+oldfixture.Self+`', 'late', 'running', 'build', 'build', 1, 1, '[]', 'b', 'home', 'x', 'x')`)
		}, "still running: chain late"},
		"a disk it filled": {func(_ *testing.T, _ string, full *bool) { *full = true }, "converting needs"},
		"a file it broke": {func(t *testing.T, root string, _ *bool) {
			if err := os.WriteFile(filepath.Join(root, oldLocalFile), []byte(strings.Repeat("no database", 1000)), 0o600); err != nil {
				t.Error(err)
			}
		}, oldLocalFile},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := emptyRoot(t)
			oldData(t, root)
			o := quick(root)
			full := false
			o.Free = func(string) (uint64, error) {
				if full {
					return 0, nil
				}
				return 1 << 40, nil
			}
			o.stopOld = func(context.Context, []process) error {
				tc.leave(t, root, &full)
				return nil
			}
			rep, err := Run(context.Background(), o)
			if rep != nil || err == nil || !strings.Contains(err.Error(), tc.says) {
				t.Errorf("Run = %v, %v, want it to say %q", rep, err, tc.says)
			}
			if o.oldAtWork() {
				t.Error("the files are still held")
			}
			if left := leftOver(t, root); len(left) > 0 {
				t.Errorf("it left %q", left)
			}
			if _, err := os.Stat(db.StoresDir(root)); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("stores: %v", err)
			}
		})
	}
}

func TestAFailureToStopLetsGoOfTheOldFiles(t *testing.T) {
	root := emptyRoot(t)
	oldData(t, root)
	broken := errors.New("broken")
	// By then the files are held already, as no old process has them.
	afterTheLocks := func(o *Options, err error) func(context.Context, []process) error {
		return func(context.Context, []process) error {
			for end := time.Now().Add(10 * time.Second); !o.oldAtWork() && time.Now().Before(end); {
				time.Sleep(time.Millisecond)
			}
			return err
		}
	}
	for name, harm := range map[string]func(*Options){
		"stopping": func(o *Options) { o.stopOld = afterTheLocks(o, broken) },
		"a step": func(o *Options) {
			o.stopOld = afterTheLocks(o, nil)
			o.Step = func(step string) error {
				if step == StepStopped {
					return broken
				}
				return nil
			}
		},
	} {
		o := quick(root)
		harm(&o)
		if _, err := Run(context.Background(), o); !errors.Is(err, broken) {
			t.Errorf("%s: %v", name, err)
		}
		if o.oldAtWork() {
			t.Errorf("%s: the files are still held", name)
		}
		if needed, err := Needed(root); err != nil || !needed {
			t.Errorf("%s: needed = %v, %v", name, needed, err)
		}
	}
}

func TestRootInAnEnvironment(t *testing.T) {
	for environ, want := range map[string]string{
		"A=1\x00HOME=/home/a\x00":                            "/home/a/.local/state/relevo",
		"HOME=/home/a\x00XDG_STATE_HOME=/srv\x00B=2\x00":     "/srv/relevo",
		"XDG_STATE_HOME=\x00HOME=/home/a":                    "/home/a/.local/state/relevo",
		"NOT_HOME=/x\x00HOME=/home/a\x00MY_XDG_STATE=/y\x00": "/home/a/.local/state/relevo",
	} {
		if got := rootIn(environ); got != want {
			t.Errorf("%q: %s, want %s", environ, got, want)
		}
	}
}

// service has pid run in a service of the user's own manager, which answers and does what
// stops does. No service of this host can be meant: the manager is replaced first, and the
// name is none that exists.
func service(t *testing.T, pid int, stops func() error) (asked *[]string) {
	t.Helper()
	asked = new([]string)
	wasManager, wasGroup := systemctl, cgroupOf
	t.Cleanup(func() { systemctl, cgroupOf = wasManager, wasGroup })
	systemctl = func(_ context.Context, args ...string) (string, error) {
		if len(args) < 2 || args[0] != "--user" || args[len(args)-1] != "relevo-of-a-test.service" {
			t.Errorf("systemctl was asked to %q", args)
			return "", errors.New("not this one")
		}
		*asked = append(*asked, args[1])
		if args[1] == "stop" {
			return "", stops()
		}
		return strconv.Itoa(pid), nil
	}
	cgroupOf = func(of int) (string, error) {
		if of != pid {
			return "0::/session.scope", nil
		}
		return "0::/user.slice/user-1000.slice/user@1000.service/app.slice/relevo-of-a-test.service\n", nil
	}
	return asked
}

// TestAServiceIsStoppedByItsManager: a manager that did not stop the process itself starts
// it again. Nobody but the process that was proved is asked for or signalled.
func TestAServiceIsStoppedByItsManager(t *testing.T) {
	for name, tc := range map[string]struct {
		refuses bool
		// before is how long before the process began the row was written.
		before time.Duration
		// blind has the system tell nothing of the process.
		blind bool
		asked string
		// signalled and ends say what becomes of the process.
		signalled, ends bool
		err             error
	}{
		"its manager stops it":                {asked: "show stop", ends: true},
		"its manager refuses":                 {refuses: true, asked: "show stop", signalled: true, ends: true},
		"another process has its number now":  {before: time.Hour},
		"whose number it is cannot be proved": {blind: true, err: ErrNotNow},
	} {
		t.Run(name, func(t *testing.T) {
			root := emptyRoot(t)
			c := startChild(t, "idle", root, "serve")
			asked := service(t, c.cmd.Process.Pid, func() error {
				if tc.refuses {
					return errors.New("not yours to stop")
				}
				return c.in.Close()
			})
			if tc.blind {
				tellNothing(t, nil)
			}
			p := process{serves: true, pid: c.cmd.Process.Pid, started: c.started.Add(-tc.before)}
			if err := quick(root).withDefaults().stop(context.Background(), p); !errors.Is(err, tc.err) {
				t.Errorf("stop = %v, want %v", err, tc.err)
			}
			if got := strings.Join(*asked, " "); got != tc.asked {
				t.Errorf("its manager was asked to %q, want %q", got, tc.asked)
			}
			if !tc.ends {
				if !c.alive() {
					t.Error("it was ended")
				}
				_ = c.in.Close() // it would have said by now that it was asked to end
			}
			if said := c.ended(t); strings.Contains(said, "asked") != tc.signalled {
				t.Errorf("it said %q, want a signal: %v", said, tc.signalled)
			}
		})
	}
}

// tellNothing has the system know no facts about any process. meanwhile happens as it is
// asked.
func tellNothing(t *testing.T, meanwhile func()) {
	t.Helper()
	was := factsOf
	t.Cleanup(func() { factsOf = was })
	factsOf = func(int) (facts, bool) {
		if meanwhile != nil {
			meanwhile()
		}
		return facts{}, false
	}
}

// TestASystemThatTellsNothingOfAProcess is every one but Linux.
func TestASystemThatTellsNothingOfAProcess(t *testing.T) {
	root := emptyRoot(t)
	c := startChild(t, "idle", root, "serve")
	p := process{pid: c.cmd.Process.Pid, started: c.started}
	tellNothing(t, nil)
	if ours, _, err := (Options{Root: root}).proved(context.Background(), p); err != nil || !ours {
		t.Errorf("the daemon, whose locks are held: %v, %v", ours, err)
	}
	p.serves = true
	if ours, _, err := (Options{Root: root}).proved(context.Background(), p); ours || !errors.Is(err, ErrNotNow) || !strings.Contains(err.Error(), p.String()) {
		t.Errorf("a server that nothing proves: %v, %v", ours, err)
	}
	tellNothing(t, func() { _ = c.in.Close(); <-c.done })
	if ours, _, err := (Options{Root: root}).proved(context.Background(), p); ours || err != nil {
		t.Errorf("one that ended meanwhile: %v, %v", ours, err)
	}
}

// TestWhoeverStillHasTheOldDataIsNamed has a process at work that the old data does not
// name, so nothing stops it.
func TestWhoeverStillHasTheOldDataIsNamed(t *testing.T) {
	root := emptyRoot(t)
	c := startChild(t, "old", root, "daemon", "--password=secret")
	oldData(t, root)
	pid := strconv.Itoa(c.cmd.Process.Pid)
	refused := func(want string) {
		t.Helper()
		_, err := Run(context.Background(), quick(root))
		if !errors.Is(err, ErrNotNow) || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "secret") {
			t.Errorf("Run = %v, want it to say %q", err, want)
		}
	}
	refused("end it with kill " + pid + " (it is relevo daemon), and then")
	service(t, c.cmd.Process.Pid, func() error { t.Error("it was stopped"); return nil })
	refused("end it with systemctl --user stop relevo-of-a-test.service (it is relevo daemon), and then")
	if !c.alive() {
		t.Error("it was ended")
	}
}

// TestWhoeverWritesAllTheTimeIsNamed: no conversion stops them, as none can begin.
func TestWhoeverWritesAllTheTimeIsNamed(t *testing.T) {
	root := emptyRoot(t)
	c := startChild(t, "idle", root, "serve")
	oldData(t, root, says(serverPointer, c.cmd.Process.Pid, c.started, filepath.Join(root, "serve")))
	o := quick(root)
	o.Free = func(string) (uint64, error) {
		appendTo(t, filepath.Join(root, oldSharedFile+"-wal"), "more")
		return 1 << 40, nil
	}
	_, err := Run(context.Background(), o)
	if want := fmt.Sprintf("end relevo serve (process %[1]d) with kill %[1]d, and then", c.cmd.Process.Pid); !errors.Is(err, ErrNotNow) || !strings.Contains(err.Error(), want) {
		t.Errorf("Run = %v, want it to say %q", err, want)
	}
	if !c.alive() {
		t.Error("it was ended")
	}
}

func TestAUnitIsOnlyThatOfItsMainProcess(t *testing.T) {
	raw, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		t.Fatal(err)
	}
	own, inUnit := parseUnit(string(raw))
	self := strconv.Itoa(os.Getpid())
	manager(t, self, nil)
	if u, ok := unitOf(context.Background(), os.Getpid()); ok != inUnit || ok && u != own {
		t.Errorf("unitOf = %+v, %v", u, ok)
	}
	manager(t, "1", nil)
	if u, ok := unitOf(context.Background(), os.Getpid()); ok {
		t.Errorf("the service of another process is taken for this one's: %+v", u)
	}
	manager(t, self, errors.New("no manager"))
	if _, ok := unitOf(context.Background(), os.Getpid()); ok {
		t.Error("a manager that does not answer confirms a service")
	}
	if _, ok := unitOf(context.Background(), -1); ok {
		t.Error("a process that is not there has a service")
	}
}
