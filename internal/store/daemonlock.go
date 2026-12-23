package store

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/fuad-daoud/relevo/internal/flock"
	"github.com/fuad-daoud/relevo/internal/tmpdir"
)

var ErrDaemonRunning = errors.New("relevo daemon already running")

// DaemonLock is a held daemon lock. Closing it releases the lock; the kernel
// also drops it when the process exits, so there is no stale lock file to reap.
type DaemonLock struct {
	f *os.File
}

// A probe holds the lock shared for a moment, which keeps a starting daemon out
// of it. The start asks again this often and for this long, so a verb that looks
// for a daemon can never turn one away.
const (
	daemonLockRetry = 25 * time.Millisecond
	daemonLockLimit = 500 * time.Millisecond
)

// AcquireDaemonLock takes the exclusive daemon lock, returning ErrDaemonRunning
// if another process keeps it.
//
// It deliberately does not take s.mu: the daemon holds this lock for its whole
// lifetime and s.mu serialises WithLock, so holding both would deadlock every
// state operation the daemon makes.
func (s *Store) AcquireDaemonLock() (*DaemonLock, error) {
	f, err := s.openDaemonLockFile()
	if err != nil {
		return nil, err
	}

	for start := time.Now(); ; time.Sleep(daemonLockRetry) {
		locked, err := flock.Try(f)
		if err != nil {
			_ = f.Close()
			return nil, fmt.Errorf("lock %s: %w", f.Name(), err)
		}
		if locked {
			return &DaemonLock{f: f}, nil
		}
		if time.Since(start) >= daemonLockLimit {
			_ = f.Close()
			return nil, ErrDaemonRunning
		}
	}
}

// DaemonRunning reports whether a daemon holds the lock, by trying to share it
// and letting go at once. Two probes share it, so neither takes the other for a
// daemon.
func (s *Store) DaemonRunning() (bool, error) {
	f, err := s.openDaemonLockFile()
	if err != nil {
		return false, err
	}
	defer func() { _ = f.Close() }()

	free, err := flock.TryShared(f)
	if err != nil {
		return false, fmt.Errorf("lock %s: %w", f.Name(), err)
	}

	return !free, nil
}

func (s *Store) daemonLockPath() string { return DaemonLockFile(s.root) }

// DaemonLockFile is the file that the daemon of root has locked while it runs.
func DaemonLockFile(root string) string { return filepath.Join(root, daemonLockFileName) }

func (s *Store) openDaemonLockFile() (*os.File, error) {
	if err := os.MkdirAll(s.root, tmpdir.StateRootMode); err != nil {
		return nil, fmt.Errorf("create state root: %w", err)
	}

	path := s.daemonLockPath()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, bindingFileMode)
	if err != nil {
		return nil, fmt.Errorf("open daemon lock: %w", err)
	}
	return f, nil
}

func (l *DaemonLock) Close() error {
	if l == nil || l.f == nil {
		return nil
	}
	if err := l.f.Close(); err != nil {
		return fmt.Errorf("close daemon lock: %w", err)
	}
	l.f = nil
	return nil
}

// Displaced reports whether the lock file at the root is no longer the file
// this lock holds: a state root deleted and re-created under a running daemon
// leaves it holding a lock on an unlinked file, and a second daemon can then
// take the new one.
func (l *DaemonLock) Displaced() bool {
	if l == nil || l.f == nil {
		return false
	}
	held, err := l.f.Stat()
	if err != nil {
		return false
	}
	current, err := os.Stat(l.f.Name())
	if err != nil {
		return errors.Is(err, os.ErrNotExist)
	}
	return !os.SameFile(held, current)
}
