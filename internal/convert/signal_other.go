//go:build !unix

package convert

import (
	"os"
	"syscall"
)

// Windows has neither, and no relevo with data of its own.
var (
	nothing   os.Signal = syscall.Signal(0)
	terminate           = os.Kill
)
