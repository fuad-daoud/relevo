package convert

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/fuad-daoud/relevo/internal/flock"
)

const (
	// shadowPrefix starts with a dot because a binding's folder lies in the same
	// place under the binding's name, which never does.
	shadowPrefix = ".stores.reading-"
	shadowLock   = "lock"

	// rootLockLimit is far longer than a sweep takes, so only a holder that is
	// stuck outlasts it.
	rootLockLimit = 30 * time.Second
	rootLockPoll  = 5 * time.Millisecond
)

// shadow is a folder of second names for the old files, so SQLite can read
// them without a trace beside them.
//
// An engine that opens a file in WAL mode writes a -shm next to the name it was
// opened by, read-only or not, and rewrites one that is there. v0.27.3 takes a
// -shm as a sign that another engine used the file and converts it again.
// shadowDSN asks for none, and opened by a second name the engine still reads
// the real file and its real -wal, but whatever it writes after all lands in
// this folder. A killed run leaves only the folder, whose name no old version
// looks at and the next run removes.
type shadow struct {
	dir  string
	lock *os.File
}

// newShadow makes a shadow folder in root, where the old files are, because a
// second name needs the same file system.
func newShadow(ctx context.Context, root string) (*shadow, error) {
	release, err := lockRoot(ctx, root)
	if err != nil {
		return nil, err
	}
	defer release()
	if err := sweepShadows(root); err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp(root, shadowPrefix)
	if err != nil {
		return nil, fmt.Errorf("make a reading folder: %w", err)
	}
	s := &shadow{dir: dir}
	if s.lock, err = lockShadow(dir); err == nil && s.lock == nil {
		err = errors.New("another process took it")
	}
	if err != nil {
		s.remove()
		return nil, fmt.Errorf("lock the reading folder %s: %w", dir, err)
	}
	return s, nil
}

// lockRoot lets one process at a time sweep root and make its folder there. A
// sweep could otherwise take a folder its owner has made and not locked yet.
// The lock is on root itself, because a lock file would be a trace.
func lockRoot(ctx context.Context, root string) (release func(), err error) {
	ctx, cancel := context.WithTimeout(ctx, rootLockLimit)
	defer cancel()
	f, err := os.Open(root)
	if err != nil {
		return nil, fmt.Errorf("lock the old databases' folder: %w", err)
	}
	for {
		held, err := flock.Try(f)
		if held {
			return func() { _ = f.Close() }, nil
		}
		if err == nil {
			select {
			case <-time.After(rootLockPoll):
				continue
			case <-ctx.Done():
				err = ctx.Err()
			}
		}
		_ = f.Close()
		return nil, fmt.Errorf("lock %s, where the old databases are: %w", root, err)
	}
}

// lockShadow returns nil when another process holds dir.
func lockShadow(dir string) (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(dir, shadowLock), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	held, err := flock.Try(f)
	if err != nil || !held {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

// sweepShadows removes the folders killed runs left. The kernel frees a dead
// process's lock, so a folder still locked belongs to a live reader and stays.
func sweepShadows(root string) error {
	entries, err := os.ReadDir(root)
	if err != nil {
		return fmt.Errorf("look for reading folders: %w", err)
	}
	for _, e := range entries {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), shadowPrefix) {
			continue
		}
		if err := sweepShadow(filepath.Join(root, e.Name())); err != nil {
			return err
		}
	}
	return nil
}

// sweepShadow takes a folder that is gone for swept: its owner removes it when
// it closes, which may be at any moment.
func sweepShadow(dir string) error {
	lock, err := lockShadow(dir)
	if err != nil {
		if gone(dir, err) {
			return nil
		}
		return fmt.Errorf("lock the reading folder %s: %w", dir, err)
	}
	if lock != nil {
		(&shadow{dir: dir, lock: lock}).remove()
	}
	return nil
}

// gone tells whether err only says that dir was removed meanwhile. macOS calls it an invalid
// argument to make a file in a folder that is just being removed, so the folder is looked for.
func gone(dir string, err error) bool {
	if errors.Is(err, fs.ErrNotExist) {
		return true
	}
	_, now := os.Lstat(dir)
	return errors.Is(now, fs.ErrNotExist)
}

// link gives the database at path and the -wal beside that name second names
// after name, and returns the database's. Symbolic links are followed first: a
// second name of one would lead from this folder to nowhere.
func (s *shadow) link(path, name string) (string, error) {
	target, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	// The old version only ever wrote a -wal. A rollback journal holds changes
	// still to be undone, which reading without it would show as done.
	if fi, err := os.Stat(target + "-journal"); err == nil && fi.Size() > 0 {
		return "", fmt.Errorf("%s-journal holds an unfinished write: %w", target, errOldShape)
	}
	second := filepath.Join(s.dir, name)
	if err := os.Link(target, second); err != nil {
		return "", err
	}
	wal, err := filepath.EvalSymlinks(path + "-wal")
	if errors.Is(err, fs.ErrNotExist) {
		return second, nil
	}
	if err != nil {
		return "", err
	}
	if err := os.Link(wal, second+"-wal"); err != nil {
		return "", err
	}
	return second, nil
}

// remove ignores its errors: the next run sweeps what is left.
func (s *shadow) remove() {
	_ = os.RemoveAll(s.dir)
	if s.lock != nil {
		_ = s.lock.Close()
	}
}

// shadowDSN opens path read-only. Sorting happens in memory, so no temporary
// file is made anywhere.
//
// It asks for no lock of SQLite's. The engine of v0.27.3 holds a write lock on
// the whole database for as long as it runs, so while the old daemon does, every
// read would fail as busy, and nobody could look before it is stopped. What was
// read is therefore worth nothing until unchanged said so after it. Without a
// lock the engine reads a WAL only in exclusive mode, where it keeps the index
// to it in memory.
func shadowDSN(path string) string {
	noLocks := "unix-none"
	if runtime.GOOS == "windows" {
		noLocks = "win32-none"
	}
	return (&url.URL{Scheme: "file", Path: filepath.ToSlash(path)}).String() +
		"?mode=ro&vfs=" + noLocks + "&_pragma=locking_mode(EXCLUSIVE)&_pragma=query_only(1)&_pragma=temp_store(MEMORY)"
}
