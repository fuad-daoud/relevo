// Package convert turns the two databases v0.27.3 kept into the stores relevo
// keeps now. It reads the old files with its own SQL and its own copy of their
// schema, so a change to the stores does not change how the old ones are read.
package convert

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/fuad-daoud/relevo/internal/installation"

	_ "modernc.org/sqlite" // the driver the old files are opened with
)

const (
	oldSharedFile = "relevo.db"
	oldLocalFile  = "relevo-local.db"
	// oldVersion is the schema_version v0.27.3 leaves both files at.
	oldVersion = 33
	// localLayerKey marks that this machine's own settings were taken out of
	// the shared ones. Without it, config_doc still mixes the two.
	localLayerKey = "sync.config_local.v1"
)

var (
	errOldVersion = errors.New("install v0.27.3, run any relevo command once, then upgrade")
	errNewVersion = errors.New("a newer relevo wrote this database")
	errOldChanged = errors.New("the old database changed while it was read")
)

// oldFile is one of the two old databases. path is the name v0.27.3 opens it
// by, which may be a symbolic link. paths are the files it consists of, with
// what each was when it was opened.
type oldFile struct {
	path  string
	pool  *sql.DB
	paths map[string]fs.FileInfo
}

// oldReader reads both old databases as one. What the files hold, their size,
// their mode and their time of writing stay as they are, and no -wal or -shm
// appears beside them. While it is open, root has a shadow folder, whose second
// names for the files change their link count.
//
// It takes no lock the old version knows. The caller keeps that version away,
// and asks unchanged after the last read whether it did.
type oldReader struct {
	root string
	// self is this installation's id. A row that names no installation was
	// written here, before rows named one.
	self   string
	shadow *shadow
	shared *oldFile
	// local is nil on a machine whose files were never split.
	local *oldFile
}

func openOld(ctx context.Context, root string) (*oldReader, error) {
	if _, err := os.Stat(filepath.Join(root, oldSharedFile)); err != nil {
		return nil, fmt.Errorf("open the old database: %w", err)
	}
	inst, ok, err := installation.Read(root)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("%s has no %s: %w", root, installation.FileName, errOldVersion)
	}
	s, err := newShadow(ctx, root)
	if err != nil {
		return nil, err
	}
	r := &oldReader{root: root, self: inst.ID, shadow: s}
	if err := r.open(ctx, root); err != nil {
		r.close()
		return nil, err
	}
	return r, nil
}

func (r *oldReader) open(ctx context.Context, root string) error {
	var err error
	if r.shared, err = r.openFile(ctx, root, oldSharedFile); err != nil {
		return err
	}
	local, err := statIfThere(filepath.Join(root, oldLocalFile))
	if err != nil {
		return fmt.Errorf("open the old database: %w", err)
	}
	if local != nil {
		if r.local, err = r.openFile(ctx, root, oldLocalFile); err != nil {
			return err
		}
	}
	return r.checkSettings(ctx)
}

func (r *oldReader) openFile(ctx context.Context, root, name string) (*oldFile, error) {
	path := filepath.Join(root, name)
	paths, err := statOld(path)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	f := &oldFile{path: path, paths: paths}
	second, err := r.shadow.link(path, name)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	if f.pool, err = sql.Open("sqlite", shadowDSN(second)); err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	if err := checkOldVersion(ctx, f.pool); err != nil {
		_ = f.pool.Close()
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	if err := checkShape(ctx, f.pool); err != nil {
		_ = f.pool.Close()
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	return f, nil
}

// checkOldVersion runs before the shape is looked at, so a file that is only
// old gets the advice that helps and not a list of missing columns.
func checkOldVersion(ctx context.Context, pool *sql.DB) error {
	var has bool
	if err := pool.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM sqlite_schema WHERE type = 'table' AND name = 'schema_version')`).Scan(&has); err != nil {
		return fmt.Errorf("read the schema version: %w", err)
	}
	var version sql.Null[int64]
	if has {
		if err := pool.QueryRowContext(ctx, `SELECT MAX(version) FROM schema_version`).Scan(&version); err != nil {
			return fmt.Errorf("read the schema version: %w", err)
		}
	}
	switch {
	case version.V < oldVersion:
		return fmt.Errorf("schema %d is older than %d: %w", version.V, oldVersion, errOldVersion)
	case version.V > oldVersion:
		return fmt.Errorf("schema %d is newer than %d: %w", version.V, oldVersion, errNewVersion)
	}
	return nil
}

// checkSettings refuses settings v0.27.3 has not split yet.
func (r *oldReader) checkSettings(ctx context.Context) error {
	var settings, marked bool
	for _, f := range r.files() {
		var has, marker bool
		if err := f.pool.QueryRowContext(ctx,
			`SELECT EXISTS (SELECT 1 FROM config_doc), EXISTS (SELECT 1 FROM kv WHERE key = ?)`, localLayerKey).Scan(&has, &marker); err != nil {
			return fmt.Errorf("read the settings of %s: %w", f.path, err)
		}
		settings, marked = settings || has, marked || marker
	}
	if settings && !marked {
		return fmt.Errorf("the settings were never split: %w", errOldVersion)
	}
	return nil
}

func (r *oldReader) files() []*oldFile {
	if r.local == nil {
		return []*oldFile{r.shared}
	}
	return []*oldFile{r.shared, r.local}
}

// unchanged fails when an old file was written, replaced, made or removed
// since it was opened. What was read is then a mix of two states.
func (r *oldReader) unchanged() error {
	for _, f := range r.files() {
		now, err := statOld(f.path)
		if err != nil {
			return fmt.Errorf("%s: %w: %w", f.path, errOldChanged, err)
		}
		for path, was := range f.paths {
			is := now[path]
			if (was == nil) != (is == nil) ||
				was != nil && (!os.SameFile(was, is) || was.Size() != is.Size() || !was.ModTime().Equal(is.ModTime())) {
				return fmt.Errorf("%s: %w", path, errOldChanged)
			}
		}
	}
	if r.local == nil {
		if local, err := statIfThere(filepath.Join(r.root, oldLocalFile)); local != nil || err != nil {
			return fmt.Errorf("%s appeared: %w", oldLocalFile, errOldChanged)
		}
	}
	return nil
}

// statOld describes the database at path and its -wal, nil when that is absent.
//
// v0.27.3 kept the -wal beside the name it was given, and SQLite keeps it beside
// the file a link leads to. Rows in one only SQLite would find were never seen
// by the old version, so it is refused: they may be lost rows or stale ones.
func statOld(path string) (map[string]fs.FileInfo, error) {
	main, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	wal, err := statIfThere(path + "-wal")
	if err != nil {
		return nil, err
	}
	target, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil, err
	}
	other, err := statIfThere(target + "-wal")
	if err != nil {
		return nil, err
	}
	if other != nil && other.Size() > 0 && !os.SameFile(wal, other) {
		return nil, fmt.Errorf("%s-wal holds writes that are not in %s-wal: %w", target, path, errOldShape)
	}
	return map[string]fs.FileInfo{path: main, path + "-wal": wal}, nil
}

// statIfThere returns nil for a name that is not there. A link that leads
// nowhere is an error: what it led to may hold rows.
func statIfThere(path string) (fs.FileInfo, error) {
	if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return os.Stat(path)
}

// close ignores errors: nothing was written that a failed close could lose.
func (r *oldReader) close() {
	for _, f := range []*oldFile{r.shared, r.local} {
		if f != nil {
			_ = f.pool.Close()
		}
	}
	r.shadow.remove()
}
