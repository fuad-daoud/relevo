package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/sanitize"
)

// dbUsage is what a bare `relevo db` prints: the verb only dispatches subcommands.
const dbUsage = "usage: relevo db query '<SQL>' [--json] [--limit N] [--timeout D] [--max-bytes N]\n" +
	"       relevo db sync <enable|disable|status|push|pull>\n" +
	"       relevo db rename-repo --from <url> --to <url> [--adopt-cwd <prefix>]... [--dry-run] [--json]\n" +
	"       relevo db relabel (--file <tsv> | --binding <id> --feature <label>) [--overwrite] [--dry-run] [--json]\n\n" +
	"One read-only statement: SELECT, WITH or a read-only PRAGMA. --limit caps\n" +
	"the rows printed (default 1000); --max-bytes caps the value bytes held\n" +
	"(default 16777216, 16 MiB, at most 67108864, 64 MiB); --timeout bounds the\n" +
	"open and the read (default and at most 10s).\n\n" +
	"sync: cloud sync was removed; every verb says so and changes nothing.\n\n" +
	"rename-repo folds the repo row of a renamed remote into the row of its new\n" +
	"URL, or renames it, and rewrites the tickets and records that name the old\n" +
	"owner/repo. --adopt-cwd P (repeatable) attaches repo-less bindings whose cwd\n" +
	"is P or beneath it. --dry-run prints the counts and writes nothing.\n\n" +
	"relabel sets the feature label of finished bindings by id, from a file of\n" +
	"<id><TAB><label> lines or from --binding with --feature. A binding that\n" +
	"already carries a different label is skipped unless --overwrite is given;\n" +
	"an unknown id refuses the whole batch. --dry-run lists what would change.\n"

// The db query bounds: a row cap and a byte cap that keep a broad SELECT from
// filling memory, and a deadline that ends a statement that would run on.
const (
	dbQueryDefaultLimit    = 1000
	dbQueryMaxTimeout      = 10 * time.Second
	dbQueryDefaultMaxBytes = 16 * 1024 * 1024
	dbQueryMaxBytesCeiling = 64 * 1024 * 1024
)

// errQueryLimitReached stops the read once the row cap or the byte cap is hit;
// cmdDBQuery treats it as truncation, not a failure.
var errQueryLimitReached = errors.New("db query: row limit reached")

// dbQueryRead is the read cmdDBQuery runs; a var so a test can prove the deadline
// ends the command even when the engine ignores ctx.
var dbQueryRead = func(ctx context.Context, d *db.DB, stmt string, onRow func([]string, []any) error) error {
	return d.QueryReadOnly(ctx, stmt, onRow)
}

// dbQueryOut is where db query prints its rows, resolved to os.Stdout at call
// time when nil; a seam so a test can capture the print.
var dbQueryOut io.Writer

// dbFlagSet declares the flags `relevo db`'s subcommands take. The verb itself
// parses none, but the registry lists the flags a caller reaches through it, so
// the installer declares exactly those.
func dbFlagSet(fs *flag.FlagSet) {
	dbQueryFlagSet(fs)
	dbRenameRepoOwnFlags(fs)
	dbRelabelOwnFlags(fs)
}

// dbQueryFlagValues holds the pointers db query parses into.
type dbQueryFlagValues struct {
	asJSON   *bool
	limit    *int
	timeout  *time.Duration
	maxBytes *int
}

func dbQueryFlagSet(fs *flag.FlagSet) *dbQueryFlagValues {
	v := &dbQueryFlagValues{}
	v.asJSON = fs.Bool("json", false, "print the rows as a JSON document")
	v.limit = fs.Int("limit", dbQueryDefaultLimit, "print at most this many rows")
	v.timeout = fs.Duration("timeout", dbQueryMaxTimeout, "bound the open and the read")
	v.maxBytes = fs.Int("max-bytes", dbQueryDefaultMaxBytes, "print at most this many value bytes")
	return v
}

// cmdDB dispatches `relevo db`'s subcommands; a bare call prints the usage line.
func cmdDB(args []string) error {
	switch {
	case len(args) > 0 && args[0] == "query":
		return cmdDBQuery(args[1:])
	case len(args) > 0 && args[0] == "sync":
		return cmdDBSync(args[1:])
	case len(args) > 0 && args[0] == "rename-repo":
		return cmdDBRenameRepo(args[1:])
	case len(args) > 0 && args[0] == "relabel":
		return cmdDBRelabel(args[1:])
	}
	fmt.Fprint(os.Stderr, dbUsage)
	return errUsagePrinted
}

// cmdDBQuery runs one read-only SQL statement and prints its rows: a table by
// default, the columns/rows document under --json.
func cmdDBQuery(args []string) error {
	fs := flag.NewFlagSet("db query", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	v := dbQueryFlagSet(fs)
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	positional := fs.Args()
	if len(positional) != 1 {
		return fail(codeUsage, "relevo db query wants exactly one SQL statement, got %d arguments", len(positional))
	}
	if err := checkDBQueryBounds(*v.limit, *v.timeout, *v.maxBytes); err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), *v.timeout)
	defer cancel()

	d, err := openDBQuery()
	if err != nil {
		return err
	}
	closed := false
	defer func() {
		if !closed {
			_ = d.Close()
		}
	}()

	columns, rows, rowsCut, bytesCut, err := readDBQueryRows(ctx, d, positional[0], *v.limit, *v.maxBytes, *v.timeout)
	if err != nil {
		return err
	}

	// Release the file before the rows go out: a stalled stdout must not keep
	// relevo.db open through the print.
	_ = d.Close()
	closed = true

	if rowsCut {
		fmt.Fprintf(os.Stderr, "truncated at %d rows (raise --limit)\n", *v.limit)
	}
	if bytesCut {
		fmt.Fprintf(os.Stderr, "truncated at %d bytes (raise --max-bytes)\n", *v.maxBytes)
	}

	out := dbQueryOut
	if out == nil {
		out = os.Stdout
	}
	if *v.asJSON {
		return writeDBQueryJSON(out, columns, rows)
	}
	return writeDBQueryTable(out, columns, rows)
}

// readDBQueryRows runs the statement and collects its rows up to the row cap
// and the byte cap; hitting either is truncation, not a failure. A read that
// fails, or a deadline that passes first, is the mapped refusal.
func readDBQueryRows(ctx context.Context, d *db.DB, stmt string, limit, maxBytes int, timeout time.Duration) (columns []string, rows [][]any, rowsCut, bytesCut bool, err error) {
	var bytesHeld int
	onRow := func(cols []string, values []any) error {
		columns = cols
		if len(rows) >= limit {
			// One extra row proves another follows, so the cut is real.
			rowsCut = true
			return errQueryLimitReached
		}
		add := dbQueryRowBytes(values)
		if bytesHeld+add > maxBytes {
			// The row that would pass the budget is not appended at all.
			bytesCut = true
			return errQueryLimitReached
		}
		bytesHeld += add
		rows = append(rows, values)
		return nil
	}

	// The read runs on its own goroutine so the deadline ends the command even
	// while the engine is inside one step, where it does not look at ctx. main's
	// os.Exit then ends the process, and the abandoned read with it.
	readErr := make(chan error, 1)
	go func() { readErr <- dbQueryRead(ctx, d, stmt, onRow) }()

	select {
	case rerr := <-readErr:
		if rerr != nil && !errors.Is(rerr, errQueryLimitReached) {
			if ctx.Err() != nil {
				return nil, nil, false, false, dbQueryTimeout(timeout)
			}
			return nil, nil, false, false, classifyDBQuery(rerr)
		}
	case <-ctx.Done():
		return nil, nil, false, false, dbQueryTimeout(timeout)
	}
	return columns, rows, rowsCut, bytesCut, nil
}

// checkDBQueryBounds refuses a limit or byte cap below one and a timeout that
// is not positive or exceeds dbQueryMaxTimeout: an open read keeps SQLite from
// folding the write-ahead log back, so the file grows for as long as one lasts.
func checkDBQueryBounds(limit int, timeout time.Duration, maxBytes int) error {
	switch {
	case limit < 1:
		return fail(codeUsage, "relevo db query --limit must be at least 1, got %d", limit)
	case maxBytes < 1:
		return fail(codeUsage, "relevo db query --max-bytes must be at least 1, got %d", maxBytes)
	case maxBytes > dbQueryMaxBytesCeiling:
		return fail(codeUsage, "relevo db query --max-bytes must be at most %d, got %d", dbQueryMaxBytesCeiling, maxBytes)
	case timeout <= 0:
		return fail(codeUsage, "relevo db query --timeout must be positive, got %s", timeout)
	case timeout > dbQueryMaxTimeout:
		return fail(codeUsage, "relevo db query --timeout must be at most %s, got %s", dbQueryMaxTimeout, timeout)
	}
	return nil
}

// dbQueryRowBytes is one row's weight against --max-bytes: the length of every
// blob and string, and a small constant for the rest.
func dbQueryRowBytes(values []any) int {
	const otherValueBytes = 8
	n := 0
	for _, value := range values {
		switch t := value.(type) {
		case []byte:
			n += len(t)
		case string:
			n += len(t)
		default:
			n += otherValueBytes
		}
	}
	return n
}

// dbQueryTimeout is the refusal a passed deadline produces: the statement did
// not finish in time.
func dbQueryTimeout(timeout time.Duration) error {
	return fail(codeRefused, "relevo db query: the statement did not finish within %s", timeout)
}

// classifyDBQuery maps the read-only seam's failure to the frame's codes: a
// query argument that is not one statement is a usage error, and anything the
// seam or the engine refused is refused with the engine's own message.
func classifyDBQuery(err error) error {
	if errors.Is(err, db.ErrNotOneStatement) || errors.Is(err, db.ErrPragmaNotReadOnly) {
		return failNext(codeUsage, "relevo help", "%v", err)
	}
	return failWrap(codeRefused, err, "%v", err)
}

// openDBQuery opens relevo.db and the machine-local file beside it read-only. It
// creates nothing and starts no daemon.
func openDBQuery() (*db.DB, error) {
	path := machineDBPath()
	if path == "" {
		return nil, fail(codeRefused, "no state root: set XDG_STATE_HOME or HOME")
	}
	if !fileExists(path) {
		return nil, fail(codeRefused, "no relevo.db at %s", path)
	}
	d, err := openReadOnlyDB(path, db.Options{})
	if err != nil {
		return nil, failWrap(codeInternal, err, "open %s", path)
	}
	return d, nil
}

// dbQueryDoc is the --json shape: the statement's columns and one array of
// values per row, in the order the engine returned them.
type dbQueryDoc struct {
	Columns []string `json:"columns"`
	Rows    [][]any  `json:"rows"`
}

// writeDBQueryJSON prints the document, with empty arrays rather than nulls for
// a statement that returned no rows.
func writeDBQueryJSON(w io.Writer, columns []string, rows [][]any) error {
	if columns == nil {
		columns = []string{}
	}
	if rows == nil {
		rows = [][]any{}
	}
	return json.NewEncoder(w).Encode(dbQueryDoc{Columns: columns, Rows: rows})
}

// writeDBQueryTable prints one tabwriter row per record, the header first. Every
// cell is sanitised: a value or a column name in relevo.db is untrusted text,
// and a raw ESC would let it manipulate the terminal. --json stays the machine
// form and is not sanitised.
func writeDBQueryTable(w io.Writer, columns []string, rows [][]any) error {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	if len(columns) > 0 {
		header := make([]string, len(columns))
		for i, column := range columns {
			header[i] = sanitize.Text(column)
		}
		if _, err := fmt.Fprintln(tw, strings.Join(header, "\t")); err != nil {
			return fmt.Errorf("write db query table: %w", err)
		}
	}
	for _, row := range rows {
		cells := make([]string, len(row))
		for i, value := range row {
			cells[i] = sanitize.Text(formatDBQueryValue(value))
		}
		if _, err := fmt.Fprintln(tw, strings.Join(cells, "\t")); err != nil {
			return fmt.Errorf("write db query table: %w", err)
		}
	}
	return tw.Flush()
}

// formatDBQueryValue renders one table cell: NULL for a nil, a byte count for a
// blob, and the value's own text otherwise.
func formatDBQueryValue(value any) string {
	switch v := value.(type) {
	case nil:
		return "NULL"
	case []byte:
		return fmt.Sprintf("<blob %d bytes>", len(v))
	default:
		return fmt.Sprint(v)
	}
}
