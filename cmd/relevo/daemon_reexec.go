package main

import (
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"time"

	"github.com/fuad-daoud/relevo/internal/store"
)

// daemonLockFDEnv names the descriptor of the daemon lock that an image passes
// to the one that replaces it.
const daemonLockFDEnv = "RELEVO_DAEMON_LOCK_FD"

// daemonDrainWindow bounds how long the daemon lets its open transactions finish
// before it execs the new image.
const daemonDrainWindow = 5 * time.Second

// reexecImage replaces this process; a test puts its own in place.
var reexecImage = reexec

// takeDaemonLock takes the daemon lock, or keeps the one the previous image
// passed on. The variable goes first, so no child of this daemon ever sees it.
func takeDaemonLock(st *store.Store) (*store.DaemonLock, error) {
	v, passed := os.LookupEnv(daemonLockFDEnv)
	_ = os.Unsetenv(daemonLockFDEnv)
	if passed {
		if fd, err := strconv.Atoi(v); err == nil {
			if lock, ok := st.AdoptDaemonLock(fd); ok {
				return lock, nil
			}
		}
		slog.Warn("relevo daemon: the previous image passed on no usable lock", "fd", v)
	}
	return st.AcquireDaemonLock()
}

// reexecDaemon replaces this image with the one now at h.exe. The daemon's own
// transactions finish first, up to the drain window, and the lock is never free
// on the way. It returns only when the exec failed: a non-zero exit then lets
// systemd's Restart=on-failure start the new binary anyway.
func reexecDaemon(h *daemonHandles) error {
	release, err := h.d.HoldWrites(daemonDrainWindow)
	if err != nil {
		slog.Warn("relevo daemon: a transaction outlasted the drain window", "err", err)
	} else {
		defer release()
	}
	h.closeDB()

	env := withEnv(os.Environ(), "RELEVO_REEXEC_FROM", buildVersion())
	execErr := h.lock.HandOff(func(fd int) error {
		return reexecImage(h.exe, append([]string{h.exe}, os.Args[1:]...), withEnv(env, daemonLockFDEnv, strconv.Itoa(fd)))
	})
	return fmt.Errorf("re-exec %s: %w", h.exe, execErr)
}
