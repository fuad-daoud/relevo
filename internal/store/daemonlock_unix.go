//go:build unix

package store

import (
	"fmt"
	"os"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/fuad-daoud/relevo/internal/flock"
)

// HandOff runs exec with the descriptor that holds this lock open across it, so
// the image that replaces this one is the daemon from its first instruction and
// no other process can become a second one in between. exec does not return when
// it works; when it fails the lock stays held here.
//
// A child started meanwhile would inherit the descriptor and keep the lock after
// the daemon is gone, so none can start until exec returns.
func (l *DaemonLock) HandOff(exec func(fd int) error) error {
	fd := int(l.f.Fd())
	syscall.ForkLock.Lock()
	defer syscall.ForkLock.Unlock()
	if _, err := unix.FcntlInt(uintptr(fd), unix.F_SETFD, 0); err != nil {
		return fmt.Errorf("keep %s across the exec: %w", l.f.Name(), err)
	}
	defer unix.CloseOnExec(fd)
	return exec(fd)
}

// AdoptDaemonLock takes over the daemon lock the previous image handed to this
// one on fd, and reports false when fd does not hold it: the state root was
// replaced, or the number names some other file. Such a descriptor is left as it
// is, because it may belong to anything.
func (s *Store) AdoptDaemonLock(fd int) (*DaemonLock, bool) {
	var held, current unix.Stat_t
	if fd < 0 || unix.Fstat(fd, &held) != nil || unix.Stat(s.daemonLockPath(), &current) != nil {
		return nil, false
	}
	if held.Dev != current.Dev || held.Ino != current.Ino {
		return nil, false
	}
	unix.CloseOnExec(fd)
	f := os.NewFile(uintptr(fd), s.daemonLockPath())
	if locked, err := flock.Try(f); err != nil || !locked {
		_ = f.Close()
		return nil, false
	}
	return &DaemonLock{f: f}, true
}
