package dbtest

import (
	"path/filepath"

	"github.com/fuad-daoud/relevo/internal/filestore"
	"github.com/fuad-daoud/relevo/internal/flock"
)

// storeLockName is the base name of the store's lock file. It is written out
// because a package below the store cannot import its name; the store's own test
// of the order goes red when the two differ.
const storeLockName = ".lock"

// lockOrder records each time a test took the store's lock, or the lock of the
// files folder, while a write transaction was open on the same goroutine.
//
// A writer takes these first and the database's last. The other order lets two
// processes each hold what the other waits for, and it shows only under load, so
// every database-backed suite watches for it instead of one test. The files lock
// also stands for the save it covers, which flushes files to the disk while every
// other writer would wait.
var lockOrder = txWatch{what: "the store's lock or the files lock was taken inside a write transaction; take it first"}

// watchLockOrder starts the watch. It must run before the tests do.
func watchLockOrder() {
	flock.SetObserver(func(path string) {
		switch filepath.Base(path) {
		case storeLockName, filestore.LockName:
			lockOrder.note()
		}
	})
}

// LockOrderBreaches runs fn and returns the stack of each breach it caused,
// taking them out of the record. It is for the test that proves the watch sees
// one, and must not run beside parallel tests.
func LockOrderBreaches(fn func()) []string { return lockOrder.take(fn) }
