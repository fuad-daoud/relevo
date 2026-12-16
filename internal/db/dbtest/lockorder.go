package dbtest

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"github.com/fuad-daoud/relevo/internal/flock"
)

// storeLockName is the base name of the store's lock file. It is written out
// because a package below the store cannot import its name; the store's own test
// of the order goes red when the two differ.
const storeLockName = ".lock"

// txFrame is the function every write transaction runs its callback under.
const txFrame = "internal/db.(*DB).tx("

// lockOrder records each time a test took the store's lock while a write
// transaction was open on the same goroutine.
//
// A writer takes the store's lock first and the database's second. The other
// order lets two processes each hold what the other waits for, and it shows only
// under load, so every database-backed suite watches for it instead of one test.
var lockOrder struct {
	sync.Mutex
	breaches []string
}

// watchLockOrder starts the watch. It must run before the tests do.
func watchLockOrder() {
	flock.SetObserver(func(path string) {
		if filepath.Base(path) != storeLockName {
			return
		}
		stack := make([]byte, 64<<10)
		stack = stack[:runtime.Stack(stack, false)]
		if !strings.Contains(string(stack), txFrame) {
			return
		}
		lockOrder.Lock()
		defer lockOrder.Unlock()
		lockOrder.breaches = append(lockOrder.breaches, string(stack))
	})
}

// LockOrderBreaches runs fn and returns the stack of each breach it caused,
// taking them out of the record. It is for the test that proves the watch sees
// one, and must not run beside parallel tests.
func LockOrderBreaches(fn func()) []string {
	lockOrder.Lock()
	before := len(lockOrder.breaches)
	lockOrder.Unlock()
	fn()
	lockOrder.Lock()
	defer lockOrder.Unlock()
	caught := append([]string(nil), lockOrder.breaches[before:]...)
	lockOrder.breaches = lockOrder.breaches[:before]
	return caught
}

// checkLockOrder fails the binary when a test broke the order.
func checkLockOrder() int {
	lockOrder.Lock()
	defer lockOrder.Unlock()
	if len(lockOrder.breaches) == 0 {
		return 0
	}
	fmt.Fprintf(os.Stderr, "dbtest: the store's lock was taken inside a write transaction %d time(s); take it first. One of them:\n%s\n",
		len(lockOrder.breaches), lockOrder.breaches[0])
	return 1
}
