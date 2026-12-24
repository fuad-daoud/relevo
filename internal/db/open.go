package db

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

//go:embed schema/shared.sql
var sharedSchema string

//go:embed schema/private.sql
var privateSchema string

// Format is the number this binary writes into a new file's user_version.
const Format = 1

// The names under a state root. Both databases and the files one of them names
// live in one folder, so that a finished set of stores can be renamed into place in
// one step. The leading dot is deliberate: a binding's directory lies beside this
// folder and is removed with the binding, and no binding can take a name that starts
// with a dot.
const (
	storesFolder = ".stores"
	sharedFile   = "shared.db"
	privateFile  = "private.db"
	filesFolder  = "files"
	// oldFile is the database relevo 0.27 and older kept beside where the folder
	// is now.
	oldFile = "relevo.db"
)

// StoresDir is the folder under a state root that holds its databases.
func StoresDir(root string) string { return filepath.Join(root, storesFolder) }

// SharedPath and PrivatePath name the two files in a stores folder.
func SharedPath(dir string) string { return filepath.Join(dir, sharedFile) }

func PrivatePath(dir string) string { return filepath.Join(dir, privateFile) }

// FilesDir is the folder in a stores folder that holds what round_file rows name.
// Nothing here makes it: it begins with the first file saved.
func FilesDir(dir string) string { return filepath.Join(dir, filesFolder) }

// Options tunes Open. The zero value opens for reading and writing with the
// package's own waits, for no machine in particular.
type Options struct {
	// Machine is the installation id stamped on every row this handle writes and
	// asked for in every scoped read; Label is the name a reader shows for it.
	Machine string
	Label   string
	// ReadOnly opens both files without ever creating or changing one.
	ReadOnly bool
	// Busy bounds how long a write waits for its turn, so that a caller that must
	// fail fast does not wait out the defaults.
	Busy time.Duration
	// Closed runs once the handle is closed.
	Closed func()
}

// CheckConverted returns ErrConvertFirst when dir does not exist and the
// database of an older relevo lies beside where it belongs. A caller that makes
// anything under the state root before it opens the stores asks here first, so a
// refused start leaves the root as it found it. It opens neither file.
func CheckConverted(dir string) error {
	old := filepath.Join(filepath.Dir(dir), oldFile)
	_, err := os.Lstat(old)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("db: look for an older database: %w", err)
	}
	made := dir
	if filepath.Base(dir) == storesFolder {
		// The folder alone proves nothing: something other than Open may have made
		// it, and a fresh database in it would hide the old one.
		made = SharedPath(dir)
	}
	switch _, err := os.Lstat(made); {
	case err == nil:
		return nil
	case errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf("db: open %s: %s: %w", dir, old, ErrConvertFirst)
	default:
		return fmt.Errorf("db: open %s: %w", dir, err)
	}
}

// Open opens the two databases in dir, making the folder and the files when they
// are absent. The handle is the shared database; Private is the other one. Any
// number of processes may open a fresh folder at once: one of them makes each
// file, and one that died in between is finished by the next.
//
// It refuses a root that still holds an older relevo's database, and a file
// whose format is newer than this binary's, without changing either.
func Open(dir string, o Options) (*DB, error) {
	if err := CheckConverted(dir); err != nil {
		return nil, err
	}
	if !o.ReadOnly {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("db: open %s: create: %w: %w", dir, ErrOpen, NotWritable(err))
		}
	}
	shared, err := openFile(SharedPath(dir), sharedSchema, o)
	if err != nil {
		return nil, err
	}
	private, err := openFile(PrivatePath(dir), privateSchema, o)
	if err != nil {
		_ = shared.Close() // the failed open is the error to report
		return nil, err
	}
	shared.private = private
	if o.Machine != "" && !o.ReadOnly {
		if shared.signer, err = newSigner(private); err != nil {
			_ = shared.Close() // the failed open is the error to report
			return nil, err
		}
	}
	shared.closed = o.Closed
	return shared, nil
}

// OpenRaw opens path with the engine's pool and its per-connection
// settings, without a schema and without counting as an open
// handle. It is the seam tests and tooling use to drive the
// driver directly.
func OpenRaw(path string) (*sql.DB, error) {
	return openPool(path, time.Duration(busyTimeoutMS)*time.Millisecond, false)
}

func openFile(path, schema string, o Options) (_ *DB, err error) {
	busy, retry := time.Duration(busyTimeoutMS)*time.Millisecond, beginRetryFor
	if o.Busy > 0 {
		busy, retry = o.Busy, o.Busy
	}
	d := &DB{path: path, machine: o.Machine, beginRetry: retry, added: &bell{}}
	if o.ReadOnly {
		// SQLite reports a missing file in words that do not say it is missing.
		if _, err := os.Stat(path); err != nil {
			return nil, fmt.Errorf("db: open readonly %s: %w", path, err)
		}
	} else {
		d.lockPath = writeLockPath(path)
		if err := prepareFile(path, d.lockPath); err != nil {
			return nil, fmt.Errorf("db: open %s: create: %w: %w", path, ErrOpen, NotWritable(err))
		}
	}

	if d.sqlDB, err = openPool(path, busy, o.ReadOnly); err != nil {
		return nil, fmt.Errorf("db: open %s: %w: %w", path, ErrOpen, err)
	}
	defer func() {
		if err != nil {
			_ = d.sqlDB.Close() // the failed open is the error to report
		}
	}()

	if o.ReadOnly {
		err = d.readFormat()
	} else {
		err = d.settle(schema, o)
	}
	if err != nil {
		return nil, err
	}
	d.tracked = trackHandle(path)
	return d, nil
}

// prepareFile makes the file ourselves, so it -- and the -wal and -shm siblings
// the engine derives from its mode -- is owner-only from the instant it exists,
// not only after the chmods that follow.
func prepareFile(path, lockPath string) error {
	if err := ensurePrivateFile(path); err != nil {
		return err
	}
	return checkWritable(lockPath)
}

// settle brings a file this process may write to a usable state: in WAL mode,
// owner-only, and carrying the schema.
func (d *DB) settle(schema string, o Options) error {
	if err := d.firstPing(); err != nil {
		return fmt.Errorf("db: open %s: ping: %w: %w", d.path, ErrOpen, NotWritable(err))
	}
	// Secrets live here, so a failure to make a file owner-only fails the open: a
	// world-readable secrets store is not a warning.
	if err := chmodPrivate(d.path); err != nil {
		return fmt.Errorf("db: open %s: chmod: %w: %w", d.path, ErrOpen, NotWritable(err))
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		if err := chmodIfExists(d.path + suffix); err != nil {
			return fmt.Errorf("db: open %s: chmod %s: %w: %w", d.path, suffix, ErrOpen, NotWritable(err))
		}
	}
	have, err := formatOf(context.Background(), d.sqlDB)
	if err != nil {
		return fmt.Errorf("db: open %s: format: %w: %w", d.path, ErrOpen, err)
	}
	// A finished file needs no write: BEGIN IMMEDIATE here would make every open
	// wait for whoever is writing.
	if have == 0 {
		if err := d.create(schema, o); err != nil {
			return fmt.Errorf("db: open %s: create: %w: %w", d.path, ErrOpen, NotWritable(err))
		}
		return nil
	}
	return d.checkFormat(have)
}

// readFormat checks a file opened for reading only. One without a format is a
// file another process is making right now, so it reads as absent.
func (d *DB) readFormat() error {
	if err := ping(d.sqlDB); err != nil {
		return fmt.Errorf("db: open readonly %s: ping: %w: %w", d.path, ErrOpen, NotWritable(err))
	}
	have, err := formatOf(context.Background(), d.sqlDB)
	if err != nil {
		return fmt.Errorf("db: open readonly %s: format: %w: %w", d.path, ErrOpen, NotWritable(err))
	}
	if have == 0 {
		return fmt.Errorf("db: open readonly %s: not finished yet: %w", d.path, fs.ErrNotExist)
	}
	return d.checkFormat(have)
}

func formatOf(ctx context.Context, q queryer) (int, error) {
	var have int
	if err := q.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&have); err != nil {
		return 0, mapBusy(err)
	}
	return have, nil
}

func (d *DB) checkFormat(have int) error {
	if have <= Format {
		return nil
	}
	return fmt.Errorf("db: %s has format %d and this relevo knows %d: %w", d.path, have, Format, ErrNewerFormat)
}

// firstPing opens the pool's first connection. On an empty file that connection
// also switches the file to WAL, which needs the whole file to itself and does
// not wait for another connection doing the same, so it takes a turn to write.
func (d *DB) firstPing() error {
	fi, err := os.Stat(d.path)
	if err != nil {
		return err
	}
	if fi.Size() == 0 {
		release, err := d.writeTurn(context.Background(), d.beginRetry)
		if err != nil {
			return err
		}
		defer release()
	}
	return ping(d.sqlDB)
}

// create gives an empty file its whole schema and its format in one transaction,
// so no process ever sees half of it. Whoever waited behind another process
// finds the format set and writes nothing.
func (d *DB) create(schema string, o Options) error {
	return d.locked(context.Background(), func(ctx context.Context, conn *sql.Conn) error {
		have, err := formatOf(ctx, conn)
		if err != nil || have != 0 {
			return errors.Join(err, d.checkFormat(have))
		}
		if _, err := conn.ExecContext(ctx, schema); err != nil {
			return fmt.Errorf("schema: %w", mapBusy(err))
		}
		if schema == sharedSchema && o.Machine != "" {
			t := &Tx{conn: conn, ctx: ctx, machine: o.Machine}
			if err := t.InstallationTouch(o.Machine, o.Label, time.Now()); err != nil {
				return err
			}
		}
		// A pragma takes no parameter.
		if _, err := conn.ExecContext(ctx, fmt.Sprintf(`PRAGMA user_version = %d`, Format)); err != nil {
			return fmt.Errorf("format: %w", mapBusy(err))
		}
		return nil
	})
}

// ping establishes the first connection, retrying while sqlite reports the
// database busy. A process that finds the file just past empty can still meet
// another one's switch to WAL, and sqlite does not invoke the busy handler for a
// journal_mode change, so the loser gets SQLITE_BUSY and must retry.
func ping(sqlDB *sql.DB) error {
	var err error
	for attempt := 0; attempt < 50; attempt++ {
		err = sqlDB.Ping()
		if err == nil || !errors.Is(mapBusy(err), ErrBusy) {
			return err
		}
		time.Sleep(10 * time.Millisecond)
	}
	return err
}

// createFileMode is the mode a fresh database is created with: owner-only,
// because it holds secrets. Creating the file first also gives sqlite a mode to
// derive its -wal and -shm siblings from.
const createFileMode = 0o600

// createFile creates path owner-only before sqlite sees it. O_EXCL makes a file
// that appeared meanwhile, from a concurrent first open, an os.ErrExist rather
// than a clobber; the caller decides what that means. It is a var so a test can
// record the mode the file is created with, before the post-hoc chmod can mask
// it.
var createFile = func(path string) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, createFileMode)
	if err != nil {
		return err
	}
	return f.Close()
}

// ensurePrivateFile creates path owner-only when it is absent. A concurrent
// first open that wins the race is not an error: the other process's file is
// the database. Any other error is returned.
func ensurePrivateFile(path string) error {
	switch _, err := os.Stat(path); {
	case err == nil:
		return nil
	case !errors.Is(err, os.ErrNotExist):
		return err
	}
	if err := createFile(path); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	return nil
}

// chmodPrivate makes path owner-only; the database holds secrets.
func chmodPrivate(path string) error { return os.Chmod(path, createFileMode) }

// chmodIfExists makes path owner-only when it exists; sqlite creates the -wal
// and -shm siblings lazily.
func chmodIfExists(path string) error {
	if err := os.Chmod(path, createFileMode); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}
