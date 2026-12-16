//go:build !unix

package flock

import (
	"errors"
	"os"
	"runtime"
)

// Try refuses here: relevo supports Linux and macOS, and this file exists so the
// tree still compiles elsewhere. Running unlocked would let two writers into the
// state root, which is the corruption the lock exists to prevent.
func Try(*os.File) (bool, error) {
	return false, errors.New("file locking is not implemented on " + runtime.GOOS +
		"; relevo supports Linux and macOS")
}

// TryShared refuses for the same reason.
func TryShared(f *os.File) (bool, error) { return Try(f) }

func lockBlocking(f *os.File) error {
	_, err := Try(f)
	return err
}

func lockSharedBlocking(f *os.File) error { return lockBlocking(f) }
