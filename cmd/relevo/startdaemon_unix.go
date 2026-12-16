//go:build unix

package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/store"
	"github.com/fuad-daoud/relevo/internal/tmpdir"
)

// daemonLabel is the launchd label the Makefile's plist installs.
const daemonLabel = "com.github.fuad-daoud.relevo"

// daemonStarter is the auto-start seam a test replaces, so no test starts a
// real process.
var daemonStarter = startDaemon

// startDaemon brings the daemon for root up: the installed systemd user unit, the
// installed launchd plist, or a detached relevo daemon of our own. It waits for a
// service manager's answer, never for the daemon.
func startDaemon(root string) error {
	if relevoUnitInstalled() {
		return askManager(exec.Command("systemctl", "--user", "start", "--no-block", "relevo"))
	}
	if daemonPlistInstalled() {
		return askManager(exec.Command("launchctl", "kickstart",
			"gui/"+strconv.Itoa(os.Getuid())+"/"+daemonLabel))
	}
	return spawnDetachedDaemon(root)
}

// managerAnswerBound is how long a verb waits for the service manager to take the
// request; a test shortens it. Both managers are asked not to wait for the daemon,
// so one that is well answers at once.
var managerAnswerBound = 2 * time.Second

// askManager runs a service manager's command and returns its refusal. Work a verb
// stored would otherwise wait, with no word of it, for a daemon that never comes.
func askManager(cmd *exec.Cmd) error {
	name := filepath.Base(cmd.Path)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	// A child that keeps the manager's stderr open must not hold up the answer.
	cmd.WaitDelay = managerAnswerBound / 4
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("relevo daemon: start: %w", err)
	}
	answer := make(chan error, 1)
	go func() { answer <- cmd.Wait() }()
	select {
	case err := <-answer:
		if err == nil || errors.Is(err, exec.ErrWaitDelay) {
			return nil
		}
		if said := strings.TrimSpace(stderr.String()); said != "" {
			return fmt.Errorf("relevo daemon: %s: %w: %s", name, err, said)
		}
		return fmt.Errorf("relevo daemon: %s: %w", name, err)
	case <-time.After(managerAnswerBound):
		return fmt.Errorf("relevo daemon: %s gave no answer within %s", name, managerAnswerBound)
	}
}

// startDetached starts cmd and collects it in the background, so a verb that lives
// on leaves no zombie behind.
func startDetached(cmd *exec.Cmd) error {
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("relevo daemon: start: %w", err)
	}
	go func() { _ = cmd.Wait() }()
	return nil
}

// relevoUnitInstalled reports whether the systemd user unit is installed. The
// path resolves through userConfigRoot, so a temporary HOME isolates it.
func relevoUnitInstalled() bool {
	dir, err := userConfigRoot()
	if err != nil {
		return false
	}
	return fileExists(filepath.Join(dir, "systemd", "user", "relevo.service"))
}

// daemonPlistInstalled reports whether the launchd plist is installed, under
// the temporary HOME too.
func daemonPlistInstalled() bool {
	home, err := os.UserHomeDir()
	if err != nil {
		return false
	}
	return fileExists(filepath.Join(home, "Library", "LaunchAgents", daemonLabel+".plist"))
}

// daemonAutoExitAfter is how long a CLI-spawned daemon waits, with nothing to
// do, before it exits. It is internal: only the daemon the CLI spawns gets it,
// so a service-managed or hand-started daemon never auto-exits.
const daemonAutoExitAfter = 10 * time.Minute

func daemonArgv(exe string) []string {
	return []string{exe, "daemon", "--auto-exit-after", daemonAutoExitAfter.String()}
}

func daemonLogPath(root string) string { return filepath.Join(root, "daemon.log") }

// detachAttrs puts the spawned daemon in its own session, so it survives the
// CLI that started it and never lives in a harness's process scope.
func detachAttrs() *syscall.SysProcAttr { return &syscall.SysProcAttr{Setsid: true} }

func spawnDetachedDaemon(root string) error {
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("relevo daemon: resolve executable: %w", err)
	}
	if err := os.MkdirAll(root, tmpdir.StateRootMode); err != nil {
		return fmt.Errorf("relevo daemon: create %s: %w", root, err)
	}
	log, err := os.OpenFile(daemonLogPath(root), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("relevo daemon: open log: %w", err)
	}
	defer func() { _ = log.Close() }()
	devnull, err := os.Open(os.DevNull)
	if err != nil {
		return fmt.Errorf("relevo daemon: open %s: %w", os.DevNull, err)
	}
	defer func() { _ = devnull.Close() }()

	argv := daemonArgv(exe)
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Stdin = devnull
	cmd.Stdout = log
	cmd.Stderr = log
	cmd.SysProcAttr = detachAttrs()
	return startDetached(cmd)
}

// The stop seams, which a test replaces so no test signals a process or opens
// a real lock: daemonStopRunning is the daemon lock over the default root,
// daemonStopInfo the running daemon's record, and daemonStopStarted the time a
// pid's process started.
var (
	daemonStopSignal  = func(pid int) error { return syscall.Kill(pid, syscall.SIGTERM) }
	daemonStopRunning = func(root string) (bool, error) { return store.New(root).DaemonRunning() }
	daemonStopSleep   = time.Sleep
	daemonStopInfo    = readDaemonRecord
	daemonStopStarted = procStartUnix
)

const (
	// daemonStopBound is how long daemonStop waits for the lock to clear after
	// SIGTERM before it gives up and reports.
	daemonStopBound = 5 * time.Second
	// daemonStopPoll is how often daemonStop re-checks the lock.
	daemonStopPoll = 50 * time.Millisecond
	// daemonStartSlack is how much later than its own record a daemon's process
	// may seem to have started: the system's clock ticks are coarse, and the
	// clock can be set between the two readings.
	daemonStartSlack = 5 * time.Second
)

// daemonStop stops the daemon this CLI started with SIGTERM to the recorded
// pid and a bounded wait for the lock to clear. A service-managed daemon is
// refused, so the stop never fights the service manager; no SIGKILL.
func daemonStop() error {
	if relevoUnitInstalled() {
		return errors.New("relevo daemon: the systemd user unit owns the daemon; stop it with systemctl --user stop relevo")
	}
	if daemonPlistInstalled() {
		return fmt.Errorf("relevo daemon: the launchd agent owns the daemon; stop it with launchctl kill SIGTERM gui/%d/%s", os.Getuid(), daemonLabel)
	}

	root, err := tmpdir.DefaultRoot()
	if err != nil {
		return err
	}
	// The lock comes first: it is what says a daemon runs. A record alone may be
	// one a killed daemon left behind.
	running, err := daemonStopRunning(root)
	if err != nil {
		return err
	}
	if !running {
		fmt.Println("no daemon is running")
		return nil
	}
	info, err := runningDaemonRecord(root)
	if err != nil {
		return err
	}

	if err := daemonStopSignal(info.PID); err != nil {
		// A pid already gone is the friendly outcome: there is nothing left to
		// stop, and no signal was delivered.
		if errors.Is(err, syscall.ESRCH) {
			fmt.Println("no daemon is running")
			return nil
		}
		return fmt.Errorf("relevo daemon: signal %d: %w", info.PID, err)
	}

	// The loop's nominal wait, not the wall clock, is the bound: each pass
	// sleeps one poll, so a real run waits about daemonStopBound and a test
	// that no-ops the sleep still terminates at the same poll count.
	for waited := time.Duration(0); waited < daemonStopBound; waited += daemonStopPoll {
		running, err := daemonStopRunning(root)
		if err != nil {
			return err
		}
		if !running {
			fmt.Printf("stopped daemon %d\n", info.PID)
			return nil
		}
		daemonStopSleep(daemonStopPoll)
	}
	return fmt.Errorf("relevo daemon: pid %d did not stop within %s", info.PID, daemonStopBound)
}

// runningDaemonRecord is the record of the daemon that holds the lock. A daemon
// writes its record a moment after it takes the lock, so one that is missing, or
// that a killed daemon left, is read again until the bound is over. Signalling
// the pid of a left-over record would stop whatever process has that pid now.
func runningDaemonRecord(root string) (store.DaemonInfo, error) {
	for waited := time.Duration(0); ; waited += daemonStopPoll {
		info, ok, err := daemonStopInfo(root)
		if err != nil {
			return store.DaemonInfo{}, failWrap(codeNotAvailable, err, "relevo daemon: a daemon holds the lock but its record could not be read")
		}
		if ok && recordIsLive(info) {
			return info, nil
		}
		if waited >= daemonStopBound {
			return store.DaemonInfo{}, fail(codeNotAvailable, "relevo daemon: a daemon holds the lock in %s but recorded no pid of its own; stop it by its pid", root)
		}
		daemonStopSleep(daemonStopPoll)
	}
}

// recordIsLive reports whether info's pid is still the process that wrote it: a
// process that started after the record was written is another one. A re-exec
// keeps the process, so a daemon that followed an upgrade started long before
// its record.
func recordIsLive(info store.DaemonInfo) bool {
	if info.PID <= 0 {
		return false
	}
	started, err := daemonStopStarted(info.PID)
	if errors.Is(err, exec.ErrNotFound) {
		return true // no ps on this host, so there is nothing to check against
	}
	if err != nil {
		return false
	}
	return info.StartedAt.IsZero() || !time.Unix(started, 0).After(info.StartedAt.Add(daemonStartSlack))
}

// readDaemonRecord reads the daemon's record read-only, so a stop neither
// migrates the database nor waits for a writer.
func readDaemonRecord(root string) (store.DaemonInfo, bool, error) {
	path := filepath.Join(root, "relevo.db")
	if !fileExists(path) {
		return store.DaemonInfo{}, false, nil
	}
	d, err := openReadOnlyDB(path, db.Options{})
	if err != nil {
		return store.DaemonInfo{}, false, err
	}
	defer func() { _ = d.Close() }()
	return store.NewShared(root, "", d).ReadDaemonInfo()
}
