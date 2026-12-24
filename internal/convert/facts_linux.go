package convert

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/fuad-daoud/relevo/internal/tmpdir"
)

// readFacts asks the kernel about a process. known is false when it does not answer, as for
// one of another user.
func readFacts(pid int) (f facts, known bool) {
	dir := fmt.Sprintf("/proc/%d", pid)
	info, err := os.Stat(dir)
	if err != nil {
		return f, false
	}
	owner, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return f, false
	}
	f.uid = int(owner.Uid)
	args, argsErr := os.ReadFile(filepath.Join(dir, "cmdline"))
	env, envErr := os.ReadFile(filepath.Join(dir, "environ"))
	if f.uid != os.Getuid() {
		return f, true // what it says no more decides nothing
	}
	if argsErr != nil || envErr != nil {
		return f, false
	}
	f.args = strings.Split(strings.TrimSuffix(string(args), "\x00"), "\x00")
	f.root = rootIn(string(env))
	// The link leads to the program itself, also when another one has its name by now.
	f.same = sameFile(filepath.Join(dir, "exe"), "/proc/self/exe")
	// A file that was closed in between is none it has open.
	entries, _ := os.ReadDir(filepath.Join(dir, "fd"))
	for _, e := range entries {
		if info, err := os.Stat(filepath.Join(dir, "fd", e.Name())); err == nil {
			f.open = append(f.open, info)
		}
	}
	return f, true
}

// processIDs are the numbers of all processes, none where the kernel does not say.
func processIDs() (all []int) {
	entries, _ := os.ReadDir("/proc")
	for _, e := range entries {
		if pid, err := strconv.Atoi(e.Name()); err == nil {
			all = append(all, pid)
		}
	}
	return all
}

// rootIn is the state root a process with this environment uses.
func rootIn(environ string) string {
	var xdg, home string
	for _, entry := range strings.Split(environ, "\x00") {
		if v, ok := strings.CutPrefix(entry, "XDG_STATE_HOME="); ok {
			xdg = v
		}
		if v, ok := strings.CutPrefix(entry, "HOME="); ok {
			home = v
		}
	}
	return tmpdir.RootFor(xdg, home)
}
