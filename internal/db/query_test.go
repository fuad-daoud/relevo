package db

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

// collectQuery runs stmt through QueryReadOnly and collects what it streamed,
// so a test can assert the seam's own output rather than a caller's reading of
// it.
func collectQuery(t *testing.T, d *DB, stmt string) (columns []string, rows [][]any, err error) {
	t.Helper()
	err = d.QueryReadOnly(context.Background(), stmt, func(cols []string, values []any) error {
		columns = cols
		rows = append(rows, values)
		return nil
	})
	return columns, rows, err
}

// noQueryRows is the callback for a statement whose rows do not matter.
func noQueryRows([]string, []any) error { return nil }

func TestQueryReadOnlyStreamsRows(t *testing.T) {
	d := openTestDB(t)
	if _, err := d.sqlDB.Exec(`CREATE TABLE probe (n INTEGER, label TEXT)`); err != nil {
		t.Fatalf("create probe: %v", err)
	}
	for _, stmt := range []string{
		`INSERT INTO probe (n, label) VALUES (1, 'one')`,
		`INSERT INTO probe (n, label) VALUES (2, 'two')`,
	} {
		if _, err := d.sqlDB.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}

	columns, rows, err := collectQuery(t, d, `SELECT n, label FROM probe ORDER BY n`)
	if err != nil {
		t.Fatalf("QueryReadOnly: %v", err)
	}
	if !reflect.DeepEqual(columns, []string{"n", "label"}) {
		t.Errorf("columns = %v, want [n label]", columns)
	}
	want := [][]any{{int64(1), "one"}, {int64(2), "two"}}
	if !reflect.DeepEqual(rows, want) {
		t.Errorf("rows = %v, want %v", rows, want)
	}
}

// TestQueryReadOnlyRefusesAnInsert writes through a CTE, so the statement's
// first keyword (WITH) is one the read-only allowlist carries: the refusal this
// pins is the engine's query_only, not the allowlist.
func TestQueryReadOnlyRefusesAnInsert(t *testing.T) {
	d := openTestDB(t)
	if _, err := d.sqlDB.Exec(`CREATE TABLE probe (n INTEGER)`); err != nil {
		t.Fatalf("create probe: %v", err)
	}

	err := d.QueryReadOnly(context.Background(), `WITH x AS (SELECT 1 AS n) INSERT INTO probe (n) SELECT n FROM x`, noQueryRows)
	if err == nil {
		t.Fatal("a CTE-wrapped INSERT was not refused")
	}
	t.Logf("refused with: %v", err)

	var count int
	if qerr := d.sqlDB.QueryRow(`SELECT COUNT(*) FROM probe`).Scan(&count); qerr != nil {
		t.Fatalf("count probe: %v", qerr)
	}
	if count != 0 {
		t.Errorf("probe holds %d rows after a refused insert, want 0", count)
	}
}

func TestQueryReadOnlyLeavesAWritingPragmaWithoutEffect(t *testing.T) {
	d := openTestDB(t)

	// The assignment form is refused before the database is touched; the
	// assertion is the same either way: the value never moved.
	_ = d.QueryReadOnly(context.Background(), `PRAGMA user_version = 7`, noQueryRows)

	var version int
	if err := d.sqlDB.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		t.Fatalf("read user_version: %v", err)
	}
	if version != Format {
		t.Errorf("user_version = %d after a rolled-back write, want %d", version, Format)
	}
}

// TestQueryReadOnlyRefusesAPragmaAssignment pins the narrowed PRAGMA allowance:
// the writing form never reaches the engine, so a pragma outside query_only's
// list cannot change anything.
func TestQueryReadOnlyRefusesAPragmaAssignment(t *testing.T) {
	d := openTestDB(t)

	err := d.QueryReadOnly(context.Background(), `PRAGMA user_version = 7`, noQueryRows)
	if !errors.Is(err, ErrInvalid) || !errors.Is(err, ErrPragmaNotReadOnly) {
		t.Fatalf("PRAGMA user_version = 7 = %v, want ErrInvalid and ErrPragmaNotReadOnly", err)
	}

	var version int
	if err := d.sqlDB.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		t.Fatalf("read user_version: %v", err)
	}
	if version != Format {
		t.Errorf("user_version = %d after a refused assignment, want %d", version, Format)
	}
}

// TestQueryReadOnlyRefusesAnUnlistedPragma pins the list: a pragma in the read
// form is still refused when its name is not one of the read-only ones.
func TestQueryReadOnlyRefusesAnUnlistedPragma(t *testing.T) {
	d := openTestDB(t)

	for _, stmt := range []string{`PRAGMA writable_schema`, `PRAGMA schema.cache_size`} {
		err := d.QueryReadOnly(context.Background(), stmt, noQueryRows)
		if !errors.Is(err, ErrPragmaNotReadOnly) {
			t.Errorf("QueryReadOnly(%q) = %v, want ErrPragmaNotReadOnly", stmt, err)
		}
	}
}

// TestQueryReadOnlyRunsTheListedPragmas pins the other side of the allowance:
// both read forms run for a name on the list, whatever its case.
func TestQueryReadOnlyRunsTheListedPragmas(t *testing.T) {
	d := openTestDB(t)

	for _, stmt := range []string{
		`PRAGMA page_count`,
		`PRAGMA page_size`,
		`PRAGMA journal_mode`,
		`PRAGMA integrity_check`,
		`PRAGMA table_info(schema_version)`,
		`pragma TABLE_LIST`,
	} {
		if err := d.QueryReadOnly(context.Background(), stmt, noQueryRows); err != nil {
			t.Errorf("QueryReadOnly(%q) = %v, want a result", stmt, err)
		}
	}
}

func TestQueryReadOnlyRunsARecursiveStatement(t *testing.T) {
	d := openTestDB(t)

	var got any
	err := d.QueryReadOnly(context.Background(),
		`WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM c WHERE x < 10) SELECT count(*) FROM c`,
		func(_ []string, values []any) error { got = values[0]; return nil })
	if err != nil || got != int64(10) {
		t.Fatalf("recursive statement = %v, %v, want 10", got, err)
	}
}

// TestQueryReadOnlyEndsWithItsContext pins what bounds a statement with no end:
// one that works inside a single step, and one that keeps producing rows.
func TestQueryReadOnlyEndsWithItsContext(t *testing.T) {
	d := openTestDB(t)
	const endless = `WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM c) `
	for name, stmt := range map[string]string{
		"one step":  endless + `SELECT count(*) FROM c`,
		"many rows": endless + `SELECT x FROM c`,
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			defer cancel()
			start := time.Now()
			err := d.QueryReadOnly(ctx, stmt, noQueryRows)
			if err == nil || ctx.Err() == nil {
				t.Fatalf("endless statement = %v, want it ended by its context", err)
			}
			if took := time.Since(start); took > 5*time.Second {
				t.Errorf("the statement ended after %s, want soon after its context", took)
			}
		})
	}
	if _, err := d.Stats(); err != nil {
		t.Errorf("read after the ended statements: %v", err)
	}
}

// TestQueryReadOnlyRefusesParenOnABarePragma pins the form split: SQLite reads
// the paren form of a bare-only name as an assignment, so it is refused rather
// than run as a read.
func TestQueryReadOnlyRefusesParenOnABarePragma(t *testing.T) {
	d := openTestDB(t)

	for _, stmt := range []string{
		`PRAGMA user_version(7)`,
		`PRAGMA schema_version(9)`,
		`PRAGMA page_size(512)`,
		`PRAGMA page_count(0)`,
		`PRAGMA journal_mode(delete)`,
	} {
		err := d.QueryReadOnly(context.Background(), stmt, noQueryRows)
		if !errors.Is(err, ErrPragmaNotReadOnly) {
			t.Errorf("QueryReadOnly(%q) = %v, want ErrPragmaNotReadOnly", stmt, err)
		}
	}
}

// TestQueryReadOnlyChecksPragmaUnderExplain pins that an EXPLAIN does not slip
// the pragma check: the PRAGMA that follows is checked as if it were the
// statement, so a writing pragma and a bare-only paren form stay out, while an
// EXPLAIN of anything else is left to the engine.
func TestQueryReadOnlyChecksPragmaUnderExplain(t *testing.T) {
	d := openTestDB(t)

	for _, stmt := range []string{
		`EXPLAIN PRAGMA writable_schema = 1`,
		`EXPLAIN PRAGMA user_version(7)`,
		`EXPLAIN QUERY PLAN PRAGMA schema_version(9)`,
	} {
		err := d.QueryReadOnly(context.Background(), stmt, noQueryRows)
		if !errors.Is(err, ErrPragmaNotReadOnly) {
			t.Errorf("QueryReadOnly(%q) = %v, want ErrPragmaNotReadOnly", stmt, err)
		}
	}

	for _, stmt := range []string{
		`EXPLAIN SELECT 1`,
		`EXPLAIN PRAGMA page_count`,
	} {
		if err := d.QueryReadOnly(context.Background(), stmt, noQueryRows); err != nil {
			t.Errorf("QueryReadOnly(%q) = %v, want a result", stmt, err)
		}
	}
}

func TestQueryReadOnlyRefusesTwoStatements(t *testing.T) {
	d := openTestDB(t)

	err := d.QueryReadOnly(context.Background(), `SELECT 1; SELECT 2`, noQueryRows)
	if !errors.Is(err, ErrInvalid) {
		t.Errorf("two statements: err = %v, want ErrInvalid", err)
	}
}

// TestQueryReadOnlyRefusesAttach pins the allowlist's own job: query_only does
// not block ATTACH, which creates a missing file, so only the first-keyword
// check keeps it out.
func TestQueryReadOnlyRefusesAttach(t *testing.T) {
	d := openTestDB(t)
	target := filepath.Join(t.TempDir(), "attached.db")

	err := d.QueryReadOnly(context.Background(), `ATTACH DATABASE '`+target+`' AS extra`, noQueryRows)
	if !errors.Is(err, ErrInvalid) {
		t.Fatalf("ATTACH: err = %v, want ErrInvalid", err)
	}
	if _, serr := os.Stat(target); !errors.Is(serr, os.ErrNotExist) {
		t.Errorf("ATTACH created %s: stat error = %v, want not-exist", target, serr)
	}
}

// TestSingleStatementIgnoresSemicolonsInStringsAndComments pins the lexer: only
// a top-level semicolon separates statements.
func TestSingleStatementIgnoresSemicolonsInStringsAndComments(t *testing.T) {
	cases := []struct {
		name string
		stmt string
		ok   bool
	}{
		{"plain", `SELECT 1`, true},
		{"trailing semicolon", `SELECT 1;`, true},
		{"semicolon in a string", `SELECT ';'`, true},
		{"semicolon in an identifier", `SELECT ";"`, true},
		{"semicolon in a bracket identifier", `SELECT [;]`, true},
		{"semicolon in a backtick identifier", "SELECT `;`", true},
		{"line comment", "SELECT 1 -- ; not a statement", true},
		{"block comment", `SELECT 1 /* ; not a statement */`, true},
		{"doubled quote in a string", `SELECT 'a'';b'`, true},
		{"two statements", `SELECT 1; SELECT 2`, false},
		{"empty statement", `;`, false},
		{"blank", "   ", false},
		{"two trailing semicolons", `SELECT 1;;`, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := singleStatement(c.stmt)
			if c.ok && err != nil {
				t.Errorf("singleStatement(%q) = %v, want one statement", c.stmt, err)
			}
			if !c.ok && err == nil {
				t.Errorf("singleStatement(%q) accepted a malformed statement", c.stmt)
			}
			if !c.ok && err != nil && !errors.Is(err, ErrInvalid) {
				t.Errorf("singleStatement(%q) = %v, want ErrInvalid", c.stmt, err)
			}
		})
	}
}

// TestQueryReadOnlyLeavesNoQueryOnlyConnectionInThePool pins the discard: the
// pool holds one connection at most, so a write after a read lands on a fresh
// connection only if the read-only one left the pool.
func TestQueryReadOnlyLeavesNoQueryOnlyConnectionInThePool(t *testing.T) {
	d := directOpenTestDB(t)
	d.sqlDB.SetMaxOpenConns(1)
	d.sqlDB.SetMaxIdleConns(1)

	if err := d.QueryReadOnly(context.Background(), `SELECT 1`, noQueryRows); err != nil {
		t.Fatalf("QueryReadOnly: %v", err)
	}
	if err := d.KVPut("after-query", []byte(`1`)); err != nil {
		t.Fatalf("a write after a read-only query must succeed on a fresh connection: %v", err)
	}
}
