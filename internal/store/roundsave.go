package store

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/filestore"
)

// A round file's contents go to the files folder and its name to a round_file row.
// The contents are always first and on the disk before the row is committed, so a
// process that dies in between leaves a file nobody names, and never a name without
// its file.

// files is the files folder, held: until the state lock is let go of, no unused
// file is removed from it. Every row this Tx writes is committed by then, so the
// hold covers each file from its first byte to the commit that names it. It is taken
// before a database transaction and never inside one, like the state lock itself.
func (t *Tx) files() (*filestore.Store, error) {
	if t.saving != nil {
		return t.saving, nil
	}
	d, err := t.s.dbForWrite()
	if err != nil {
		return nil, err
	}
	files, err := filestore.Open(db.FilesDir(d.Dir()))
	if err != nil {
		return nil, db.NotWritable(err)
	}
	release, err := files.Hold()
	if err != nil {
		return nil, db.NotWritable(err)
	}
	t.saving, t.release = files, release
	return files, nil
}

// letGo ends the hold, if there is one.
func (t *Tx) letGo() {
	if t.release != nil {
		t.release()
	}
}

// putDisk saves the contents of files, found in name's directory, and returns the
// rows that name them, in the same order. A plant is left out, and so is a file that
// went away since it was listed: a runner may still remove its own.
//
// A file that cannot be opened, such as one its runner made unreadable, is left out
// with a warning where its working copy stays, so that it does not keep the others of
// its round unsaved. With all it fails the save instead, for a caller that then
// removes the directory.
//
// A row's mtime is the file's from before it was read. A write that comes after that
// moves it, so the file reads as changed the next time somebody compares.
func (t *Tx) putDisk(name string, files []diskRoundFile, all bool) ([]db.RoundFile, error) {
	if len(files) == 0 {
		return nil, nil
	}
	store, err := t.files()
	if err != nil {
		return nil, err
	}
	root, err := t.s.outRootIfAny(name)
	if err != nil {
		return nil, err
	}
	if root != nil {
		defer func() { _ = root.Close() }()
	}

	rows := make([]db.RoundFile, 0, len(files))
	saved, err := store.PutAll(func() (io.Reader, bool, error) {
		for len(files) > 0 {
			f := files[0]
			files = files[1:]
			r, info, err := t.s.openDisk(root, name, f.path)
			switch {
			case errors.Is(err, errNotRegular):
				slog.Warn("save: skipping non-regular round file", "binding", name, "file", f.name)
			case errors.Is(err, fs.ErrNotExist):
			case err != nil && !all:
				slog.Warn("save: a round file cannot be opened", "binding", name, "file", f.name, "err", err)
			case err != nil:
				return nil, false, fmt.Errorf("read %s: %w", f.name, err)
			default:
				rows = append(rows, db.RoundFile{Name: f.name, Round: f.round, MTime: info.ModTime()})
				return r, true, nil
			}
		}
		return nil, false, nil
	})
	if err != nil {
		return nil, err
	}
	for i := range saved {
		rows[i].Hash, rows[i].Bytes = saved[i].Hash, saved[i].Size
	}
	return rows, nil
}

// index writes the rows of files that are saved already, in one transaction.
func index(d *db.DB, recordID string, rows []db.RoundFile) error {
	return d.Tx(func(dtx *db.Tx) error { return indexIn(dtx, recordID, rows) })
}

func indexIn(dtx *db.Tx, recordID string, rows []db.RoundFile) error {
	for _, f := range rows {
		if _, err := dtx.RoundFilePut(recordID, f); err != nil {
			return err
		}
	}
	return nil
}

// savedContents returns what a row names. A file that is missing or damaged is an
// error and never reads as fs.ErrNotExist, which means that there was no such file.
func savedContents(d *db.DB, f db.RoundFile) ([]byte, error) {
	r, err := filestore.At(db.FilesDir(d.Dir())).Open(f.Hash)
	if err != nil {
		return nil, fmt.Errorf("round file %s: %w", f.Name, err)
	}
	defer func() { _ = r.Close() }()
	body, err := io.ReadAll(r)
	if err != nil {
		return nil, fmt.Errorf("round file %s: %w", f.Name, err)
	}
	return body, nil
}

// outRootIfAny is OutRoot, or nil where the binding has no out/ directory.
func (s *Store) outRootIfAny(name string) (*os.Root, error) {
	root, err := s.OutRoot(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return root, err
}

// opens reports whether a round file found by the walk can be opened.
func (s *Store) opens(binding, path string) bool {
	root, err := s.outRootIfAny(binding)
	if err != nil {
		return false
	}
	if root != nil {
		defer func() { _ = root.Close() }()
	}
	f, _, err := s.openDisk(root, binding, path)
	if err != nil {
		return false
	}
	_ = f.Close() // nothing was read from it
	return true
}

// openDisk opens a round file found by the walk: through the out/ root when it lies
// under out/, raw in the binding directory, as only out/ is confined. A plant -- a
// symlink swapped in after the walk, a fifo -- is errNotRegular, so a link is neither
// saved nor removed, and an absent file is fs.ErrNotExist.
func (s *Store) openDisk(root *os.Root, binding, path string) (*os.File, fs.FileInfo, error) {
	var (
		f    *os.File
		info fs.FileInfo
		ok   bool
		err  error
	)
	if rel, under := s.outRelOf(binding, path); !under {
		f, info, ok, err = openRegularFile(path)
	} else if root != nil {
		f, info, ok, err = rootRegularFile(root, rel)
	}
	if err == nil && !ok {
		err = &fs.PathError{Op: "open", Path: path, Err: fs.ErrNotExist}
	}
	return f, info, err
}
