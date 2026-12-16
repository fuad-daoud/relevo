package filestore

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/fuad-daoud/relevo/internal/flock"
)

// LockName is the base name of the lock file in the store. A saver takes this lock
// before it opens the transaction that names its files, and a test that watches the
// order knows the lock by this name.
const LockName = "files.lock"

// lockLimit is how long a saver waits for a Collect, and a Collect for the savers.
// Either of them ends on its own, and whoever gives up can come back later.
const lockLimit = time.Minute

// Hold keeps Collect away until release. A saver takes it before its first Put and
// releases it after the commit that names what it put. Any number may hold at once.
func (s *Store) Hold() (release func(), err error) {
	release, err = flock.AcquireShared(context.Background(), s.lock(), lockLimit)
	if err != nil {
		return nil, fmt.Errorf("filestore: hold: %w", err)
	}
	return release, nil
}

// Collect removes every stored file that used answers false for, and sweeps. While
// it runs nothing is saved, so a file used does not know is one that no commit can
// still be about to name. An error from used ends it, with what was already removed
// left removed.
func (s *Store) Collect(used func(hash string) (bool, error)) (removed int, err error) {
	release, err := flock.Acquire(context.Background(), s.lock(), lockLimit)
	if err != nil {
		return 0, fmt.Errorf("filestore: collect: %w", err)
	}
	defer release()
	err = s.Walk(func(hash string, _ int64) error {
		keep, err := used(hash)
		if err != nil || keep {
			return err
		}
		if err := s.remove(hash); err != nil {
			return err
		}
		removed++
		return nil
	})
	if err != nil {
		return removed, fmt.Errorf("filestore: collect: %w", err)
	}
	_ = s.Sweep() // the unused files are gone, and a leftover waits for the next sweep
	return removed, nil
}

func (s *Store) remove(hash string) error {
	for _, ext := range storedExts {
		if err := os.Remove(s.path(hash, ext)); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

func (s *Store) lock() string { return filepath.Join(s.dir, LockName) }
