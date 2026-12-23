package convert

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
)

// ErrNotNow reports old data that a person has to do something about before it can be
// converted. Nothing was changed or stopped, unless the error says so.
var ErrNotNow = errors.New("the older relevo's data was not converted, and it is as it was")

// ErrTypeConvert is an ErrNotNow that ends when a person types relevo convert, with an
// answer. The older relevo has no such command.
var ErrTypeConvert = errors.New("a person has to type relevo convert")

// notNow is an ErrNotNow whose text is one sentence that says what to do.
type notNow struct {
	text string
	// typed makes it an ErrTypeConvert.
	typed bool
}

func (e notNow) Error() string { return e.text }

func (e notNow) Is(target error) bool {
	return target == ErrNotNow || e.typed && target == ErrTypeConvert
}

func refuse(format string, args ...any) error { return notNow{text: fmt.Sprintf(format, args...)} }

// askFor refuses with a text that names relevo convert.
func askFor(format string, args ...any) error {
	return notNow{text: fmt.Sprintf(format, args...), typed: true}
}

// checked is what the look at the old data found.
type checked struct {
	processes []process
	serveRoot string
}

const (
	// A write of the old version in the middle of a look can make the look fail. It is
	// then repeated so often and after so long.
	checkTries = 5
	checkAgain = time.Second
)

// check looks whether the old data can be converted now. It changes and stops nothing.
// atWork says that the old version may still run.
func (o Options) check(ctx context.Context, atWork bool) (checked, error) {
	if err := o.checkPlace(); err != nil {
		return checked{}, err
	}
	for try := 1; ; try++ {
		found, moved, err := o.lookOnce(ctx, atWork)
		switch {
		case err == nil || !moved || errors.Is(err, ErrNotNow):
			return found, err
		case try == checkTries && errors.Is(err, errOldChanged):
			return checked{}, refuse("%s writes to its data all the time, so it cannot be looked at: %s, and then run this again", oldRelease, endThese(ctx, found.processes))
		case try == checkTries:
			return found, err
		}
		select {
		case <-time.After(checkAgain):
		case <-ctx.Done():
			return checked{}, ctx.Err()
		}
	}
}

// endThese says how to end processes that nothing here stops, because the look that decides
// about it failed.
func endThese(ctx context.Context, found []process) string {
	if len(found) == 0 {
		return "end every daemon, server and command of it"
	}
	var with []string
	for _, p := range found {
		with = append(with, fmt.Sprintf("%s with %s", p, howToEnd(ctx, p.pid)))
	}
	return "end " + strings.Join(with, " and ")
}

// lookOnce is one look. moved reports whether an old file changed meanwhile. What was found
// is then no state there ever was, even when nothing failed.
func (o Options) lookOnce(ctx context.Context, atWork bool) (found checked, moved bool, err error) {
	old, err := openOld(ctx, o.Root)
	if err != nil {
		// Only while somebody writes can another look find something else.
		return found, atWork && o.oldAtWork(), err
	}
	defer old.close()
	found, err = o.look(ctx, old, atWork)
	changed := old.unchanged()
	if err == nil {
		err = changed
	}
	return found, changed != nil, err
}

func (o Options) look(ctx context.Context, old *oldReader, atWork bool) (found checked, err error) {
	if atWork {
		if found.processes, err = o.oldProcesses(ctx, old); err != nil {
			return found, err
		}
	}
	if found.serveRoot, err = o.findServeRoot(ctx, old, found.processes); err != nil {
		return found, err
	}
	n, err := old.unsent(ctx)
	if err != nil {
		return found, err
	}
	if n > 0 && !o.LeaveUnsent {
		return found, askFor("%d changes were not exchanged with your other machines yet, and the new stores would not have them: let %s finish that, or run relevo convert --leave-unsent to go on without them", n, oldRelease)
	}
	busy := atWork && o.oldAtWork()
	names, err := o.running(ctx, old, busy)
	if err != nil {
		return found, err
	}
	if len(names) > 0 {
		return found, refuse("still running: %s; wait until it is over, and then run this again. Only %s can stop it before that", some(names), oldRelease)
	}
	return found, o.checkSpace(old, found.serveRoot)
}

const (
	// oldRelease is the version to go back to for what only the old one can do.
	oldRelease = "relevo v0.27.3"
	// maxNamed keeps a refusal to one sentence.
	maxNamed = 5
)

func some(names []string) string {
	if rest := len(names) - maxNamed; rest > 0 {
		return fmt.Sprintf("%s and %d more", strings.Join(names[:maxNamed], ", "), rest)
	}
	return strings.Join(names, ", ")
}

// checkPlace refuses when the stores' place is taken, or when the last conversion was
// found to be wrong and nobody asked for another: one that a service starts again and
// again would fill the disk.
func (o Options) checkPlace() error {
	stores := db.StoresDir(o.Root)
	entries, err := os.ReadDir(stores)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("look at %s: %w", stores, err)
	}
	if len(entries) > 0 {
		return refuse("%s holds something that is no relevo data: move it away, and then run this again", stores)
	}
	failed, err := foldersNamed(o.Root, failedPrefix)
	if err != nil {
		return err
	}
	if len(failed) > 0 && !o.Asked {
		return askFor("converting the data failed before, and what was made is in %s: look at it, and then run relevo convert to try again", filepath.Join(o.Root, failed[len(failed)-1]))
	}
	return nil
}

// findServeRoot is where the folders of the clients' bindings are. The server's own record
// says so, but it may be one of a machine these files were copied from, so it only counts
// while that server is at work on these very files. Reading the wrong place would leave
// their files behind without a word, so when in doubt a person is asked.
func (o Options) findServeRoot(ctx context.Context, old *oldReader, processes []process) (string, error) {
	if o.serveTold {
		return o.ServeRoot, nil
	}
	root, err := old.serverRoot(ctx)
	if err != nil {
		return "", err
	}
	if root != "" && filepath.Clean(root) != filepath.Clean(o.ServeRoot) {
		for _, p := range processes {
			if p.serves {
				return root, nil
			}
		}
		return "", askFor("the server of this machine last kept its clients' files in %s: run relevo convert --state %s, or name another state directory if these files moved", root, filepath.Dir(root))
	}
	served, err := old.servedBindings(ctx)
	if err != nil || len(served) == 0 {
		return o.ServeRoot, err
	}
	if _, err := os.Stat(filepath.Join(o.ServeRoot, "bindings")); !errors.Is(err, fs.ErrNotExist) {
		return o.ServeRoot, err
	}
	return "", askFor("this machine served %d bindings of clients and their files are not in %s: run relevo convert --state with the state directory of its server, or with %s if there are none any more", len(served), o.ServeRoot, o.Root)
}

// checkSpace refuses when the disk has less room than the stores can need: that of the old
// databases and of the rounds' files beside them, and a tenth.
func (o Options) checkSpace(old *oldReader, serveRoot string) error {
	var need int64
	for _, f := range old.files() {
		for _, info := range f.paths {
			if info != nil {
				need += info.Size()
			}
		}
	}
	loose, err := looseSize(o.Root, serveRoot)
	if err != nil {
		return fmt.Errorf("look at the files of rounds: %w", err)
	}
	need = (need + loose) / 10 * 11
	free, err := o.Free(o.Root)
	if err != nil {
		return fmt.Errorf("measure the free space of %s: %w", o.Root, err)
	}
	if need <= 0 || uint64(need) <= free { //nolint:gosec // it is above 0
		return nil
	}
	text := fmt.Sprintf("converting needs %s free where %s is, and there is %s: make room, and then run this again", megabytes(need), o.Root, megabytes(int64(min(free, 1<<62))))
	failed, err := foldersNamed(o.Root, failedPrefix)
	if err != nil {
		return err
	}
	for _, name := range failed {
		path := filepath.Join(o.Root, name)
		text += fmt.Sprintf("; %s, from a conversion that failed, has %s and can be deleted", path, megabytes(sizeUnder(path)))
	}
	return notNow{text: text}
}

func megabytes(n int64) string { return fmt.Sprintf("%d MB", (n+1<<20-1)>>20) }

// sizeUnder is for a hint, so what cannot be read counts nothing.
func sizeUnder(dir string) (total int64) {
	_ = filepath.WalkDir(dir, func(_ string, e fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if info, err := e.Info(); err == nil && info.Mode().IsRegular() {
			total += info.Size()
		}
		return nil
	})
	return total
}

// looseSize is that of all files of rounds in folders, of whatever binding they are.
func looseSize(root, serveRoot string) (total int64, err error) {
	add := func(parent string) error {
		entries, err := readFolder(parent)
		for _, e := range entries {
			if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
				continue
			}
			files, _, err := walkLoose(filepath.Join(parent, e.Name()))
			if err != nil {
				return err
			}
			for _, f := range files {
				total += f.size
			}
		}
		return err
	}
	if err := add(root); err != nil {
		return 0, err
	}
	held := filepath.Join(serveRoot, "bindings")
	clients, err := readFolder(held)
	if err != nil {
		return 0, err
	}
	for _, e := range clients {
		if !e.IsDir() {
			continue
		}
		if err := add(filepath.Join(held, e.Name())); err != nil {
			return 0, err
		}
	}
	return total, nil
}
