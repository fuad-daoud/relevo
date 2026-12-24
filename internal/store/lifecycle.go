package store

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
)

func (s *Store) Save(b Binding) error {
	return s.WithLock(func(tx *Tx) error { return tx.Save(b) })
}

func (s *Store) Load(name string) (Binding, error) {
	var b Binding
	err := s.read(name, func(tx *Tx) error {
		var err error
		b, err = tx.Load(name)
		return err
	})
	return b, err
}

func (s *Store) List() ([]Binding, error) {
	var bindings []Binding
	err := s.readAll(func(tx *Tx) error {
		var err error
		bindings, err = tx.List()
		return err
	})
	return bindings, err
}

func (s *Store) Archive(name string) (string, error) {
	var dest string

	err := s.WithLock(func(tx *Tx) error {
		var err error
		dest, err = tx.Archive(name)

		return err
	})
	if err != nil {
		return "", err
	}

	return dest, nil
}

func (s *Store) Delete(name string) error {
	return s.WithLock(func(tx *Tx) error { return tx.Delete(name) })
}

// FindByCWD returns the binding driving cwd, if any.
//
// A remote binding is never returned: its CWD is the repo the branch is cut
// from and results are fetched into, not a working tree it drives.
//
// A writer is preferred: a reader may share a writer's tree, and a verb run
// there means the writer's binding. With no writer, exactly one reader
// resolves to that reader; several readers are ambiguous, because there is no
// binding to prefer, and the caller must name one.
func (s *Store) FindByCWD(cwd string) (Binding, bool, error) {
	var writers, readers []Binding
	err := s.readAll(func(tx *Tx) error {
		bindings, err := tx.List()
		if err != nil {
			return err
		}
		for _, binding := range bindings {
			if binding.Builder.Remote() {
				continue
			}
			// A done binding no longer drives its tree: resolving `relevo
			// send` onto one would hand a plan to a finished session.
			if binding.CWD != cwd || binding.State == StateDone {
				continue
			}
			if isWriter(binding) {
				writers = append(writers, binding)
			} else {
				readers = append(readers, binding)
			}
		}
		return nil
	})
	if err != nil {
		return Binding{}, false, err
	}
	if len(writers) > 0 {
		return writers[0], true, nil
	}
	switch len(readers) {
	case 0:
		return Binding{}, false, nil
	case 1:
		return readers[0], true, nil
	default:
		return Binding{}, false, fmt.Errorf("several readers are bound to %s: pass --name: %w", cwd, ErrAmbiguousCWD)
	}
}

// read runs fn on a Tx. The database gives a reader a consistent snapshot, so
// no flock is needed.
//
// The name is refused here, before fn runs, because this is the one boundary
// every name-taking read shares and the name becomes a path in the sibling
// helpers; a name that cannot be a binding must not read as a missing one.
func (s *Store) read(name string, fn func(tx *Tx) error) error {
	if err := s.ownName(name); err != nil {
		return err
	}
	return fn(&Tx{s: s})
}

// readAll is read's whole-root twin, for List and FindByCWD.
func (s *Store) readAll(fn func(tx *Tx) error) error {
	return fn(&Tx{s: s})
}

// Save writes a binding, its live fields included, and leaves its row alone when that
// says the same already. A caller that acts on whether it did uses SaveWithOverlay.
func (t *Tx) Save(b Binding) error {
	_, _, err := t.saveBinding(b, nil, nil)
	return err
}

// SaveWithOverlay is Save that also reports whether the row changed, so a caller that
// saves on every tick can skip its emit and its count when only live fields moved.
func (t *Tx) SaveWithOverlay(b Binding) (bool, error) {
	_, changed, err := t.saveBinding(b, nil, nil)
	return changed, err
}

// SaveWithLog saves a binding and appends entries to its log in one database
// transaction: either all of it is written or none is. entries may be empty,
// in which case it is exactly Save. Each entry gets the next seq after the
// log's current maximum, in argument order.
func (t *Tx) SaveWithLog(b Binding, entries ...LogEntry) error {
	_, _, err := t.saveBinding(b, entries, nil)
	return err
}

// SaveClose is SaveWithLog for the end of a round. bodies, by path, is what is saved of
// the round's files that their working copies do not say yet: the caller changes those
// once the close is safe. It returns b as it was saved, for a caller that saves it again
// with what follows the close: the time of an older save would be a change of its row.
func (t *Tx) SaveClose(b Binding, bodies map[string][]byte, entries ...LogEntry) (Binding, error) {
	saved, _, err := t.saveBinding(b, entries, bodies)
	return saved, err
}

func (t *Tx) Load(name string) (Binding, error) {
	return t.s.load(name)
}

func (t *Tx) List() ([]Binding, error) {
	return t.s.list()
}

func (t *Tx) Delete(name string) error {
	return t.remove(name)
}

func (t *Tx) Archive(name string) (string, error) {
	return t.archive(name)
}

// ensureBindingDir refuses a binding directory reached through anything but a
// real directory: the state root is runner-writable, so a symlink planted at
// <root>/<name> -- even one pointing at a real directory -- must not be
// followed. MkdirAll takes no flags, so the Lstat is the whole refusal here; it
// is why the check and the creation cannot be one call. An absent directory is
// created, which is how <root> and <root>/<name> come into being.
func (s *Store) ensureBindingDir(name string) error {
	dir := s.Dir(name)
	if fi, err := os.Lstat(dir); err == nil {
		if !fi.IsDir() {
			return fmt.Errorf("binding dir %s is not a directory", dir)
		}
		return nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return os.MkdirAll(dir, bindingDirMode)
}

func (s *Store) load(name string) (Binding, error) {
	if s.onLoad != nil {
		s.onLoad(name)
	}
	if err := s.ownName(name); err != nil {
		return Binding{}, err
	}
	d, err := s.dbForRead()
	if err != nil {
		return Binding{}, err
	}
	if d == nil {
		return Binding{}, fmt.Errorf("%s: %w", name, ErrNotFound)
	}
	st, err := s.live(d, name)
	if err != nil {
		return Binding{}, err
	}
	if st == nil {
		return Binding{}, fmt.Errorf("%s: %w", name, ErrNotFound)
	}
	return st.b, nil
}

// archive takes a binding off the live list with its work kept, and removes its
// directory, so the name is free for a fresh bind while its log, rounds and files stay.
// Every round is sealed first, ignoring Sealable: the caller has stopped the
// builder.
func (t *Tx) archive(name string) (string, error) {
	if err := t.s.ownName(name); err != nil {
		return "", err
	}
	// load is the ErrNotFound check.
	if _, err := t.s.load(name); err != nil {
		return "", err
	}
	return "", t.takeOff(name, true)
}

// remove takes a binding off the live list, and removes its directory. Its log, rounds
// and files stay in the history: another machine may know of them already.
func (t *Tx) remove(name string) error {
	if err := t.s.ownName(name); err != nil {
		return err
	}
	return t.takeOff(name, false)
}

func (t *Tx) takeOff(name string, archived bool) error {
	s := t.s
	d, err := s.dbForWrite()
	if err != nil {
		return err
	}
	if _, err := t.SealAll(name); err != nil {
		return err
	}
	cur, err := s.live(d, name)
	if err != nil {
		return err
	}
	if cur != nil {
		if err := s.takeOffRow(d, cur, archived); err != nil {
			return err
		}
	}
	return s.dropDir(name)
}

// removedPrefix starts the name of a directory whose binding is gone. No binding can have
// such a name.
const removedPrefix = ".removed-"

// dropDir removes a binding's directory in two steps. The first takes it off the name at
// once, so a process that dies among its files leaves none for the next binding of the
// name. What one left that way, or could not delete, goes with the next directory.
func (s *Store) dropDir(name string) error {
	aside := filepath.Join(s.root, removedPrefix+db.NewID())
	if err := os.Rename(s.Dir(name), aside); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove the directory of binding %q: %w", name, err)
	}
	// The binding is gone and its name is free by now, so files that stay are no failure.
	if err := s.sweepRemoved(); err != nil {
		slog.Warn("files of a removed binding stay on disk", "err", err)
	}
	return nil
}

func (s *Store) sweepRemoved() error {
	entries, err := os.ReadDir(s.root)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), removedPrefix) {
			err = errors.Join(err, os.RemoveAll(filepath.Join(s.root, e.Name())))
		}
	}
	return err
}

func (s *Store) takeOffRow(d *db.DB, cur *stored, archived bool) error {
	w := db.BindingWrite{Binding: db.Binding{ID: cur.row.ID}}
	if archived {
		cur.b.Archived = true
		w.Session = sessionOf(cur.b)
		var err error
		if w.Binding, err = s.rowOf(cur.row.ID, cur.b, cur.version); err != nil {
			return err
		}
	}
	if err := d.Tx(func(tx *db.Tx) error {
		if err := tx.BindingSave(w); err != nil {
			return err
		}
		return tx.BindingRemove(cur.row.ID, time.Now().UTC())
	}); err != nil {
		return fmt.Errorf("remove binding %q: %w", cur.row.Name, err)
	}
	// The binding is gone by now, and its id never comes again, so nothing reads its live
	// document or its runners any more: the caller has stopped those, which RunnersRunning
	// names. A start that is not settled stays to be looked for.
	_ = d.LiveDelete(cur.row.ID)
	_ = d.RunnersDeleteSettled(cur.row.ID)
	return nil
}
