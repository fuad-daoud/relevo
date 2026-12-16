//go:build unix

package flock

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// holderEnv turns the test binary into a process that takes the named lock,
// says so on stdout and keeps it until it is killed.
const holderEnv = "RELEVO_FLOCK_TEST_HOLD"

func TestMain(m *testing.M) {
	if path := os.Getenv(holderEnv); path != "" {
		release, err := Acquire(context.Background(), path, time.Minute)
		if err != nil {
			fmt.Println(err)
			os.Exit(1)
		}
		fmt.Println("held")
		time.Sleep(time.Minute)
		release()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func lockPath(t *testing.T) string { return filepath.Join(t.TempDir(), "queue.lock") }

func mustAcquire(t *testing.T, path string, limit time.Duration) func() {
	t.Helper()
	release, err := Acquire(context.Background(), path, limit)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	t.Cleanup(release)
	return release
}

// isFree reports whether the lock can be taken now.
func isFree(t *testing.T, path string) bool {
	t.Helper()
	f, err := os.OpenFile(path, os.O_RDWR, 0o600)
	if err != nil {
		t.Fatalf("open lock file: %v", err)
	}
	defer func() { _ = f.Close() }()
	locked, err := Try(f)
	if err != nil {
		t.Fatalf("Try: %v", err)
	}
	return locked
}

func TestAcquireHoldsTheLockUntilReleased(t *testing.T) {
	path := lockPath(t)
	release := mustAcquire(t, path, time.Second)
	if isFree(t, path) {
		t.Fatal("the lock is free while Acquire holds it")
	}
	release()
	release()
	if !isFree(t, path) {
		t.Fatal("the lock is still held after release")
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("lock file mode = %v, want 0600", info.Mode().Perm())
	}
}

func TestAcquireWaitsForTheHolder(t *testing.T) {
	path := lockPath(t)
	release := mustAcquire(t, path, time.Second)
	var released atomic.Bool
	go func() {
		time.Sleep(100 * time.Millisecond)
		released.Store(true)
		release()
	}()
	mustAcquire(t, path, 10*time.Second)
	if !released.Load() {
		t.Fatal("a second holder got the lock before the first let go")
	}
}

// TestAcquireGivesUpOnTimeAndLetsGoLater pins both halves of a wait that runs
// out: the caller is not kept past its limit, and the abandoned place in the
// queue does not keep the lock once its turn comes.
func TestAcquireGivesUpOnTimeAndLetsGoLater(t *testing.T) {
	path := lockPath(t)
	release := mustAcquire(t, path, time.Second)

	start := time.Now()
	_, err := Acquire(context.Background(), path, 100*time.Millisecond)
	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("Acquire = %v, want ErrTimeout", err)
	}
	if took := time.Since(start); took < 100*time.Millisecond || took > 5*time.Second {
		t.Errorf("Acquire gave up after %s, want about 100ms", took)
	}

	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)
	if _, err := Acquire(ctx, path, time.Minute); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled Acquire = %v, want context.Canceled", err)
	}

	release()
	mustAcquire(t, path, 10*time.Second)
}

func TestAcquireRefusesACancelledContext(t *testing.T) {
	path := lockPath(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Acquire(ctx, path, time.Second); !errors.Is(err, context.Canceled) {
		t.Fatalf("Acquire = %v, want context.Canceled", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a refused Acquire left a lock file: %v", err)
	}
}

func TestAcquireReportsAnUnopenableFile(t *testing.T) {
	_, err := Acquire(context.Background(), filepath.Join(t.TempDir(), "absent", "x.lock"), time.Second)
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("Acquire = %v, want the missing directory", err)
	}
}

func TestAKilledHolderFreesTheLock(t *testing.T) {
	path := lockPath(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	holder := exec.Command(exe)
	holder.Env = append(os.Environ(), holderEnv+"="+path)
	out, err := holder.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := holder.Start(); err != nil {
		t.Fatalf("start the holder: %v", err)
	}
	line, err := bufio.NewReader(out).ReadString('\n')
	if err != nil || line != "held\n" {
		t.Fatalf("holder said %q, %v", line, err)
	}
	if isFree(t, path) {
		t.Fatal("the lock is free while another process holds it")
	}

	time.AfterFunc(100*time.Millisecond, func() { _ = holder.Process.Signal(syscall.SIGKILL) })
	mustAcquire(t, path, 30*time.Second)
	_ = holder.Wait()
}

func TestObserverSeesEachAcquire(t *testing.T) {
	path := lockPath(t)
	var seen []string
	SetObserver(func(p string) { seen = append(seen, p) })
	t.Cleanup(func() { SetObserver(nil) })
	mustAcquire(t, path, time.Second)
	if len(seen) != 1 || seen[0] != path {
		t.Fatalf("observer saw %v, want one %s", seen, path)
	}
}

// TestAProbeSeesTheHolderAndNotAnotherProbe pins what a daemon probe relies on:
// two at once both find the lock free, and each of them finds a holder.
func TestAProbeSeesTheHolderAndNotAnotherProbe(t *testing.T) {
	path := lockPath(t)
	probe := func() (bool, *os.File) {
		t.Helper()
		f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			t.Fatalf("open lock file: %v", err)
		}
		t.Cleanup(func() { _ = f.Close() })
		free, err := TryShared(f)
		if err != nil {
			t.Fatalf("TryShared: %v", err)
		}
		return free, f
	}
	free, first := probe()
	if !free {
		t.Fatal("the first probe found a holder")
	}
	free, second := probe()
	if !free {
		t.Fatal("the second probe took the first for a holder")
	}
	_, _ = first.Close(), second.Close()
	mustAcquire(t, path, time.Second)
	if free, _ := probe(); free {
		t.Fatal("a probe found the lock free while it is held")
	}
}

func TestSharedHoldersShutOutOnlyAnExclusiveOne(t *testing.T) {
	path := lockPath(t)
	share := func(limit time.Duration) (func(), error) {
		return AcquireShared(context.Background(), path, limit)
	}
	first, err := share(time.Second)
	if err != nil {
		t.Fatal(err)
	}
	second, err := share(time.Second)
	if err != nil {
		t.Fatalf("a second shared holder: %v", err)
	}
	first()
	if _, err := Acquire(context.Background(), path, 50*time.Millisecond); !errors.Is(err, ErrTimeout) {
		t.Fatalf("Acquire = %v beside a shared holder, want ErrTimeout", err)
	}
	second()

	release := mustAcquire(t, path, 10*time.Second)
	if _, err := share(50 * time.Millisecond); !errors.Is(err, ErrTimeout) {
		t.Fatalf("AcquireShared = %v beside an exclusive holder, want ErrTimeout", err)
	}
	time.AfterFunc(50*time.Millisecond, release)
	third, err := share(10 * time.Second)
	if err != nil {
		t.Fatalf("AcquireShared after the holder let go: %v", err)
	}
	third()
}
