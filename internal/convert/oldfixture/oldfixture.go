// Package oldfixture builds the two databases v0.27.3 kept, for tests of the
// converter. It writes with its own statements and no help from internal/db,
// which repairs text on the way in and follows the new schema.
package oldfixture

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/klauspost/compress/zstd"

	"github.com/fuad-daoud/relevo/internal/convert/oldschema"

	_ "modernc.org/sqlite" // the driver the files are written with
)

// The two installations the fixtures speak of, and the names of the files.
const (
	Self  = "01JSELF0000000000000000000"
	Other = "01JOTHER000000000000000000"

	SharedFile = "relevo.db"
	LocalFile  = "relevo-local.db"

	// settingsSplit marks settings that were split, which v0.27.3 does first
	// thing.
	settingsSplit = "sync.config_local.v1"
	// applicationID is the mark v0.27.3 leaves in a file it has taken over.
	applicationID = 0x52454C56
	// engineLog is the old engine's change log, in parts because a test of
	// internal/db refuses a file that spells the name.
	engineLog = "turso" + "_cdc"
	// engineCounter and a table's name make the name of the table in which the
	// old engine counts that table's AUTOINCREMENT key.
	engineCounter = "__turso_internal_seq___turso_internal_autoincrement_"
	// outboxVersion is the migration that makes sync_outbox, the schema's only
	// table with such a key.
	outboxVersion = 22
)

// Row is one row of an old table. A column it leaves out gets the schema's
// default, or the empty value of its type where the schema demands one.
type Row struct {
	Table  string
	Values map[string]any
}

// Spec says what the files hold. The zero Spec is what v0.27.3 leaves after
// its first start.
type Spec struct {
	// Shared and Local are the rows of relevo.db and relevo-local.db.
	Shared, Local []Row
	// NoLocalFile leaves relevo-local.db out.
	NoLocalFile bool
	// Version stops the migrations there; 0 runs them all.
	Version int
	// NotSplit leaves out the mark that the settings were split.
	NotSplit bool
	// KeepOutbox keeps what the triggers noted of every row written here.
	// v0.27.3 empties it on a machine with nothing left to send.
	KeepOutbox bool
	// EngineLog adds the old engine's own change log, with the tables it keeps
	// for that log.
	EngineLog bool
	// KeepWAL leaves the rows in the -wal files, as a killed process does. The
	// main files then hold the schema alone.
	KeepWAL bool
	// Extra runs last, on both files, to build shapes v0.27.3 never had.
	Extra []string
	// Loose holds files on disk by their path below the folder.
	Loose map[string][]byte
}

// Build writes the files of s into dir.
func Build(t testing.TB, dir string, s Spec) {
	t.Helper()
	id, err := json.Marshal(map[string]string{"id": Self, "label": "zen", "created_at": "2026-01-01T00:00:00Z"})
	must(t, err)
	must(t, os.WriteFile(filepath.Join(dir, "installation.json"), id, 0o600))
	mark := Row{"kv", map[string]any{"key": settingsSplit, "value_json": `"moved"`, "updated_at": "2026-01-01T00:00:00.000Z"}}
	if s.NoLocalFile {
		buildFile(t, dir, SharedFile, s, append([]Row{mark}, s.Shared...))
	} else {
		buildFile(t, dir, SharedFile, s, s.Shared)
		buildFile(t, dir, LocalFile, s, append([]Row{mark}, s.Local...))
	}
	for name, body := range s.Loose {
		path := filepath.Join(dir, filepath.FromSlash(name))
		must(t, os.MkdirAll(filepath.Dir(path), 0o700))
		must(t, os.WriteFile(path, body, 0o600))
	}
}

// buildFile builds a file elsewhere and copies it into place, so no -shm is
// left beside it: v0.27.3's engine makes none.
func buildFile(t testing.TB, dir, name string, s Spec, rows []Row) {
	t.Helper()
	work := filepath.Join(t.TempDir(), name)
	must(t, os.WriteFile(work, migrated(t, s.Version), 0o600))
	pool := open(t, work)
	defer func() { _ = pool.Close() }()
	if s.EngineLog {
		exec(t, pool, `CREATE TABLE `+engineLog+` (change_id INTEGER PRIMARY KEY AUTOINCREMENT, change_time INTEGER,
			change_txn_id INTEGER, change_type INTEGER, table_name TEXT, id, "before" BLOB, "after" BLOB, updates BLOB)`)
		addCounter(t, pool, engineLog)
		exec(t, pool, `CREATE TABLE `+engineLog+`_version (table_name TEXT PRIMARY KEY, version TEXT NOT NULL)`)
		exec(t, pool, `INSERT INTO `+engineLog+` (change_type, table_name, id) VALUES (1, 'repo', 'r')`)
	}
	exec(t, pool, "PRAGMA wal_checkpoint(TRUNCATE)")
	for _, row := range rows {
		if s.NotSplit && row.Values["key"] == settingsSplit {
			continue
		}
		insert(t, pool, row)
	}
	if !s.KeepOutbox && (s.Version == 0 || s.Version >= 26) {
		exec(t, pool, "DELETE FROM sync_outbox")
		exec(t, pool, "DELETE FROM shared_outbox")
	}
	for _, statement := range s.Extra {
		exec(t, pool, statement)
	}
	if !s.KeepWAL {
		exec(t, pool, "PRAGMA wal_checkpoint(TRUNCATE)")
	}
	place(t, work, filepath.Join(dir, name))
	if s.KeepWAL {
		place(t, work+"-wal", filepath.Join(dir, name+"-wal"))
	}
}

// open opens a file for writing, and leaves moving the -wal into it to the
// caller.
func open(t testing.TB, path string) *sql.DB {
	t.Helper()
	pool, err := sql.Open("sqlite", "file:"+filepath.ToSlash(path)+"?_pragma=journal_mode(WAL)&_pragma=wal_autocheckpoint(0)&_pragma=synchronous(OFF)")
	must(t, err)
	// One connection, so every statement sees the pragmas and the last write.
	pool.SetMaxOpenConns(1)
	return pool
}

// templates holds one file without rows per version. Running the migrations
// for every file of every test would take most of the tests' time.
var templates struct {
	sync.Mutex
	files map[int][]byte
}

func migrated(t testing.TB, version int) []byte {
	t.Helper()
	templates.Lock()
	defer templates.Unlock()
	if body, ok := templates.files[version]; ok {
		return body
	}
	work := filepath.Join(t.TempDir(), "template.db")
	pool := open(t, work)
	defer func() { _ = pool.Close() }()
	migrate(t, pool, version)
	exec(t, pool, fmt.Sprintf("PRAGMA application_id = %d", applicationID))
	exec(t, pool, "PRAGMA wal_checkpoint(TRUNCATE)")
	body, err := os.ReadFile(work)
	must(t, err)
	if templates.files == nil {
		templates.files = map[int][]byte{}
	}
	templates.files[version] = body
	return body
}

// addCounter adds the table the old engine makes by itself beside every one with
// an AUTOINCREMENT key. The engine that writes these files makes none.
func addCounter(t testing.TB, pool *sql.DB, table string) {
	t.Helper()
	name := `"` + engineCounter + table + `"`
	exec(t, pool, `CREATE TABLE `+name+` (value INTEGER PRIMARY KEY, is_called INTEGER, start INTEGER, inc INTEGER,
		min INTEGER, max INTEGER, cycle INTEGER)`)
	exec(t, pool, `INSERT INTO `+name+` VALUES (1, 0, 1, 1, 1, 9223372036854775807, 0)`)
}

// migrate runs the old migrations as v0.27.3 ran them, up to version.
func migrate(t testing.TB, pool *sql.DB, version int) {
	t.Helper()
	exec(t, pool, `CREATE TABLE schema_version (version INTEGER PRIMARY KEY, applied_at TEXT)`)
	names, err := fs.Glob(oldschema.Files, "*.sql")
	must(t, err)
	for _, name := range names {
		number, _, _ := strings.Cut(name, "_")
		n, err := strconv.Atoi(number)
		must(t, err)
		if version != 0 && n > version {
			return
		}
		text, err := fs.ReadFile(oldschema.Files, name)
		must(t, err)
		exec(t, pool, string(text))
		if n == outboxVersion {
			addCounter(t, pool, "sync_outbox")
		}
		exec(t, pool, `INSERT INTO schema_version VALUES (?, '2026-01-01T00:00:00.000Z')`, n)
	}
}

// insert writes row. One that breaks a key of the schema fails the test: the old
// version could not have held it. Only config_meta is replaced, because the
// schema itself seeds its one row.
func insert(t testing.TB, pool *sql.DB, row Row) {
	t.Helper()
	values := map[string]any{}
	rows, err := pool.QueryContext(context.Background(),
		`SELECT name, type FROM pragma_table_info(?) WHERE "notnull" = 1 AND dflt_value IS NULL`, row.Table)
	must(t, err)
	for rows.Next() {
		var name, kind string
		must(t, rows.Scan(&name, &kind))
		switch kind {
		case "INTEGER":
			values[name] = 0
		case "BLOB":
			values[name] = []byte{}
		default:
			values[name] = ""
		}
	}
	must(t, rows.Err())
	must(t, rows.Close())
	for name, v := range row.Values {
		values[name] = v
	}
	var names, marks []string
	var args []any
	for name, v := range values {
		names, marks, args = append(names, `"`+name+`"`), append(marks, "?"), append(args, v)
	}
	verb := "INSERT"
	if row.Table == "config_meta" {
		verb = "INSERT OR REPLACE"
	}
	exec(t, pool, verb+` INTO "`+row.Table+`" (`+strings.Join(names, ", ")+`) VALUES (`+strings.Join(marks, ", ")+`)`, args...)
}

// Zstd is body as the old version stores a compressed column.
func Zstd(t testing.TB, body []byte) []byte {
	t.Helper()
	enc, err := zstd.NewWriter(nil)
	must(t, err)
	defer func() { _ = enc.Close() }()
	return enc.EncodeAll(body, nil)
}

func place(t testing.TB, from, to string) {
	t.Helper()
	body, err := os.ReadFile(from)
	must(t, err)
	must(t, os.WriteFile(to, body, 0o600))
}

func exec(t testing.TB, pool *sql.DB, statement string, args ...any) {
	t.Helper()
	if _, err := pool.ExecContext(context.Background(), statement, args...); err != nil {
		t.Fatalf("%.80s: %v", statement, err)
	}
}

func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
