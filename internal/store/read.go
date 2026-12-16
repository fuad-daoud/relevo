package store

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
)

// ReadFile returns path's bytes from disk, or from the saved file its round_file
// row names when a seal pass already removed the working copy. A reserved
// round-file name is row-only: relevo never writes one to disk, so a file with
// that name is a plant or a stale copy and the bytes come from the row, live or
// archived, or the call is a miss. A runner-output name (a flat report or done
// marker, or a nested artifact) resolves its two homes out/ first, refuses
// anything that is not a regular file, and then falls back to the row. A miss
// returns os.ReadFile's own error, so errors.Is(err, fs.ErrNotExist) and
// os.IsNotExist keep working.
func (s *Store) ReadFile(path string) ([]byte, error) {
	if _, name, ok := s.bindingRelOf(path); ok && reservedRoundFile(name) {
		body, found, err := s.sealedRoundFile(path)
		if err != nil {
			return nil, err
		}
		if !found {
			return nil, &fs.PathError{Op: "open", Path: path, Err: fs.ErrNotExist}
		}
		return body, nil
	}

	if binding, name, ok := s.bindingRelOf(path); ok && runnerOutputName(name) {
		return s.readRunnerOutput(binding, name, path)
	}

	data, err := os.ReadFile(path)
	if err == nil {
		return data, nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}

	body, found, lerr := s.sealedRoundFile(path)
	if lerr != nil {
		return nil, lerr
	}
	if !found {
		return nil, err
	}
	return body, nil
}

// ErrUnreadableOutput marks a working copy that its runner left in a state no read
// can answer: not a regular file, or one that may not be opened. A saved file that
// cannot be read is never this, as the round did have that one.
var ErrUnreadableOutput = errors.New("unreadable runner output")

func workingCopyErr(err error) error {
	if errors.Is(err, errNotRegular) || errors.Is(err, fs.ErrPermission) {
		return fmt.Errorf("%w: %w", ErrUnreadableOutput, err)
	}
	return err
}

// readRunnerOutput reads a runner-output name from its two homes, out/ first,
// and then from the sealed row. A regular disk file wins over a row.
func (s *Store) readRunnerOutput(binding, name, path string) ([]byte, error) {
	data, ok, err := s.readOutRegularFile(binding, name)
	if err != nil {
		return nil, workingCopyErr(err)
	}
	if ok {
		return data, nil
	}

	data, ok, err = readRegularFile(s.runnerPath(binding, name, false))
	if err != nil {
		return nil, workingCopyErr(err)
	}
	if ok {
		return data, nil
	}

	body, found, lerr := s.sealedRoundFile(path)
	if lerr != nil {
		return nil, lerr
	}
	if !found {
		return nil, &fs.PathError{Op: "open", Path: path, Err: fs.ErrNotExist}
	}
	return body, nil
}

// readOutRegularFile reads name from the binding's out/ home through its root,
// so a nested NNN-<actor> directory or file swapped for a symlink out of out/
// is refused rather than followed. Only out/ is confined: readRegularFile reads
// the flat home raw. A missing out/ directory, and a missing name inside it, are
// both not-found: (nil, false, nil). Any other error is returned.
func (s *Store) readOutRegularFile(binding, name string) ([]byte, bool, error) {
	root, err := s.OutRoot(binding)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, err
	}
	defer func() { _ = root.Close() }()
	return rootReadRegularFile(root, filepath.FromSlash(name))
}

// openRegularFile opens path when it is a regular file, refusing a symlink or any
// other non-regular file. ok is false with a nil error when path is absent.
func openRegularFile(path string) (f *os.File, info fs.FileInfo, ok bool, err error) {
	fi, lerr := os.Lstat(path)
	if lerr != nil {
		if errors.Is(lerr, fs.ErrNotExist) {
			return nil, nil, false, nil
		}
		return nil, nil, false, lerr
	}
	if !fi.Mode().IsRegular() {
		return nil, nil, false, fmt.Errorf("round file %s is %w", path, errNotRegular)
	}
	f, oerr := os.OpenFile(path, os.O_RDONLY|noFollow, 0)
	if oerr != nil {
		return nil, nil, false, oerr
	}
	info, serr := f.Stat()
	if serr != nil {
		_ = f.Close()
		return nil, nil, false, serr
	}
	return f, info, true, nil
}

// readRegularFile reads path the way openRegularFile opens it.
func readRegularFile(path string) (data []byte, ok bool, err error) {
	f, _, ok, err := openRegularFile(path)
	if err != nil || !ok {
		return nil, false, err
	}
	defer func() { _ = f.Close() }()
	body, rerr := io.ReadAll(f)
	if rerr != nil {
		return nil, false, rerr
	}
	return body, true, nil
}

// StatFile is ReadFile for os.Stat callers: the file's size and mtime when it
// is on disk, and the sealed row's when it was sealed. A reserved round-file
// name is row-only, so its size and mtime come from the row and never from a
// file: a plant cannot set them. A runner-output name resolves its two homes
// out/ first with a strict Lstat, so a symlink or other non-regular file is
// refused. A miss returns os.Stat's own error alongside ok == false.
func (s *Store) StatFile(path string) (size int64, mtime time.Time, ok bool, err error) {
	if _, name, resolved := s.bindingRelOf(path); resolved && reservedRoundFile(name) {
		_, row, found, ferr := s.sealedRow(path)
		if ferr != nil {
			return 0, time.Time{}, false, ferr
		}
		if !found {
			return 0, time.Time{}, false, &fs.PathError{Op: "stat", Path: path, Err: fs.ErrNotExist}
		}
		return row.Bytes, row.MTime, true, nil
	}

	if binding, name, resolved := s.bindingRelOf(path); resolved && runnerOutputName(name) {
		return s.statRunnerOutput(binding, name, path)
	}

	info, err := os.Stat(path)
	if err == nil {
		return info.Size(), info.ModTime(), true, nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return 0, time.Time{}, false, err
	}
	missErr := err

	_, row, found, lerr := s.sealedRow(path)
	if lerr != nil {
		return 0, time.Time{}, false, lerr
	}
	if !found {
		return 0, time.Time{}, false, missErr
	}
	return row.Bytes, row.MTime, true, nil
}

// statRunnerOutput stats a runner-output name's two homes, out/ first,
// refusing a non-regular file, then falls back to the sealed row.
func (s *Store) statRunnerOutput(binding, name, path string) (int64, time.Time, bool, error) {
	if fi, ok, err := s.statOutRegularFile(binding, name); err != nil {
		return 0, time.Time{}, false, err
	} else if ok {
		return fi.Size(), fi.ModTime(), true, nil
	}

	p := s.runnerPath(binding, name, false)
	if fi, lerr := os.Lstat(p); lerr == nil {
		if !fi.Mode().IsRegular() {
			return 0, time.Time{}, false, fmt.Errorf("runner output %s is not a regular file", p)
		}
		return fi.Size(), fi.ModTime(), true, nil
	} else if !errors.Is(lerr, fs.ErrNotExist) {
		return 0, time.Time{}, false, lerr
	}

	_, row, found, lerr := s.sealedRow(path)
	if lerr != nil {
		return 0, time.Time{}, false, lerr
	}
	if !found {
		return 0, time.Time{}, false, &fs.PathError{Op: "stat", Path: path, Err: fs.ErrNotExist}
	}
	return row.Bytes, row.MTime, true, nil
}

// statOutRegularFile stats name in the binding's out/ home through its root,
// so a nested symlink that escapes out/ is refused. Only out/ is confined: the
// flat home is checked raw. A missing out/ directory and a missing name are both
// not-found; a refusal of an escaping symlink is an error.
func (s *Store) statOutRegularFile(binding, name string) (fs.FileInfo, bool, error) {
	root, err := s.OutRoot(binding)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, err
	}
	defer func() { _ = root.Close() }()
	return rootStatRegularFile(root, filepath.FromSlash(name))
}

// sealedRoundFile answers path from the file its row names. found is false when no
// row holds the name, so the caller keeps its own not-exist error.
func (s *Store) sealedRoundFile(path string) (body []byte, found bool, err error) {
	d, row, found, err := s.sealedRow(path)
	if err != nil || !found {
		return nil, false, err
	}
	body, err = savedContents(d, row)
	return body, err == nil, err
}

// sealedRow is the row that holds path: the name's live record, or its most
// recently archived one, where archive() put its round files.
func (s *Store) sealedRow(path string) (d *db.DB, row db.RoundFile, found bool, err error) {
	d, recordID, name, ok, err := s.sealedLookup(path)
	if err != nil || !ok {
		return nil, db.RoundFile{}, false, err
	}
	row, found, err = d.RoundFileGet(recordID, name)
	return d, row, found, err
}

// sealedLookup resolves path as a round file of the binding it names under
// s.root and returns the record id whose round_file rows hold it: the name's
// live record, this machine's copy of one another machine writes, or its most
// recently archived one, where archive() put its round files. A flat path
// resolves to its base name; a path inside a top-level NNN-<actor>/ directory
// resolves to its nested "NNN-<actor>/<rel>" name.
//
// found is false when the path is not such a path, when the name has no such
// record, and when the root has no database at all, so a miss costs no error
// and leaves the caller's own ErrNotExist in place.
func (s *Store) sealedLookup(path string) (d *db.DB, recordID, name string, found bool, err error) {
	binding, name, ok := s.bindingRelOf(path)
	if !ok {
		return nil, "", "", false, nil
	}

	d, err = s.dbForRead()
	if err != nil || d == nil {
		return nil, "", "", false, err
	}
	rec, ok, err := d.RecordGet(s.owner, binding)
	if err != nil {
		return nil, "", "", false, err
	}
	if !ok {
		// Before an archived record of the same name, the order load reads in.
		foreign, ferr := s.writtenElsewhere(d, binding)
		if ferr != nil {
			return nil, "", "", false, ferr
		}
		if foreign != nil {
			return d, foreign.RecordID, name, true, nil
		}
		rec, ok, err = d.RecordGetArchivedByName(s.owner, binding)
		if err != nil || !ok {
			return nil, "", "", false, err
		}
	}
	return d, rec.ID, name, true, nil
}
