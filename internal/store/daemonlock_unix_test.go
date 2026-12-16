//go:build unix

package store

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/fuad-daoud/relevo/internal/flock"
)

// handedOverEnv turns the test binary into the image a daemon replaced itself
// with: it adopts the descriptor the variable names, under the root in
// handedOverRootEnv, and prints what it found.
const (
	handedOverEnv     = "RELEVO_STORE_TEST_ADOPT_FD"
	handedOverRootEnv = "RELEVO_STORE_TEST_ADOPT_ROOT"
)

func init() {
	v := os.Getenv(handedOverEnv)
	if v == "" {
		return
	}
	fd, err := strconv.Atoi(v)
	if err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
	s := New(os.Getenv(handedOverRootEnv))
	lock, ok := s.AdoptDaemonLock(fd)
	running, err := s.DaemonRunning()
	flags, ferr := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0)
	fmt.Printf("adopted=%v running=%v closes_on_exec=%v err=%v\n", ok, running, flags&unix.FD_CLOEXEC != 0, errors.Join(err, ferr))
	_ = lock.Close()
	os.Exit(0)
}

// TestTheLockIsHeldAcrossAnExec drives a real one: a child takes the descriptor
// as the next image does, while this process still holds the lock, so a child
// that had to ask for the lock itself would be refused.
func TestTheLockIsHeldAcrossAnExec(t *testing.T) {
	s := newStore(t)
	held, err := s.AcquireDaemonLock()
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	defer func() { _ = held.Close() }()

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	// The fork lock is held inside HandOff, so the child is started with a copy
	// of the descriptor made there.
	var inherited *os.File
	if err := held.HandOff(func(fd int) error {
		flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0)
		if err != nil || flags&unix.FD_CLOEXEC != 0 {
			t.Errorf("descriptor flags inside the hand-off = %d, %v, want it to survive an exec", flags, err)
		}
		if syscall.ForkLock.TryRLock() {
			syscall.ForkLock.RUnlock()
			t.Error("a child could start while the descriptor survives an exec")
		}
		dup, err := unix.FcntlInt(uintptr(fd), unix.F_DUPFD_CLOEXEC, 0)
		if err != nil {
			return err
		}
		inherited = os.NewFile(uintptr(dup), "lock")
		return nil
	}); err != nil {
		t.Fatalf("HandOff: %v", err)
	}
	defer func() { _ = inherited.Close() }()

	child := exec.Command(exe)
	child.Env = append(os.Environ(), handedOverEnv+"=3", handedOverRootEnv+"="+s.Root())
	child.ExtraFiles = []*os.File{inherited}
	out, err := child.CombinedOutput()
	if err != nil {
		t.Fatalf("the next image: %v: %s", err, out)
	}
	if want := "adopted=true running=true closes_on_exec=true err=<nil>\n"; string(out) != want {
		t.Errorf("the next image said %q, want %q", out, want)
	}
}

// TestAFailedExecKeepsTheLock pins what a failed hand-off leaves: the error, the
// lock, and a descriptor no later child inherits.
func TestAFailedExecKeepsTheLock(t *testing.T) {
	s := newStore(t)
	held, err := s.AcquireDaemonLock()
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	defer func() { _ = held.Close() }()
	boom := errors.New("boom")
	var fd int
	if err := held.HandOff(func(n int) error { fd = n; return boom }); !errors.Is(err, boom) {
		t.Fatalf("HandOff = %v, want the exec's error", err)
	}
	if flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0); err != nil || flags&unix.FD_CLOEXEC == 0 {
		t.Errorf("descriptor flags after a failed exec = %d, %v, want close-on-exec", flags, err)
	}
	if running, err := s.DaemonRunning(); err != nil || !running {
		t.Errorf("DaemonRunning after a failed exec = %v, %v, want true", running, err)
	}
}

// TestAdoptRefusesADescriptorThatIsNotTheLock covers a stale or wrong number: it
// is refused and left open, and the caller takes the lock the ordinary way.
func TestAdoptRefusesADescriptorThatIsNotTheLock(t *testing.T) {
	s := newStore(t)
	other, err := os.Create(filepath.Join(t.TempDir(), "other"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = other.Close() }()
	if _, ok := s.AdoptDaemonLock(int(other.Fd())); ok {
		t.Error("adopted a descriptor with no lock file on disk")
	}
	held, err := s.AcquireDaemonLock()
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	defer func() { _ = held.Close() }()
	if _, ok := s.AdoptDaemonLock(int(other.Fd())); ok {
		t.Error("adopted another file's descriptor")
	}
	if _, ok := s.AdoptDaemonLock(-1); ok {
		t.Error("adopted no descriptor at all")
	}
	if _, err := other.Stat(); err != nil {
		t.Errorf("the refused descriptor was closed: %v", err)
	}

	// The right file, opened here and held elsewhere, is a second daemon.
	second, err := os.OpenFile(filepath.Join(s.Root(), daemonLockFileName), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	dup, err := unix.FcntlInt(second.Fd(), unix.F_DUPFD_CLOEXEC, 0)
	_ = second.Close()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := s.AdoptDaemonLock(dup); ok {
		t.Error("adopted the lock another process holds")
	}
}

// TestAProbeNeverTurnsADaemonAway holds the lock the way a probe does, for
// longer than any probe takes, while a daemon starts.
func TestAProbeNeverTurnsADaemonAway(t *testing.T) {
	s := newStore(t)
	probe, err := s.openDaemonLockFile()
	if err != nil {
		t.Fatal(err)
	}
	if free, err := flock.TryShared(probe); err != nil || !free {
		t.Fatalf("TryShared = %v, %v, want the lock free", free, err)
	}
	time.AfterFunc(60*time.Millisecond, func() { _ = probe.Close() })
	lock, err := s.AcquireDaemonLock()
	if err != nil {
		t.Fatalf("a daemon starting beside a probe: %v", err)
	}
	_ = lock.Close()
}

// TestAProbeIsNotADaemon pins that a verb that looks while another one looks
// still sees that no daemon runs; otherwise neither would start one.
func TestAProbeIsNotADaemon(t *testing.T) {
	s := New(t.TempDir())
	f, err := s.openDaemonLockFile()
	if err != nil {
		t.Fatalf("open the lock: %v", err)
	}
	defer func() { _ = f.Close() }()
	if ok, err := flock.TryShared(f); err != nil || !ok {
		t.Fatalf("probe: %v, %v", ok, err)
	}
	if running, err := s.DaemonRunning(); err != nil || running {
		t.Errorf("DaemonRunning beside another probe = %v, %v, want false", running, err)
	}
}
