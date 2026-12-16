// Package flock takes advisory locks on files: the queues relevo's processes wait
// in before they write. The kernel holds each lock, so one held
// by a killed process is free at once and no stale lock file is ever reaped.
package flock

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"
)

// ErrTimeout reports a lock another holder kept for the whole limit.
var ErrTimeout = errors.New("lock still held")

// lockFileMode keeps a lock file to its owner: whoever can open one can hold it
// and stop every writer.
const lockFileMode = 0o600

// observer sees every path a lock is asked for, on the asking goroutine.
var observer func(path string)

// SetObserver installs fn to see each path a lock is asked for, on the calling
// goroutine and before it waits. It exists for tests, which read the caller's
// stack to hold the lock order; it must not be set while a lock is being taken.
func SetObserver(fn func(path string)) { observer = fn }

// Acquire takes the exclusive lock on path, creating the file when it is
// missing, and waits at most limit for another holder. The wait blocks in the
// kernel instead of polling, because a poll gives the lock to whoever asks at
// the right moment and lets one writer starve while others keep writing.
//
// A wait that runs out or is cancelled returns at once. The kernel offers no
// way to give up a place in the queue, so the abandoned wait goes on behind it
// and lets go of the lock as soon as it gets it.
//
// The lock is not reentrant: a holder that asks for the same path again waits
// for itself. release may be called more than once.
func Acquire(ctx context.Context, path string, limit time.Duration) (release func(), err error) {
	return acquire(ctx, path, limit, exclusive)
}

// AcquireShared is Acquire for a lock any number of holders keep at once, which
// shuts out only an exclusive holder. The kernel lets a new shared holder in past
// an exclusive one that waits, so whoever waits for the exclusive lock must be
// able to come back later.
func AcquireShared(ctx context.Context, path string, limit time.Duration) (release func(), err error) {
	return acquire(ctx, path, limit, shared)
}

// mode is how a lock is held.
type mode struct {
	try   func(*os.File) (bool, error)
	block func(*os.File) error
}

var (
	exclusive = mode{try: Try, block: lockBlocking}
	shared    = mode{try: TryShared, block: lockSharedBlocking}
)

func acquire(ctx context.Context, path string, limit time.Duration, how mode) (release func(), err error) {
	if observer != nil {
		observer(path)
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("lock %s: %w", path, err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, lockFileMode)
	if err != nil {
		return nil, fmt.Errorf("open lock file: %w", err)
	}
	locked, err := how.try(f)
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("lock %s: %w", path, err)
	}
	if locked {
		return releaser(f), nil
	}
	return wait(ctx, f, path, limit, how)
}

// wait queues for f's lock in the kernel until limit or ctx ends the wait.
//
// The channels settle who owns the lock exactly once: got is unbuffered, so the
// waiting goroutine either hands the lock to a caller that is still listening or
// finds abandoned closed and lets it go.
func wait(ctx context.Context, f *os.File, path string, limit time.Duration, how mode) (func(), error) {
	got := make(chan error)
	abandoned := make(chan struct{})
	go func() {
		err := how.block(f)
		select {
		case got <- err:
		case <-abandoned:
			_ = f.Close()
		}
	}()

	timer := time.NewTimer(limit)
	defer timer.Stop()
	select {
	case err := <-got:
		if err != nil {
			_ = f.Close()
			return nil, fmt.Errorf("lock %s: %w", path, err)
		}
		return releaser(f), nil
	case <-timer.C:
		close(abandoned)
		return nil, fmt.Errorf("lock %s: %w after %s", path, ErrTimeout, limit)
	case <-ctx.Done():
		close(abandoned)
		return nil, fmt.Errorf("lock %s: %w", path, ctx.Err())
	}
}

// releaser lets go of f's lock. Closing the descriptor is the release, and
// os.File ignores a second Close.
func releaser(f *os.File) func() { return func() { _ = f.Close() } }
