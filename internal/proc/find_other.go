//go:build !linux

package proc

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/fuad-daoud/relevo/internal/spawn"
)

// Site is the boot and the user of this relevo, empty where the system names no boot.
func (r *Runner) Site() string {
	boot := bootSession()
	if boot == "" {
		return ""
	}
	return boot + " - " + strconv.Itoa(os.Getuid())
}

// FindByToken can only tell that a process of an earlier boot is gone. macOS shows no
// environment of a process that the system protects, and /bin/sh is one.
func (r *Runner) FindByToken(_ context.Context, q spawn.TokenQuery) (spawn.ProcHandle, bool, error) {
	then, _, _ := strings.Cut(q.Site, " ")
	if now := bootSession(); now != "" && then != "" && then != now {
		return spawn.ProcHandle{}, false, nil
	}
	return spawn.ProcHandle{}, false, fmt.Errorf("%w: this system does not show it", spawn.ErrRunnerUnknown)
}
