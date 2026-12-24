//go:build !windows

package convert

import (
	"os"
	"path/filepath"
	"syscall"
)

// childLocksTheDatabases holds the write lock that the engine of v0.27.3 keeps on every file
// of a database it has open.
func childLocksTheDatabases(root string) error {
	for _, name := range []string{oldSharedFile, oldSharedFile + "-wal", oldLocalFile, oldLocalFile + "-wal"} {
		f, err := os.OpenFile(filepath.Join(root, name), os.O_RDWR, 0)
		if err != nil {
			return err
		}
		defer func() { _ = f.Close() }()
		if err := syscall.FcntlFlock(f.Fd(), syscall.F_SETLK, &syscall.Flock_t{Type: syscall.F_WRLCK}); err != nil {
			return err
		}
	}
	return untilAsked()
}
