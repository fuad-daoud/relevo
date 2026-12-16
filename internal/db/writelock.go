package db

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/fuad-daoud/relevo/internal/flock"
)

// writeLockPath names the file every writer of path queues on before it opens a
// transaction, in every process. SQLite alone gives a free write slot to
// whichever waiter happens to ask next, so under several busy processes one can
// wait past any limit; the kernel's queue on this file is what keeps the wait
// short.
//
// The path is canonical so two spellings of one file share one queue. relevo
// 0.27 and older hold a lock on this same file for as long as they have the
// database open, so beside a daemon that old a write waits and is then refused.
func writeLockPath(path string) string { return canonicalPath(path) + ".lock" }

// canonicalPath is the absolute path with every symlink resolved. A path that
// cannot be resolved falls back to its cleaned absolute form, which still merges
// the relative and absolute spellings.
func canonicalPath(path string) string {
	abs, err := filepath.Abs(path)
	if err != nil {
		return filepath.Clean(path)
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return abs
	}
	return resolved
}

// writeTurn waits at most limit for this handle's turn to write; release ends
// it. The turn is taken after a pooled connection and given up after COMMIT or
// ROLLBACK, so nothing is opened while other processes wait. A caller that also
// needs the store's lock takes that one first: the other order lets two
// processes each hold what the other waits for.
func (d *DB) writeTurn(ctx context.Context, limit time.Duration) (release func(), err error) {
	if d.lockPath == "" {
		return func() {}, nil
	}
	return takeWriteTurn(ctx, d.lockPath, limit)
}

// takeWriteTurn queues on lockPath. A turn that never came is ErrBusy: the
// database is in use and the caller may ask again.
func takeWriteTurn(ctx context.Context, lockPath string, limit time.Duration) (func(), error) {
	release, err := flock.Acquire(ctx, lockPath, limit)
	if errors.Is(err, flock.ErrTimeout) {
		return nil, fmt.Errorf("%w: %w", ErrBusy, err)
	}
	if err != nil {
		return nil, NotWritable(err)
	}
	return release, nil
}

// HoldWrites takes the turn to write in both of this handle's files and keeps it
// until release, waiting at most limit for the transactions already open. A
// daemon holds it while it replaces itself, so no write of its own is cut in
// half and other processes wait instead of finding the files busy.
func (d *DB) HoldWrites(limit time.Duration) (release func(), err error) {
	start := time.Now()
	shared, err := d.writeTurn(context.Background(), limit)
	if err != nil {
		return nil, err
	}
	if d.local == nil {
		return shared, nil
	}
	local, err := d.local.writeTurn(context.Background(), limit-time.Since(start))
	if err != nil {
		shared()
		return nil, err
	}
	return func() { local(); shared() }, nil
}

// checkWritable refuses a path this process could not write, before SQLite
// opens it: SQLite opens such a file for reading and reports the trouble only at
// the first write, in words that name neither the file nor the cause.
func checkWritable(lockPath string) error {
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, createFileMode)
	if err != nil {
		return NotWritable(err)
	}
	return f.Close()
}
