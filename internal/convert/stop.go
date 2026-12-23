package convert

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/fuad-daoud/relevo/internal/flock"
	"github.com/fuad-daoud/relevo/internal/proc"
)

// The kv rows in which the old daemon and the old server say who they are. Both remove
// theirs when they end well, so one that is there may be a killed one's.
const (
	daemonPointer = "daemon"
	serverPointer = "serve.daemon"
)

// process is an old daemon or server that was proved to be at work on the old data.
type process struct {
	// serves tells the server from the daemon.
	serves  bool
	pid     int
	started time.Time // when it wrote its row
}

func (p process) String() string { return fmt.Sprintf("relevo %s (process %d)", p.verb(), p.pid) }

func (p process) verb() string {
	if p.serves {
		return "serve"
	}
	return "daemon"
}

func names(all []process) string {
	var out []string
	for _, p := range all {
		out = append(out, p.String())
	}
	return strings.Join(out, " and ")
}

// pointer is what both rows have in common.
type pointer struct {
	Root      string    `json:"root"`
	PID       int       `json:"pid"`
	StartedAt time.Time `json:"started_at"`
}

// pointerAt is the row under key, empty where there is none or it cannot be read: the old
// version, too, goes on without one it cannot read.
func (r *oldReader) pointerAt(ctx context.Context, key string) (p pointer, err error) {
	value, ok, err := r.kvValue(ctx, key)
	if err != nil || !ok || json.Unmarshal(value, &p) != nil {
		return pointer{}, err
	}
	return p, nil
}

// serverRoot is where the server last kept its folders, "" when none says so.
func (r *oldReader) serverRoot(ctx context.Context) (string, error) {
	p, err := r.pointerAt(ctx, serverPointer)
	return p.Root, err
}

// oldProcesses are the server and the daemon that run on these files, in the order to stop
// them: the server starts the daemon again.
func (o Options) oldProcesses(ctx context.Context, old *oldReader) (found []process, err error) {
	for _, key := range []string{serverPointer, daemonPointer} {
		at, err := old.pointerAt(ctx, key)
		if err != nil {
			return nil, err
		}
		p := process{serves: key == serverPointer, pid: at.PID, started: at.StartedAt}
		// A daemon that followed an upgrade is this very process, and no old one any more.
		if p.pid <= 0 || p.pid == os.Getpid() {
			continue
		}
		// The daemon holds the files' locks for as long as it runs. Where nobody does, the
		// row is left over, or came with the files from another machine or folder.
		if !p.serves && !o.oldAtWork() {
			continue
		}
		ours, _, err := o.proved(ctx, p)
		if err != nil {
			return nil, err
		}
		if ours {
			found = append(found, p)
		}
	}
	return found, nil
}

// startSlack is how much later than its row a process may seem to have started: the clock
// ticks of its start are coarse, and the clock can be set between the two readings.
const startSlack = 5 * time.Second

// BeganAfter reports whether a process that began then did so only after a row was
// written. It cannot be the one that wrote the row: it was given that one's number.
func BeganAfter(began, wrote time.Time) bool { return began.After(wrote.Add(startSlack)) }

// proved reports whether p is the process that wrote its row, and that on these files, and
// when the process began.
//
// Nobody can write the row of a process that started later, so a number that was given to
// another process since is noticed by its start. That leaves files that were copied from
// where the process runs: the process itself says which files it uses, by the locks it
// holds or by the environment it was started with. The number alone, or a name, would
// stop a daemon of another user, a sandbox or another state root.
func (o Options) proved(ctx context.Context, p process) (ours bool, began time.Time, err error) {
	handle, err := os.FindProcess(p.pid)
	if err != nil || handle.Signal(nothing) != nil {
		return false, began, nil // it is gone, or another user's
	}
	defer func() { _ = handle.Release() }()
	began, err = proc.StartTime(ctx, p.pid)
	if err != nil {
		if handle.Signal(nothing) != nil {
			return false, began, nil
		}
		return false, began, fmt.Errorf("look at %s: %w", p, err)
	}
	if BeganAfter(began, p.started) {
		return false, began, nil
	}
	f, known := factsOf(p.pid)
	switch {
	case known && f.same && o.own == nil:
		return false, began, nil // it followed an upgrade, and waits for this conversion
	case known:
		return f.uid == os.Getuid() && f.runs(p.verb()) && (f.holds(o.locks()) || sameFile(f.root, o.Root)), began, nil
	case handle.Signal(nothing) != nil:
		return false, began, nil // it ended meanwhile
	case p.serves:
		return false, began, refuse("%s may be at work on the old data, and this system does not say: stop it, and then run this again", p)
	}
	// Somebody holds the locks, and the daemon is who does.
	return true, began, nil
}

// factsOf is a variable so a test can answer as a system does that tells nothing.
var factsOf = readFacts

// facts are what a process says about itself.
type facts struct {
	uid  int
	args []string
	// root is the state root its environment names.
	root string
	// same says that it runs the very program that asks, and so is no older version.
	same bool
	// open are the files it has open.
	open []os.FileInfo
}

func (f facts) runs(verb string) bool { return len(f.args) > 1 && f.args[1] == verb }

// command is what it runs, without its arguments: one of them can be a secret.
func (f facts) command() string {
	name := filepath.Base(f.args[0])
	if len(f.args) > 1 {
		name += " " + f.args[1]
	}
	return name
}

func (f facts) holds(paths []string) bool {
	for _, path := range paths {
		info, err := os.Stat(path)
		if err != nil {
			continue
		}
		for _, has := range f.open {
			if os.SameFile(info, has) {
				return true
			}
		}
	}
	return false
}

func sameFile(a, b string) bool {
	one, err := os.Stat(a)
	if err != nil {
		return false
	}
	other, err := os.Stat(b)
	return err == nil && os.SameFile(one, other)
}

// oldLocks are the lock files v0.27.3 holds from its first handle on a database to its
// last, the ones of a database that is not there included: it would make it.
func (o Options) oldLocks() []string {
	var paths []string
	for _, name := range []string{oldSharedFile, oldLocalFile} {
		// It resolves links in the same way, so both ask for one file.
		path, err := filepath.Abs(filepath.Join(o.Root, name))
		if err != nil {
			path = filepath.Join(o.Root, name)
		}
		if target, err := filepath.EvalSymlinks(path); err == nil {
			path = target
		}
		paths = append(paths, path+".lock")
	}
	return paths
}

// locks are the files that whoever has to be stopped holds.
func (o Options) locks() []string {
	if o.own != nil {
		return o.own
	}
	return o.oldLocks()
}

// oldAtWork reports whether a process of the old version has one of the databases open.
func (o Options) oldAtWork() bool {
	for _, path := range o.oldLocks() {
		f, err := os.OpenFile(path, os.O_RDWR, 0)
		if err != nil {
			continue // without its file there is no lock
		}
		free, err := flock.TryShared(f)
		_ = f.Close() // nothing was written
		if err == nil && !free {
			return true
		}
	}
	return false
}

const (
	// The old daemon lets its open work finish before it ends.
	defaultStopLimit  = time.Minute
	defaultGraceLimit = 20 * time.Second
	stopPoll          = 50 * time.Millisecond
)

// holdOld stops the old version and keeps it out until release is called, by the locks it
// asks for before it opens a file. A service manager or a harness may start it again in
// the meantime: it then waits for a lock and gives up.
//
// The wait for the locks begins before anything is stopped, so the old daemon's successor
// comes after us.
func (o Options) holdOld(ctx context.Context, found []process) (release func(), err error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type held struct {
		release func()
		err     error
	}
	got := make(chan held, 1)
	limit := o.graceLimit + time.Duration(len(found))*o.stopLimit
	go func() {
		release, err := lockAll(ctx, o.locks(), limit)
		got <- held{release, err}
	}()
	// Whatever is left of the wait must be over before this returns: it would take the
	// locks later and keep the old version out for nothing.
	giveUp := func(err error) (func(), error) {
		cancel()
		if h := <-got; h.err == nil {
			h.release()
		}
		return nil, err
	}
	for _, p := range found {
		if o.own != nil {
			o.Progress(fmt.Sprintf("stopping the %s", p))
			continue
		}
		o.Progress(fmt.Sprintf("stopping the older %s", p))
	}
	if err := o.stopOld(ctx, found); err != nil {
		return giveUp(err)
	}
	if err := o.Step(StepStopped); err != nil {
		return giveUp(err)
	}
	h := <-got
	if errors.Is(h.err, flock.ErrTimeout) && o.own != nil {
		return nil, refuse("something still has the data open: %s, and then run this again", o.endTheRest(ctx))
	}
	if errors.Is(h.err, flock.ErrTimeout) {
		return nil, refuse("a process of the older relevo still has the data open: %s, and then run this again", o.endTheRest(ctx))
	}
	return h.release, h.err
}

// endTheRest says how to end who has the files open, which are none of the processes that the
// old data names. A person cannot be asked to find them where they can be found here.
func (o Options) endTheRest(ctx context.Context) string {
	var with []string
	for _, pid := range o.holders() {
		if f, known := factsOf(pid); known {
			with = append(with, fmt.Sprintf("%s (it is %s)", howToEnd(ctx, pid), f.command()))
		}
	}
	if len(with) == 0 {
		return "end every daemon, server and command of it"
	}
	return "end it with " + strings.Join(with, " and with ")
}

// holders are the other processes that have one of the files open, none where the kernel
// does not say. An older version is never the program that asks.
func (o Options) holders() (all []int) {
	paths := o.locks()
	for _, pid := range processIDs() {
		if pid == os.Getpid() {
			continue
		}
		if f, known := factsOf(pid); known && (o.own != nil || !f.same) && f.holds(paths) {
			all = append(all, pid)
		}
	}
	return all
}

func lockAll(ctx context.Context, paths []string, limit time.Duration) (release func(), err error) {
	var all []func()
	release = func() {
		for _, one := range all {
			one()
		}
	}
	for _, path := range paths {
		one, err := flock.Acquire(ctx, path, limit)
		if err != nil {
			release()
			return nil, fmt.Errorf("keep relevo away: %w", err)
		}
		all = append(all, one)
	}
	return release, nil
}

// stopAll ends each process and waits until it is gone.
func (o Options) stopAll(ctx context.Context, found []process) error {
	for _, p := range found {
		if err := o.stop(ctx, p); err != nil {
			return err
		}
	}
	return nil
}

func (o Options) stop(ctx context.Context, p process) error {
	// The handle stands for one process, not for a number, so from here on nobody else can
	// be meant. It is proved again, because the proof was about the number.
	handle, err := os.FindProcess(p.pid)
	if err != nil {
		return nil // it is gone
	}
	defer func() { _ = handle.Release() }()
	ours, began, err := o.proved(ctx, p)
	if err != nil || !ours {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, o.stopLimit)
	defer cancel()
	// Its manager could take a signal for a failure and start it again, so it is asked
	// first. It refuses where the service is not the user's to stop.
	if unit, ok := unitOf(ctx, p.pid); !ok || unit.stop(ctx) != nil {
		err = handle.Signal(terminate)
	}
	if err != nil && !errors.Is(err, os.ErrProcessDone) {
		return fmt.Errorf("stop %s: %w", p, err)
	}
	for {
		// One that a harness started stays in the list of processes after its end, for as
		// long as the harness does not ask about it. A failed look says nothing.
		if alive, err := o.alive(ctx, p.pid, began); handle.Signal(nothing) != nil || err == nil && !alive {
			return nil
		}
		select {
		case <-time.After(stopPoll):
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return refuse("%s did not end within %s of being asked to: end it, and then run this again", p, o.stopLimit)
			}
			return ctx.Err()
		}
	}
}
