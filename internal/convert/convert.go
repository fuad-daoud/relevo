package convert

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"syscall"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/diskfree"
)

// Options says what to convert.
type Options struct {
	// Root is the state root that holds the old databases.
	Root string
	// ServeRoot is where a server keeps the folders of its clients' bindings. ""
	// stands for the one under Root.
	ServeRoot string
	// Now is the clock; nil is the real one.
	Now func() time.Time
	// Progress is told what is being done, in a few words each time.
	Progress func(string)
	// Free measures the room on the disk a folder is on; nil asks the system.
	Free func(string) (uint64, error)
	// Step is called after each step with its name, and an error from it ends the
	// conversion there.
	Step func(string) error
	// Asked says that a person asked for this conversion, and not a command that needs the
	// stores. Only then is it tried again after one that was found to be wrong.
	Asked bool
	// LeaveUnsent converts although changes wait to be exchanged with other machines.
	LeaveUnsent bool

	// serveTold says that somebody named ServeRoot.
	serveTold bool
	// stopped are the old processes that were stopped for this conversion.
	stopped []process
	// stopOld ends the old processes that were found; nil is stopAll.
	stopOld func(context.Context, []process) error
	// own are the files that this version locks while it has the stores open, when it is
	// the one to stop and not an older one.
	own []string
	// stopLimit bounds the wait for one process that was asked to end, and graceLimit that
	// for a short command of the old version to be done. 0 stands for the usual ones.
	stopLimit, graceLimit time.Duration
}

// The steps Options.Step is told of.
const (
	StepBuilt    = "built"
	StepCompared = "compared"
	StepListed   = "listed"
	StepFinished = "finished"
)

// ErrDifferent reports stores that do not hold what the old files do. They must not
// be used, and the old files are as they were.
var ErrDifferent = errors.New("the converted data is not the same as the old data, which was not changed")

var errFull = errors.New("the disk is full; the old data was not changed")

// Into makes dir, which must not exist, builds the stores of o.Root's old databases in
// it, compares them with the old files, and marks them as finished. It changes nothing
// outside dir, and leaves dir to the caller whatever happens.
//
// The caller keeps the old version away meanwhile: a write to an old file that this
// notices is an error. dir is a folder under o.Root whose name starts with a dot,
// because a binding can have every other name.
func Into(ctx context.Context, o Options, dir string) (*Report, error) {
	o = o.withDefaults()
	rep := NewReport()
	return rep, o.told(dir, into(ctx, o, dir, rep))
}

// told says first what a person can do something about.
func (o Options) told(dir string, err error) error {
	if isFull(err) || isSQLite(err, sqliteIOErr) && o.noRoom(dir) {
		return fmt.Errorf("%w: %w", errFull, err)
	}
	return err
}

// noRoom reports whether the disk that dir is or would be on is as good as full. SQLite
// says no more than that writing failed when an index of its log cannot grow.
func (o Options) noRoom(dir string) bool {
	free, err := o.Free(filepath.Dir(dir))
	return err == nil && free < roomToGrow
}

func into(ctx context.Context, o Options, dir string, rep *Report) error {
	if name := filepath.Base(dir); name[0] != '.' {
		return fmt.Errorf("convert into %s: the folder's name must start with a dot", dir)
	}
	old, err := openOld(ctx, o.Root)
	if err != nil {
		return err
	}
	defer old.close()
	before, err := fingerprints(old)
	if err != nil {
		return err
	}
	now := o.Now().UTC()
	// The builder holds the documents of all bindings, and the comparison reads them again.
	// Nothing may keep it past this line.
	if err := (&builder{old: old, dir: dir, serve: o.ServeRoot, now: now, progress: o.Progress, rep: rep}).build(ctx); err != nil {
		return err
	}
	if err := o.Step(StepBuilt); err != nil {
		return err
	}
	o.Progress("comparing with the old data")
	found, err := compareInto(ctx, old, dir, o.ServeRoot, o.Progress, rep)
	if err != nil {
		return err
	}
	rep.Differences = append(rep.Differences, found...)
	if n := len(rep.Differences); n > 0 {
		return fmt.Errorf("%d differences, the first is %s: %w", n, rep.Differences[0], ErrDifferent)
	}
	if err := o.Step(StepCompared); err != nil {
		return err
	}
	after, err := fingerprints(old)
	if err != nil {
		return err
	}
	if err := errors.Join(old.unchanged(), sameFingerprints(before, after)); err != nil {
		return err
	}
	o.Progress("opening the list of changes")
	if err := openList(dir, old.self, now); err != nil {
		return err
	}
	if err := errors.Join(ctx.Err(), o.Step(StepListed)); err != nil {
		return err
	}
	if err := finish(ctx, dir, before, now); err != nil {
		return err
	}
	return o.Step(StepFinished)
}

func (o Options) withDefaults() Options {
	o.serveTold = o.serveTold || o.ServeRoot != ""
	if o.ServeRoot == "" {
		o.ServeRoot = filepath.Join(o.Root, "serve")
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Free == nil {
		o.Free = diskfree.Free
	}
	if o.Progress == nil {
		o.Progress = func(string) {}
	}
	if o.Step == nil {
		o.Step = func(string) error { return nil }
	}
	if o.stopLimit == 0 {
		o.stopLimit = defaultStopLimit
	}
	if o.graceLimit == 0 {
		o.graceLimit = defaultGraceLimit
	}
	if o.stopOld == nil {
		o.stopOld = o.stopAll
	}
	return o
}

// finish marks the stores as whole and puts them on the disk. Only stores with the
// mark may be taken into use.
func finish(ctx context.Context, dir string, from []fingerprint, now time.Time) error {
	if err := mark(ctx, dir, from, now); err != nil {
		return err
	}
	for _, path := range []string{db.SharedPath(dir), db.PrivatePath(dir)} {
		if err := settle(ctx, path); err != nil {
			return fmt.Errorf("finish %s: %w", path, err)
		}
	}
	return flushFolder(dir)
}

func isFull(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, syscall.ENOSPC) || runtime.GOOS == "windows" && errors.Is(err, windowsFull) || isSQLite(err, sqliteFull)
}

// isSQLite reports an error of SQLite of one kind. What is above the low byte of its code
// says more closely what it was.
func isSQLite(err error, kind int) bool {
	var code interface{ Code() int }
	return errors.As(err, &code) && code.Code()&0xff == kind
}

const (
	sqliteIOErr = 10
	sqliteFull  = 13
	// windowsFull is how Windows says that a disk is full.
	windowsFull = syscall.Errno(112)
	// roomToGrow is more than SQLite ever adds to a file at once.
	roomToGrow = 1 << 20
)
