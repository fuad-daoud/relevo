//go:build unix

package convert

import "syscall"

// nothing only asks whether a process is there.
const (
	nothing   = syscall.Signal(0)
	terminate = syscall.SIGTERM
)
