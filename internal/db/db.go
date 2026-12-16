package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
)

// rfc3339Milli is the text encoding every timestamp uses in the db.
const rfc3339Milli = "2006-01-02T15:04:05.000Z"

func formatTime(t time.Time) string { return t.UTC().Format(rfc3339Milli) }

func parseTime(s string) (time.Time, error) {
	t, err := time.Parse(rfc3339Milli, s)
	if err != nil {
		return time.Time{}, err
	}
	return t, nil
}

// busyTimeoutMS is the busy_timeout pragma every connection opens with, in
// milliseconds; a var so a test can shrink it.
var busyTimeoutMS = 5000

// beginRetryFor bounds how long Tx keeps retrying a busy BEGIN IMMEDIATE.
var beginRetryFor = 30 * time.Second

// DB is a connection to relevo's sqlite database; construct one with Open.
type DB struct {
	sqlDB *sql.DB
	// newer is true when the schema is newer than this binary's migrations.
	newer bool
	have  int // schema version on disk
	know  int // highest migration this binary embeds

	// beginRetry bounds how long Tx retries a busy BEGIN IMMEDIATE; zero, as
	// on a read-only handle, means beginRetryFor.
	beginRetry time.Duration

	// origin is the installation id this handle scopes its records to. Empty
	// means the installation file's id is unknown -- tests, and the peek
	// runtime -- and every scoped query then matches only rows with an empty
	// origin.
	origin string

	// path is the file this handle opened, empty once it is closed.
	path string
	// tracked is the name this handle is counted under, taken at open: the file
	// may be gone by Close, and a symlink in its path can then not be resolved.
	tracked string
	// lockPath is the file this handle's writes queue on; empty on a handle that
	// never writes the file itself.
	lockPath string

	// local is the machine-local file beside this handle, opened by OpenSplit
	// and nil on every other handle. The two run the same migrations, so it is
	// the destination for the rows that never leave this machine.
	local *DB
}

// Options tunes OpenWith. A negative value is treated as 0, which selects the
// package default; an empty Options opens exactly as Open does.
type Options struct {
	// BusyTimeout is the per-connection busy_timeout; 0 selects busyTimeoutMS.
	BusyTimeout time.Duration
	// BeginRetry bounds how long Tx waits for its turn and then retries a busy
	// BEGIN IMMEDIATE; 0 selects beginRetryFor.
	BeginRetry time.Duration
	// Origin is the installation id stamped on every row this handle writes
	// and scoped to on every scoped read. Empty leaves the handle unscoped.
	Origin string
}

// Open opens (creating if needed) the sqlite database at path, applying
// pending migrations. A database whose schema is newer than this binary's is
// left untouched, so an older relevo cannot downgrade it.
func Open(path string) (*DB, error) {
	return OpenWith(path, Options{})
}

// OpenWith opens path like Open, with the busy waits tunable so a caller that
// must fail fast does not wait out the defaults.
func OpenWith(path string, o Options) (*DB, error) {
	return open(path, o)
}

// OpenRaw opens path with the engine's pool and its per-connection
// settings, without migrating the file and without counting as an open
// handle. It is the seam tests and tooling use to drive the
// driver directly.
func OpenRaw(path string) (*sql.DB, error) {
	return openPool(path, time.Duration(busyTimeoutMS)*time.Millisecond, false)
}

// OpenRawReadOnly opens path read-only the way OpenRaw opens it writable, and
// for the same reason: no migration, no handle count. It is how a
// caller asks a question about a file it does not hold, such as whether it
// carries a given table.
func OpenRawReadOnly(path string) (*sql.DB, error) {
	return openPool(path, time.Duration(busyTimeoutMS)*time.Millisecond, true)
}

func open(path string, o Options) (_ *DB, err error) {
	seedFromTemplate(path)
	busy := time.Duration(busyTimeoutMS) * time.Millisecond
	if o.BusyTimeout > 0 {
		busy = o.BusyTimeout
	}
	retry := beginRetryFor
	if o.BeginRetry > 0 {
		retry = o.BeginRetry
	}

	// Create the file ourselves first, so it -- and the -wal and -shm siblings
	// the engine derives from its mode -- is owner-only from the instant it
	// exists, not only after the chmods below.
	if err = ensurePrivateFile(path); err != nil {
		return nil, fmt.Errorf("db: open %s: create: %w: %w", path, ErrOpen, NotWritable(err))
	}
	lockPath := writeLockPath(path)
	if err = checkWritable(lockPath); err != nil {
		return nil, fmt.Errorf("db: open %s: %w: %w", path, ErrOpen, err)
	}

	sqlDB, err := openPool(path, busy, false)
	if err != nil {
		return nil, fmt.Errorf("db: open %s: %w: %w", path, ErrOpen, err)
	}
	// Secrets live in this file, so a failure to make it and its WAL siblings
	// owner-only fails the open: a world-readable secrets store is not a
	// warning.
	defer func() {
		if err != nil {
			if cerr := sqlDB.Close(); cerr != nil {
				err = fmt.Errorf("%w, and close failed: %w", err, cerr)
			}
		}
	}()

	if err = firstPing(sqlDB, path, lockPath, retry); err != nil {
		return nil, fmt.Errorf("db: open %s: ping: %w: %w", path, ErrOpen, NotWritable(err))
	}
	if err = chmodPrivate(path); err != nil {
		return nil, fmt.Errorf("db: open %s: chmod: %w: %w", path, ErrOpen, NotWritable(err))
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		if err = chmodIfExists(path + suffix); err != nil {
			return nil, fmt.Errorf("db: open %s: chmod %s: %w: %w", path, suffix, ErrOpen, NotWritable(err))
		}
	}

	d, err := finishOpen(sqlDB, path, lockPath, o, retry)
	if err != nil {
		return nil, err
	}
	d.tracked = trackHandle(path)
	return d, nil
}

// firstPing opens the pool's first connection. On an empty file that connection
// also switches the file to WAL, which needs the whole file to itself and does
// not wait for another connection doing the same, so it takes a turn to write.
func firstPing(sqlDB *sql.DB, path, lockPath string, limit time.Duration) error {
	fi, err := os.Stat(path)
	if err != nil {
		return err
	}
	if fi.Size() == 0 {
		release, err := takeWriteTurn(context.Background(), lockPath, limit)
		if err != nil {
			return err
		}
		defer release()
	}
	return ping(sqlDB)
}

// finishOpen settles the schema on a pool that is already open: a file
// whose schema is newer than this binary is left untouched, a current file needs
// no write at all, and an older one is migrated.
func finishOpen(sqlDB *sql.DB, path, lockPath string, o Options, retry time.Duration) (*DB, error) {
	have, err := maxVersion(sqlDB)
	if err != nil {
		return nil, fmt.Errorf("db: open %s: version: %w: %w", path, ErrOpen, err)
	}
	know, err := maxEmbedded(migrationFiles)
	if err != nil {
		return nil, fmt.Errorf("db: open %s: migrations: %w: %w", path, ErrOpen, err)
	}
	handle := func(have int, newer bool) *DB {
		return &DB{sqlDB: sqlDB, beginRetry: retry, newer: newer, have: have, know: know, origin: o.Origin, path: path, lockPath: lockPath}
	}
	if have > know {
		return handle(have, true), nil
	}
	// A current schema needs no write: BEGIN IMMEDIATE here failed under load.
	if have == know {
		return handle(have, false), nil
	}

	if err := migrateInTurn(sqlDB, lockPath, retry); err != nil {
		return nil, fmt.Errorf("db: open %s: migrate: %w: %w", path, ErrOpen, NotWritable(err))
	}
	have, err = maxVersion(sqlDB)
	if err != nil {
		return nil, fmt.Errorf("db: open %s: version: %w: %w", path, ErrOpen, err)
	}
	return handle(have, false), nil
}

// migrateInTurn runs the pending migrations as one turn to write. The processes
// that waited behind it find each migration applied and write nothing.
func migrateInTurn(sqlDB *sql.DB, lockPath string, limit time.Duration) error {
	release, err := takeWriteTurn(context.Background(), lockPath, limit)
	if err != nil {
		return err
	}
	defer release()
	return applyMigrations(sqlDB, migrationFiles)
}

// Newer reports whether the database's schema is newer than this relevo's.
func (d *DB) Newer() bool { return d.newer }

func (d *DB) SchemaVersions() (have, know int) { return d.have, d.know }

// CheckMigrate refuses a database whose schema is newer than this relevo, so
// `relevo db migrate` does not touch it.
func (d *DB) CheckMigrate() error {
	if !d.newer {
		return nil
	}
	return fmt.Errorf("schema version %d is newer than this relevo (knows %d): upgrade relevo: %w", d.have, d.know, ErrNewerSchema)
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

// Close closes the handle's pool. SQLite folds the
// write-ahead log into the file when the last connection on it closes; asking
// for that here would wait out every reader another process has. A second Close
// is a no-op.
func (d *DB) Close() error {
	if local := d.local; local != nil {
		d.local = nil
		if lerr := local.Close(); lerr != nil {
			return fmt.Errorf("db: close local file: %w", lerr)
		}
	}
	d.path = ""
	closeErr := d.sqlDB.Close()
	if d.tracked != "" {
		untrackHandle(d.tracked)
		d.tracked = ""
	}
	if closeErr != nil {
		return fmt.Errorf("db: close: %w", closeErr)
	}
	return nil
}

func (d *DB) Version() (int, error) {
	var v sql.Null[int64]
	if err := d.sqlDB.QueryRow(`SELECT MAX(version) FROM schema_version`).Scan(&v); err != nil {
		return 0, fmt.Errorf("db: version: %w", err)
	}
	if !v.Valid {
		return 0, nil
	}
	return int(v.V), nil
}

// errCode returns the sqlite result code an error carries, which the driver
// reports in its extended form: a caller after the primary one masks the low
// byte.
func errCode(err error) (code int, ok bool) {
	var c interface{ Code() int }
	if !errors.As(err, &c) {
		return 0, false
	}
	return c.Code(), true
}

// mapBusy turns a driver's SQLITE_BUSY into ErrBusy, and marks a refused write
// as ErrNotWritable. It matches any error carrying the code.
func mapBusy(err error) error {
	if err == nil {
		return nil
	}
	if code, ok := errCode(err); ok && code&0xff == sqliteBusy {
		return ErrBusy
	}
	if strings.Contains(err.Error(), "database is locked") {
		return ErrBusy
	}
	return NotWritable(err)
}

// createFileMode is the mode a fresh database or backup target is created
// with: owner-only, because the database holds secrets. Creating the file first
// also gives sqlite a mode to derive its -wal and -shm siblings from.
const createFileMode = 0o600

// createFile creates path owner-only before sqlite sees it. O_EXCL makes a file
// that appeared meanwhile -- a concurrent first open, or an existing backup
// target -- an os.ErrExist rather than a clobber; the caller decides what that
// means. It is a var so a test can record the mode the file is created with,
// before the post-hoc chmod can mask it.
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
func chmodPrivate(path string) error {
	if err := os.Chmod(path, 0o600); err != nil {
		return err
	}
	return nil
}

// chmodIfExists makes path owner-only when it exists; sqlite creates the -wal
// and -shm siblings lazily.
func chmodIfExists(path string) error {
	if err := os.Chmod(path, 0o600); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	return nil
}

// queryer is the slice of *sql.DB and *sql.Conn that readers need, so one
// query function backs both *DB and *Tx reads.
type queryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}
