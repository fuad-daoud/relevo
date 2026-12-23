package convert

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/flock"
)

// The folders and files a conversion leaves beside the old data. No binding can have a
// name that starts with a dot, and no older relevo looks at one.
const (
	lockFile       = ".stores.lock"
	buildingPrefix = ".stores.building-"
	failedPrefix   = ".stores.failed-"
	asidePrefix    = ".stores.aside-"
	reportFile     = "conversion.txt"
	// folderTime is when a folder was set aside or failed, in its name.
	folderTime = "20060102T150405.000Z"
)

// The steps Options.Step is told of besides those of Into, in their order around it.
const (
	StepLocked  = "locked"
	StepSwept   = "swept"
	StepChecked = "checked"
	StepStopped = "stopped"
	StepHeld    = "held"
	StepAside   = "aside"
	StepRenamed = "renamed"
	StepFlushed = "flushed"
)

// StepTaken is the one of SetAside: the files of rounds are with the stores, which are
// still in use.
const StepTaken = "taken"

// turnLimit is how long a run waits for another one. A large machine takes minutes, and
// the one that waits has nothing better to do: whoever is impatient interrupts it.
const turnLimit = 24 * time.Hour

// Needed reports whether root holds an older relevo's data and no stores.
func Needed(root string) (bool, error) {
	err := db.CheckConverted(db.StoresDir(root))
	if errors.Is(err, db.ErrConvertFirst) {
		return true, nil
	}
	return false, err
}

// Run converts the old data under o.Root and takes the stores into use. The report is nil
// when there was nothing to convert any more, as after another process did it.
//
// Whenever it ends, by an error, a kill or a power cut, the old files are as they were,
// and the stores are either not there or whole: they are built and flushed under another
// name, and one rename makes them the stores. Before the old version is stopped nothing
// has changed but names that start with .stores.
func Run(ctx context.Context, o Options) (rep *Report, err error) {
	o = o.withDefaults()
	if needed, err := Needed(o.Root); err != nil || !needed {
		return nil, err
	}
	release, err := o.takeTurn(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	if needed, err := Needed(o.Root); err != nil || !needed {
		return nil, err
	}
	if err := o.Step(StepLocked); err != nil {
		return nil, err
	}
	if err := sweepBuilding(o.Root); err != nil {
		return nil, err
	}
	if err := o.Step(StepSwept); err != nil {
		return nil, err
	}
	o.Progress("an older relevo's data is here; looking whether it can be converted now")
	found, err := o.check(ctx, true)
	if err != nil {
		return nil, err
	}
	o.ServeRoot, o.serveTold = found.serveRoot, true
	if err := o.Step(StepChecked); err != nil {
		return nil, err
	}
	o.stopped = found.processes
	defer func() {
		if err != nil && len(found.processes) > 0 {
			// Whoever reads the error has to know that the old version does not go on by itself.
			err = fmt.Errorf("%w; %s was asked to stop for this, so start it again to go on with the older version", err, names(found.processes))
		}
	}()
	letGo, err := o.holdOld(ctx, found.processes)
	if err != nil {
		return nil, err
	}
	defer letGo()
	if err := o.Step(StepHeld); err != nil {
		return nil, err
	}
	// What the old version did until it was stopped was not looked at yet.
	if _, err := o.check(ctx, false); err != nil {
		return nil, err
	}
	return o.convert(ctx)
}

// Check reports whether Run would begin to convert root's data now: ErrNotNow says what is
// in the way. It stops nothing and changes nothing.
func Check(ctx context.Context, o Options) error {
	o = o.withDefaults()
	if needed, err := Needed(o.Root); err != nil || !needed {
		return err
	}
	_, err := o.check(ctx, true)
	return err
}

// Converting reports whether a process converts root's data at this moment. It makes and
// changes nothing.
func Converting(root string) bool {
	f, err := os.OpenFile(filepath.Join(root, lockFile), os.O_RDWR, 0)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }() // nothing was written
	free, err := flock.TryShared(f)
	return err == nil && !free
}

// takeTurn lets one process at a time convert or set aside. The kernel frees the lock of
// a killed one.
func (o Options) takeTurn(ctx context.Context) (release func(), err error) {
	path := filepath.Join(o.Root, lockFile)
	if release, err = flock.Acquire(ctx, path, time.Millisecond); !errors.Is(err, flock.ErrTimeout) {
		return release, db.NotWritable(err)
	}
	o.Progress("another relevo command is converting the data; waiting for it")
	return flock.Acquire(ctx, path, turnLimit)
}

// sweepBuilding removes what killed runs built. The caller has the turn, so nobody builds
// in any of these.
func sweepBuilding(root string) error {
	names, err := foldersNamed(root, buildingPrefix)
	if err != nil {
		return err
	}
	for _, name := range names {
		if err := os.RemoveAll(filepath.Join(root, name)); err != nil {
			return fmt.Errorf("remove what an interrupted conversion left: %w", err)
		}
	}
	return nil
}

// foldersNamed are the names under root that start with prefix, the oldest first where
// the rest of the name is a time.
func foldersNamed(root, prefix string) (names []string, err error) {
	entries, err := os.ReadDir(root)
	for _, e := range entries {
		if e.IsDir() && strings.HasPrefix(e.Name(), prefix) {
			names = append(names, e.Name())
		}
	}
	return names, err
}

// convert builds the stores under another name and gives them theirs.
func (o Options) convert(ctx context.Context) (*Report, error) {
	dir := filepath.Join(o.Root, buildingPrefix+rand.Text())
	rep, err := Into(ctx, o, dir)
	if err == nil {
		err = o.told(dir, o.place(ctx, dir, rep))
	}
	switch {
	case err == nil:
		return rep, nil
	case errors.Is(err, ErrDifferent):
		// A name of its own keeps it for a person: what is under the first one is taken for
		// a killed run's, and removed.
		kept := filepath.Join(o.Root, failedPrefix+o.Now().UTC().Format(folderTime))
		if os.Rename(dir, kept) != nil {
			rep.Folder = dir
			return rep, fmt.Errorf("%w; what was made is in %s, which the next conversion removes", err, dir)
		}
		rep.Folder = kept
		return rep, fmt.Errorf("%w; what was made is in %s", err, kept)
	}
	// Half a conversion shows nothing, and its space is needed for the next. Stores that
	// have their name already are not under this one.
	_ = os.RemoveAll(dir)
	return rep, err
}

// place makes dir, which is whole, the stores. From the rename on they are in use.
func (o Options) place(ctx context.Context, dir string, rep *Report) error {
	rep.Folder = db.StoresDir(o.Root)
	rep.Aside = roundsAside(ctx, o.Root, dir, rep)
	for _, p := range o.stopped {
		if p.serves {
			rep.note("the older relevo serve was stopped: start it again, with this version")
			continue
		}
		rep.note("the older relevo daemon was stopped: if a service ran it, start that service again; otherwise the next command that needs a daemon starts one")
	}
	if err := writeReport(dir, rep); err != nil {
		return fmt.Errorf("write the report: %w", err)
	}
	if err := o.Step(StepAside); err != nil {
		return err
	}
	stores := rep.Folder
	// Something other than relevo may have made an empty folder there. One that holds
	// anything is refused by this and by the check before.
	if err := os.Remove(stores); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("make room for the stores: %w", err)
	}
	if err := os.Rename(dir, stores); err != nil {
		return fmt.Errorf("take the stores into use: %w", err)
	}
	// They are in use now, whatever else happens: another process may have opened them.
	if err := o.Step(StepRenamed); err != nil {
		return err
	}
	if err := flushFolder(o.Root); err != nil {
		// Not an error: the caller would take the data for not converted.
		o.Progress(fmt.Sprintf("converted, but a power cut in the next seconds could undo it: %v", err))
	}
	return o.Step(StepFlushed)
}

// writeReport keeps the report beside what it is about. Most conversions are started by a
// service or by a command whose own output is wanted, and nobody reads theirs.
func writeReport(dir string, rep *Report) error {
	f, err := os.OpenFile(filepath.Join(dir, reportFile), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if err := errors.Join(rep.Write(f), f.Sync(), f.Close()); err != nil {
		return err
	}
	return flushFolder(dir)
}

// ReportPath is where the report of root's conversion is.
func ReportPath(root string) string { return filepath.Join(db.StoresDir(root), reportFile) }
