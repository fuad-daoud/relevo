package dbtest

import (
	"database/sql"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/fuad-daoud/relevo/internal/db"
)

// Writes records every row changed in every table of a machine database, from the
// call to CountWrites on. It records through triggers, so it sees the writes of every
// connection, and an update that leaves a row with the values it already had.
type Writes struct {
	files  []*sql.DB
	tables []string
}

// CountWrites starts recording the writes to the database at path, and to the
// machine-local file beside it when there is one.
func CountWrites(t testing.TB, path string) *Writes {
	t.Helper()
	w := &Writes{files: []*sql.DB{RawOpen(t, path)}}
	if local := db.SplitPath(path); exists(local) {
		w.files = append(w.files, RawOpen(t, local))
	}
	for _, raw := range w.files {
		tables := texts(t, raw, `SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%'`)
		if len(tables) == 0 {
			t.Fatalf("%s has no table to watch", path)
		}
		w.tables = append(w.tables, tables...)
		mustExec(t, raw, `CREATE TABLE test_change (change TEXT NOT NULL)`)
		for _, table := range tables {
			for _, op := range []string{"INSERT", "UPDATE", "DELETE"} {
				mustExec(t, raw, fmt.Sprintf(
					`CREATE TRIGGER test_change_%[1]s_%[2]s AFTER %[2]s ON "%[1]s" BEGIN INSERT INTO test_change VALUES ('%[2]s %[1]s'); END`,
					table, op))
			}
		}
	}
	return w
}

// Rows returns what was recorded for the tables named, or for every table when none
// is: one "INSERT binding" per changed row, in order within each file. It fails on a
// table the database does not have, which would read as one nothing wrote.
func (w *Writes) Rows(t testing.TB, tables ...string) []string {
	t.Helper()
	for _, table := range tables {
		if !slices.Contains(w.tables, table) {
			t.Fatalf("no table %q to read the writes of", table)
		}
	}
	var out []string
	for _, raw := range w.files {
		for _, change := range texts(t, raw, `SELECT change FROM test_change ORDER BY rowid`) {
			_, table, _ := strings.Cut(change, " ")
			if len(tables) == 0 || slices.Contains(tables, table) {
				out = append(out, change)
			}
		}
	}
	return out
}

// Reset forgets what was recorded, and fails when nothing was: the test wrote
// something before it, so an empty record there is a recorder that sees nothing.
func (w *Writes) Reset(t testing.TB) {
	t.Helper()
	if len(w.Rows(t)) == 0 {
		t.Fatal("no write was recorded before the reset")
	}
	for _, raw := range w.files {
		mustExec(t, raw, `DELETE FROM test_change`)
	}
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func mustExec(t testing.TB, raw *sql.DB, stmt string) {
	t.Helper()
	if _, err := raw.Exec(stmt); err != nil {
		t.Fatalf("%s: %v", stmt, err)
	}
}

func texts(t testing.TB, raw *sql.DB, query string) []string {
	t.Helper()
	rows, err := raw.Query(query)
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			t.Fatalf("%s: scan: %v", query, err)
		}
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return out
}
