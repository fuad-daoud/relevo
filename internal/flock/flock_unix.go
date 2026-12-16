//go:build unix

package flock

import (
	"errors"
	"os"
	"syscall"
)

// Try takes the exclusive lock on f without waiting; a lock someone else holds
// is (false, nil), not an error.
func Try(f *os.File) (bool, error) { return try(f, syscall.LOCK_EX) }

func try(f *os.File, how int) (bool, error) {
	for {
		err := syscall.Flock(int(f.Fd()), how|syscall.LOCK_NB)
		switch {
		case err == nil:
			return true, nil
		case errors.Is(err, syscall.EINTR):
			continue
		case errors.Is(err, syscall.EWOULDBLOCK):
			return false, nil
		default:
			return false, err
		}
	}
}

// lockBlocking waits in the kernel's queue for the exclusive lock on f.
func lockBlocking(f *os.File) error { return block(f, syscall.LOCK_EX) }

// lockSharedBlocking is lockBlocking for a shared lock.
func lockSharedBlocking(f *os.File) error { return block(f, syscall.LOCK_SH) }

// block asks again when a signal the Go runtime sends its own threads interrupts
// the call.
func block(f *os.File, how int) error {
	fd := int(f.Fd())
	for {
		err := syscall.Flock(fd, how)
		if !errors.Is(err, syscall.EINTR) {
			return err
		}
	}
}

// TryShared takes a shared lock on f without waiting. It fails only while
// someone holds the exclusive one, so a probe that uses it tells a holder apart
// from another probe.
func TryShared(f *os.File) (bool, error) { return try(f, syscall.LOCK_SH) }
