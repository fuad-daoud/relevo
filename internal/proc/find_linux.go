package proc

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/fuad-daoud/relevo/internal/spawn"
)

// A relevo killed inside Start leaves a child that has yet to become the supervisor, and
// on a busy machine that takes as long as it likes. findAgainAfter is the pause between
// two looks, and findLooks how many of them such a child gets before relevo cannot tell.
// A process that cannot be read gets fewer: it is either in the middle of an exec, when
// the system refuses even its own user, or it stays unreadable.
const (
	findAgainAfter  = 150 * time.Millisecond
	findLooks       = 20
	unreadableLooks = 5
)

// Site is the boot, the process namespace and the user of this relevo.
func (r *Runner) Site() string {
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return ""
	}
	ns, err := os.Readlink("/proc/self/ns/pid")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(boot)) + " " + ns + " " + strconv.Itoa(os.Getuid())
}

// siteParts splits what Site returns. A site that is not of that form was written
// where the system told less, and nothing can be concluded from it.
func siteParts(site string) (boot, ns, uid string, ok bool) {
	f := strings.Fields(site)
	if len(f) != 3 {
		return "", "", "", false
	}
	return f[0], f[1], f[2], true
}

// FindByToken looks in the start's scope first and then at every process. The scope
// is only a shortcut: its name is used again by the next start of the round, and a
// start that could not have a scope ran without one, so neither an empty scope nor a
// missing one says that the process is gone.
func (r *Runner) FindByToken(ctx context.Context, q spawn.TokenQuery) (spawn.ProcHandle, bool, error) {
	if q.Token == "" {
		return spawn.ProcHandle{}, false, fmt.Errorf("%w: the start has no token", spawn.ErrRunnerUnknown)
	}
	boot, ns, uid, known := siteParts(q.Site)
	hereBoot, hereNS, hereUID, here := siteParts(r.Site())
	if known && here && boot != hereBoot {
		// No process outlives the boot it was started in.
		return spawn.ProcHandle{}, false, nil
	}
	if !known || !here || ns != hereNS {
		return spawn.ProcHandle{}, false, fmt.Errorf("%w: it was started where this relevo does not see the processes", spawn.ErrRunnerUnknown)
	}
	f := finder{entry: []byte(spawn.TokenEnv + "=" + string(q.Token)), root: "/proc", sameUser: uid == hereUID}
	f.self, _ = os.Readlink("/proc/self/exe")

	for _, pid := range scopePIDs(ctx, q.Unit) {
		if m, err := f.look(pid); err == nil && m.found {
			return r.handleOfMatch(ctx, m)
		}
	}
	m, err := f.search(func() { time.Sleep(findAgainAfter) })
	if err != nil {
		return spawn.ProcHandle{}, false, err
	}
	if m.found {
		return r.handleOfMatch(ctx, m)
	}
	if !f.sameUser && os.Getuid() != 0 {
		return spawn.ProcHandle{}, false, fmt.Errorf("%w: another user started it", spawn.ErrRunnerUnknown)
	}
	return spawn.ProcHandle{}, false, nil
}

// handleOfMatch reads the start time through ps, as Start does: a handle is compared
// by its exact start time.
func (r *Runner) handleOfMatch(ctx context.Context, m match) (spawn.ProcHandle, bool, error) {
	started, _, err := psInfo(ctx, m.pid)
	if errors.Is(err, errNoProcess) {
		return spawn.ProcHandle{}, false, nil
	}
	if err != nil {
		return spawn.ProcHandle{}, false, fmt.Errorf("%w: %w", spawn.ErrRunnerUnknown, err)
	}
	return spawn.ProcHandle{PID: m.pid, StartedAt: started.Truncate(time.Second)}, true, nil
}

// scopePIDs lists the processes in unit's scope, nil when there is none to read.
func scopePIDs(ctx context.Context, unit string) []int {
	if unit == "" {
		return nil
	}
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(cctx, "systemctl", "--user", "show", "--property=ControlGroup", "--value", ScopeUnitFileName(unit)).Output()
	group := strings.TrimSpace(string(out))
	if err != nil || group == "" {
		return nil
	}
	procs, err := os.ReadFile(filepath.Join("/sys/fs/cgroup", group, "cgroup.procs"))
	if err != nil {
		return nil
	}
	var pids []int
	for _, line := range strings.Fields(string(procs)) {
		if pid, err := strconv.Atoi(line); err == nil {
			pids = append(pids, pid)
		}
	}
	return pids
}

// finder looks for the supervisor whose environment holds entry.
type finder struct {
	entry []byte
	root  string
	// sameUser is whether the start was made by the user this relevo runs as. Then a
	// process of somebody else cannot be it, whatever it lets us read.
	sameUser bool
	// self is the program this relevo runs, as the system names it.
	self string
}

type match struct {
	found bool
	pid   int
	// ticks is when the process started, in clock ticks since the boot.
	ticks uint64
	// early is a process that has yet to become what it was started as.
	early bool
}

// search scans until the runner is found or cannot come any more. The dead relevo
// starts nothing else, so only a process that was early in every scan can still be it.
// The second scan is made in any case: a relevo at another path is not seen as early.
func (f finder) search(pause func()) (match, error) {
	m, early, err := f.scan()
	for look := 1; !m.found; look++ {
		switch {
		case err != nil && look >= unreadableLooks:
			return match{}, err
		case err == nil && look > 1 && len(early) == 0:
			return match{}, nil
		case look == findLooks:
			return match{}, fmt.Errorf("%w: a process is still being started", spawn.ErrRunnerUnknown)
		}
		pause()
		var now []int
		m, now, err = f.scan()
		early = slices.DeleteFunc(early, func(pid int) bool { return !slices.Contains(now, pid) })
	}
	return m, nil
}

// scan looks at every process, and names those that are early or cannot be read. Of
// several matches the oldest is the runner: a process that copied its environment came
// after it. An error means that a process which may be the runner could not be read.
func (f finder) scan() (match, []int, error) {
	entries, err := os.ReadDir(f.root)
	if err != nil {
		return match{}, nil, fmt.Errorf("%w: %w", spawn.ErrRunnerUnknown, err)
	}
	var best match
	var early []int
	var unread error
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		m, err := f.look(pid)
		if err != nil {
			unread = errors.Join(unread, err)
			early = append(early, pid)
			continue
		}
		if m.early {
			early = append(early, pid)
		}
		if m.found && (!best.found || m.ticks < best.ticks) {
			best = m
		}
	}
	if best.found {
		return best, nil, nil
	}
	return match{}, early, unread
}

// look says whether pid is the supervisor. What tells it from its own children, which
// have the same environment, is its command line, and what tells it from a fork of
// itself, which has that too, is that it leads its session.
func (f finder) look(pid int) (match, error) {
	dir := filepath.Join(f.root, strconv.Itoa(pid))
	if f.sameUser && ownedByOther(dir) {
		return match{}, nil
	}
	cmdline, err := os.ReadFile(filepath.Join(dir, "cmdline"))
	if err != nil {
		return match{}, unreadable(pid, err)
	}
	if !slices.ContainsFunc(bytes.Split(cmdline, []byte{0}), func(arg []byte) bool { return string(arg) == supervisorName }) {
		return match{early: f.early(dir, cmdline)}, nil
	}
	stat, err := os.ReadFile(filepath.Join(dir, "stat"))
	if err != nil {
		return match{}, unreadable(pid, err)
	}
	session, ticks, ok := parseStatSession(string(stat))
	if ok && session != pid {
		return match{}, nil
	}
	environ, err := os.ReadFile(filepath.Join(dir, "environ"))
	if err != nil {
		return match{}, unreadable(pid, err)
	}
	if !slices.ContainsFunc(bytes.Split(environ, []byte{0}), func(e []byte) bool { return bytes.Equal(e, f.entry) }) {
		// The system shows the environment a moment after the command line.
		return match{early: len(environ) == 0}, nil
	}
	return match{found: true, pid: pid, ticks: ticks}, nil
}

// early reports whether a process may be a child of a relevo that has yet to run its own
// program. Before that it is a copy of relevo with one thread, and relevo itself has
// many. In the middle of it the system shows no command line, as it does for a process
// that has ended or is the kernel's, but those have no program either.
func (f finder) early(dir string, cmdline []byte) bool {
	exe, err := os.Readlink(filepath.Join(dir, "exe"))
	if err != nil {
		return false
	}
	if len(cmdline) == 0 {
		return true
	}
	// The program may have been replaced by an update since the child was made.
	const replaced = " (deleted)"
	if f.self == "" || strings.TrimSuffix(exe, replaced) != strings.TrimSuffix(f.self, replaced) {
		return false
	}
	stat, err := os.ReadFile(filepath.Join(dir, "stat"))
	return err == nil && threadsOf(string(stat)) == "1"
}

// threadsOf is the number of threads in one /proc/<pid>/stat line.
func threadsOf(stat string) string {
	fields := strings.Fields(stat[strings.LastIndexByte(stat, ')')+1:])
	if len(fields) < 18 {
		return ""
	}
	return fields[17]
}

// unreadable is nil for a process that ended while it was looked at.
func unreadable(pid int, err error) error {
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
		return nil
	}
	return fmt.Errorf("%w: process %d: %w", spawn.ErrRunnerUnknown, pid, err)
}

// ownedByOther reports whether a process is another user's. The owner of its folder
// is not enough: a process of this user that hides itself is shown as root's, and its
// status then names the real one. What cannot be read rules nothing out.
func ownedByOther(dir string) bool {
	info, err := os.Stat(dir)
	if err != nil {
		return false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(st.Uid) == os.Getuid() {
		return false
	}
	if st.Uid != 0 {
		return true
	}
	status, err := os.ReadFile(filepath.Join(dir, "status"))
	if err != nil {
		return false
	}
	_, after, found := strings.Cut(string(status), "\nUid:")
	ids := strings.Fields(after)
	return found && len(ids) > 0 && ids[0] != strconv.Itoa(os.Getuid())
}

// parseStatSession reads the session and the start time out of one /proc/<pid>/stat
// line, counting from after the command name as ParseProcStatPPID does.
func parseStatSession(stat string) (session int, ticks uint64, ok bool) {
	fields := strings.Fields(stat[strings.LastIndexByte(stat, ')')+1:])
	if len(fields) < 20 {
		return 0, 0, false
	}
	session, serr := strconv.Atoi(fields[3])
	ticks, terr := strconv.ParseUint(fields[19], 10, 64)
	return session, ticks, serr == nil && terr == nil
}
