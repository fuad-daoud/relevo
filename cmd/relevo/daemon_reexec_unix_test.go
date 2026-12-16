//go:build unix

package main

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/store"
)

// TestReexecKeepsTheLockAndDrainsTheWrites looks at the state the next image
// starts from: the lock is held and named in the environment, the open
// transaction is committed, and no other process can write in between.
func TestReexecKeepsTheLockAndDrainsTheWrites(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "relevo.db")
	st := store.New(root)
	lock, err := st.AcquireDaemonLock()
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	t.Cleanup(func() { _ = lock.Close() })
	d, err := openDBDirect(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	other, err := openDBDirectWith(path, db.Options{BeginRetry: 50 * time.Millisecond})
	if err != nil {
		t.Fatalf("open as another process: %v", err)
	}
	t.Cleanup(func() { _ = other.Close() })

	inside := make(chan struct{})
	committed := make(chan error, 1)
	go func() {
		committed <- d.Tx(func(tx *db.Tx) error {
			close(inside)
			time.Sleep(100 * time.Millisecond)
			return tx.KVPut("last", []byte(`1`))
		})
	}()
	<-inside

	boom := errors.New("no exec in a test")
	closed := false
	reexecImage = func(exe string, argv, env []string) error {
		if exe != "/new/relevo" || len(argv) == 0 || argv[0] != exe {
			t.Errorf("exec %s %v, want the new image with this one's arguments", exe, argv)
		}
		if !closed {
			t.Error("the database is open at the exec")
		}
		seen := map[string]string{}
		for _, kv := range env {
			k, v, _ := strings.Cut(kv, "=")
			seen[k] = v
		}
		if seen["RELEVO_REEXEC_FROM"] != buildVersion() {
			t.Errorf("RELEVO_REEXEC_FROM = %q, want this version", seen["RELEVO_REEXEC_FROM"])
		}
		fd, err := strconv.Atoi(seen[daemonLockFDEnv])
		if err != nil {
			t.Fatalf("%s = %q: %v", daemonLockFDEnv, seen[daemonLockFDEnv], err)
		}
		if flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0); err != nil || flags&unix.FD_CLOEXEC != 0 {
			t.Errorf("lock descriptor flags = %d, %v, want it to survive the exec", flags, err)
		}
		if running, err := st.DaemonRunning(); err != nil || !running {
			t.Errorf("DaemonRunning at the exec = %v, %v, want true", running, err)
		}
		if _, ok, err := other.KVGet("last"); err != nil || !ok {
			t.Errorf("the open transaction at the exec = %v, %v, want it committed", ok, err)
		}
		if err := other.KVPut("between", []byte(`1`)); !errors.Is(err, db.ErrBusy) {
			t.Errorf("another process's write at the exec = %v, want it to wait", err)
		}
		return boom
	}
	t.Cleanup(func() { reexecImage = reexec })

	err = reexecDaemon(&daemonHandles{exe: "/new/relevo", lock: lock, d: d, closeDB: func() {
		closed = true
		_ = d.Close()
	}})
	if !errors.Is(err, boom) {
		t.Fatalf("reexecDaemon = %v, want the exec's error", err)
	}
	if err := <-committed; err != nil {
		t.Errorf("the open transaction: %v", err)
	}
	if err := other.KVPut("after", []byte(`1`)); err != nil {
		t.Errorf("a write after the failed exec: %v", err)
	}
}

// TestReexecGoesOnPastAStuckWriter pins that a writer that never ends delays an
// upgrade by the drain window and no more.
func TestReexecGoesOnPastAStuckWriter(t *testing.T) {
	root := t.TempDir()
	lock, err := store.New(root).AcquireDaemonLock()
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	t.Cleanup(func() { _ = lock.Close() })
	d, err := openDBDirect(filepath.Join(root, "relevo.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	release, err := d.HoldWrites(time.Second)
	if err != nil {
		t.Fatalf("HoldWrites: %v", err)
	}
	defer release()
	reached := false
	reexecImage = func(string, []string, []string) error { reached = true; return errors.New("no exec in a test") }
	t.Cleanup(func() { reexecImage = reexec })
	if err := reexecDaemon(&daemonHandles{lock: lock, d: d, closeDB: func() { _ = d.Close() }}); err == nil || !reached {
		t.Errorf("reexecDaemon = %v, reached the exec %v, want it reached", err, reached)
	}
}

// TestTakeDaemonLock covers what a starting image finds in its environment.
func TestTakeDaemonLock(t *testing.T) {
	acquire := func(t *testing.T) (*store.Store, int) {
		t.Helper()
		st := store.New(t.TempDir())
		lock, err := st.AcquireDaemonLock()
		if err != nil {
			t.Fatalf("acquire: %v", err)
		}
		t.Cleanup(func() { _ = lock.Close() })
		var fd int
		if err := lock.HandOff(func(n int) error {
			fd, err = unix.FcntlInt(uintptr(n), unix.F_DUPFD_CLOEXEC, 0)
			return err
		}); err != nil {
			t.Fatalf("HandOff: %v", err)
		}
		return st, fd
	}

	t.Run("a lock passed on", func(t *testing.T) {
		st, fd := acquire(t)
		t.Setenv(daemonLockFDEnv, strconv.Itoa(fd))
		lock, err := takeDaemonLock(st)
		if err != nil {
			t.Fatalf("takeDaemonLock with the lock passed on: %v", err)
		}
		_ = lock.Close()
		if v, ok := os.LookupEnv(daemonLockFDEnv); ok {
			t.Errorf("%s = %q is left for this daemon's children", daemonLockFDEnv, v)
		}
	})
	t.Run("nothing passed on beside a daemon", func(t *testing.T) {
		st, fd := acquire(t)
		_ = unix.Close(fd)
		if _, err := takeDaemonLock(st); !errors.Is(err, store.ErrDaemonRunning) {
			t.Errorf("takeDaemonLock beside a daemon = %v, want ErrDaemonRunning", err)
		}
	})
	for _, v := range []string{"", "not a number", "-1"} {
		t.Run("unusable "+v, func(t *testing.T) {
			t.Setenv(daemonLockFDEnv, v)
			lock, err := takeDaemonLock(store.New(t.TempDir()))
			if err != nil {
				t.Fatalf("takeDaemonLock with %q passed on: %v", v, err)
			}
			_ = lock.Close()
		})
	}
}
