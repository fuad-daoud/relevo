//go:build unix

package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func init() { cmdTestSpawn = reportSpawn }

// reportSpawn prints the session and the command line this process was given. It
// then lives as long as the file named by cmdTestSpawnEnv, as a daemon outlives
// the verb that started it.
func reportSpawn() int {
	sid, err := unix.Getsid(0)
	if err != nil {
		return 1
	}
	fmt.Printf("%d %s\n", sid, strings.Join(os.Args[1:], " "))
	for end := time.Now().Add(time.Minute); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(os.Getenv(cmdTestSpawnEnv)); err != nil {
			return 0
		}
	}
	return 1
}

// readWhenWritten waits for another process to write a line to path.
func readWhenWritten(t *testing.T, path string) string {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if b, err := os.ReadFile(path); err == nil && strings.HasSuffix(string(b), "\n") {
			return strings.TrimSpace(string(b))
		}
	}
	t.Fatalf("nothing was written to %s", path)
	return ""
}

// TestSpawnDetachedDaemon pins that a daemon a verb starts runs this binary with
// the idle exit, logs under the state root, and leaves the verb's session, so
// the end of a harness's shell does not take it along. The daemon lives on past
// the start, so a start that waited for it would not return.
func TestSpawnDetachedDaemon(t *testing.T) {
	root := verbHome(t)
	alive := filepath.Join(t.TempDir(), "alive")
	if err := os.WriteFile(alive, nil, 0o600); err != nil {
		t.Fatalf("write %s: %v", alive, err)
	}
	t.Setenv(cmdTestSpawnEnv, alive)
	started := make(chan error, 1)
	go func() { started <- startDaemon(root) }()
	select {
	case err := <-started:
		if err != nil {
			t.Fatalf("startDaemon: %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("startDaemon waits for the daemon it started")
	}
	sid, args, _ := strings.Cut(readWhenWritten(t, daemonLogPath(root)), " ")
	if want := "daemon --auto-exit-after " + daemonAutoExitAfter.String(); args != want {
		t.Errorf("the daemon was started with %q, want %q", args, want)
	}
	own, err := unix.Getsid(0)
	if err != nil {
		t.Fatalf("getsid: %v", err)
	}
	if sid == strconv.Itoa(own) {
		t.Error("the daemon runs in the verb's session")
	}
}

// serviceManagers are the two managers a daemon can be started through: the file
// that says the service is installed, and what the manager is asked.
var serviceManagers = []struct{ manager, unit, want string }{
	{"systemctl", "config/systemd/user/relevo.service", "--user start --no-block relevo"},
	{"launchctl", "Library/LaunchAgents/" + daemonLabel + ".plist",
		fmt.Sprintf("kickstart gui/%d/%s", os.Getuid(), daemonLabel)},
}

// installService puts a service file under the test's home and returns the state
// root and the one directory on the PATH.
func installService(t *testing.T, unit string) (root, bin string) {
	t.Helper()
	root = verbHome(t)
	unit = filepath.Join(os.Getenv("HOME"), unit)
	if err := os.MkdirAll(filepath.Dir(unit), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(unit, []byte("x"), 0o644); err != nil {
		t.Fatalf("write the unit: %v", err)
	}
	bin = t.TempDir()
	t.Setenv("PATH", bin)
	return root, bin
}

// fakeManager puts a manager on the PATH that runs body.
func fakeManager(t *testing.T, bin, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatalf("write the fake %s: %v", name, err)
	}
}

// setManagerAnswerBound gives a fake manager another time to answer in.
func setManagerAnswerBound(t *testing.T, bound time.Duration) {
	t.Helper()
	was := managerAnswerBound
	managerAnswerBound = bound
	t.Cleanup(func() { managerAnswerBound = was })
}

// TestARefusedServiceStartIsSaid pins that a manager that takes no request is
// reported with its own words, by the verb that asked, and that the verb still
// answers.
func TestARefusedServiceStartIsSaid(t *testing.T) {
	for _, tc := range serviceManagers {
		t.Run(tc.manager, func(t *testing.T) {
			setManagerAnswerBound(t, 30*time.Second)
			_ = countStarts(t)
			_, bin := installService(t, tc.unit)
			fakeManager(t, bin, tc.manager, "echo 'the unit is masked' >&2; exit 1")
			daemonStarter = startDaemon
			_, stderr, err := captureOutput(t, func() error { return run([]string{"status"}) })
			if err != nil {
				t.Fatalf("status beside a manager that refuses: %v", err)
			}
			for _, want := range []string{"the daemon could not be started", tc.manager, "the unit is masked"} {
				if !strings.Contains(string(stderr), want) {
					t.Errorf("stderr = %q, want %q in it", stderr, want)
				}
			}

			fakeManager(t, bin, tc.manager, "exit 3")
			if err := startDaemon(t.TempDir()); err == nil || !strings.Contains(err.Error(), "exit status 3") {
				t.Errorf("startDaemon beside a silent refusal = %v, want its exit status", err)
			}
		})
	}
}

// TestAManagerThatHangsKeepsNoVerb pins the bound on both waits: for the manager
// itself, and for a child it left behind with its stderr open.
func TestAManagerThatHangsKeepsNoVerb(t *testing.T) {
	sleep, err := exec.LookPath("sleep")
	if err != nil {
		t.Skip("no sleep on this host")
	}
	tc := serviceManagers[0]
	root, bin := installService(t, tc.unit)
	start := time.Now()

	setManagerAnswerBound(t, 200*time.Millisecond)
	fakeManager(t, bin, tc.manager, "exec "+sleep+" 30")
	if err := startDaemon(root); err == nil || !strings.Contains(err.Error(), "no answer") {
		t.Errorf("startDaemon beside a manager that hangs = %v, want it named", err)
	}

	setManagerAnswerBound(t, 4*time.Second)
	fakeManager(t, bin, tc.manager, sleep+" 30 & exit 0")
	if err := startDaemon(root); err != nil {
		t.Errorf("startDaemon beside a manager that answered = %v, want nil", err)
	}
	if took := time.Since(start); took > 20*time.Second {
		t.Errorf("two starts took %s, want them bounded", took)
	}
}

// TestStartDaemonAsksTheInstalledService pins that an installed service is
// started through its manager, and that a manager that is missing is an error.
func TestStartDaemonAsksTheInstalledService(t *testing.T) {
	setManagerAnswerBound(t, 30*time.Second)
	for _, tc := range serviceManagers {
		t.Run(tc.manager, func(t *testing.T) {
			root, bin := installService(t, tc.unit)
			if err := startDaemon(root); err == nil {
				t.Errorf("startDaemon with no %s on the PATH reported nothing", tc.manager)
			}
			asked := filepath.Join(bin, "asked")
			fakeManager(t, bin, tc.manager, "echo \"$@\" > "+asked)
			if err := startDaemon(root); err != nil {
				t.Fatalf("startDaemon: %v", err)
			}
			if got := readWhenWritten(t, asked); got != tc.want {
				t.Errorf("%s was asked %q, want %q", tc.manager, got, tc.want)
			}
			if _, err := os.Stat(daemonLogPath(root)); !os.IsNotExist(err) {
				t.Errorf("a daemon of our own was started beside the service: %v", err)
			}
		})
	}
}

// TestStartDaemonHelpers pins the pure helpers the detached spawn is built
// from; no process is spawned.
func TestStartDaemonHelpers(t *testing.T) {
	if got := daemonArgv("/usr/bin/relevo"); !reflect.DeepEqual(got, []string{"/usr/bin/relevo", "daemon", "--auto-exit-after", daemonAutoExitAfter.String()}) {
		t.Errorf("daemonArgv = %v", got)
	}
	if got, want := daemonLogPath("/tmp/rvo-x"), filepath.Join("/tmp/rvo-x", "daemon.log"); got != want {
		t.Errorf("daemonLogPath = %q, want %q", got, want)
	}
	if attrs := detachAttrs(); attrs == nil || !attrs.Setsid {
		t.Errorf("detachAttrs = %+v, want Setsid", attrs)
	}
}

// TestDaemonUnitDetection pins that the unit and plist probes resolve under the
// environment, so a temporary HOME isolates them.
func TestDaemonUnitDetection(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))

	if relevoUnitInstalled() {
		t.Error("a fresh HOME reports the systemd unit installed")
	}
	if daemonPlistInstalled() {
		t.Error("a fresh HOME reports the launchd plist installed")
	}

	unitDir := filepath.Join(home, "config", "systemd", "user")
	if err := os.MkdirAll(unitDir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", unitDir, err)
	}
	if err := os.WriteFile(filepath.Join(unitDir, "relevo.service"), []byte("x"), 0o644); err != nil {
		t.Fatalf("write unit: %v", err)
	}
	if !relevoUnitInstalled() {
		t.Error("the systemd unit exists but is not detected")
	}

	plistDir := filepath.Join(home, "Library", "LaunchAgents")
	if err := os.MkdirAll(plistDir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", plistDir, err)
	}
	if err := os.WriteFile(filepath.Join(plistDir, daemonLabel+".plist"), []byte("x"), 0o644); err != nil {
		t.Fatalf("write plist: %v", err)
	}
	if !daemonPlistInstalled() {
		t.Error("the launchd plist exists but is not detected")
	}
}
