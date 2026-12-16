package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/fuad-daoud/relevo/internal/store"
)

// verbArgs is the command line this process runs, recorded before the verb. It
// is empty in a test that calls a verb's function directly, so such a test
// starts no daemon.
var verbArgs []string

// daemonStartEvery is the least time between two starts by one process: a daemon
// that was just asked for may not hold its lock yet.
const daemonStartEvery = 10 * time.Second

// daemonKeepEvery is how often a verb that waits looks for the daemon; a test
// shortens it.
var daemonKeepEvery = 30 * time.Second

// ensured is what this process did about the daemon so far.
var ensured struct {
	sync.Mutex
	// root is the state root a verb opened and wants a daemon for.
	root    string
	started time.Time
}

// ensureDaemon starts the daemon for root when none holds its lock, and returns
// without waiting for the daemon: the caller opens the database itself and needs
// nothing from the daemon to answer. What the caller stores is what the daemon
// acts on, so a machine without one would accept rounds and never run them.
func ensureDaemon(root string, args []string) {
	if !wantsDaemon(args) {
		return
	}
	running, err := store.New(root).DaemonRunning()
	ensured.Lock()
	defer ensured.Unlock()
	ensured.root = root
	if err != nil || running || time.Since(ensured.started) < daemonStartEvery {
		return
	}
	ensured.started = time.Now()
	if err := daemonStarter(root); err != nil && !jsonRequested(args) {
		// The verb goes on: it can read and store without a daemon.
		fmt.Fprintf(os.Stderr, "relevo: the daemon could not be started: %v\n", err)
	}
}

// ensureDaemonAtExit looks once more when the verb is done. A daemon that ran
// when the verb began may have gone idle and left before the verb stored its
// work; the daemon looks for such work after it lets go of its lock, and the
// verb looks for the lock after it stored the work, so one of them sees it.
func ensureDaemonAtExit(args []string) {
	ensured.Lock()
	root := ensured.root
	ensured.Unlock()
	if root != "" {
		ensureDaemon(root, args)
	}
}

// keepDaemon runs keep beside the caller until stop is called. stop returns once
// the look that is under way is over, so none outlives the wait it belongs to.
func keepDaemon(ctx context.Context, ensure func()) (stop func()) {
	ctx, cancel := context.WithCancel(ctx)
	over := make(chan struct{})
	go func() {
		defer close(over)
		keep(ctx, ensure, daemonKeepEvery)
	}()
	return func() {
		cancel()
		<-over
	}
}

// keep calls ensure every so often until ctx ends. A verb that waits for a round
// waits for something only the daemon does, so a daemon that died meanwhile has
// to come back.
func keep(ctx context.Context, ensure func(), every time.Duration) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			ensure()
		}
	}
}

// wantsDaemon reports whether the verb may start a daemon. The verbs that only
// look do not; a prompt and an editor's hook run too often and too fast to start
// one; and the daemon and the server are themselves what would run.
func wantsDaemon(args []string) bool {
	if len(args) == 0 || isPeekArgs(args) || isStatuslineArgs(args) || isHookArgs(args) {
		return false
	}
	return args[0] != "daemon" && args[0] != "serve"
}

// ensureDaemonFor is ensureDaemon for a verb that just opened path. Only the
// machine's own database has a daemon.
func ensureDaemonFor(path string) {
	if path == machineDBPath() {
		ensureDaemon(filepath.Dir(path), verbArgs)
	}
}
