package convert

import (
	"context"
	"database/sql"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/fuad-daoud/relevo/internal/db"
)

// What a value was changed to because the store cannot hold it as it was. The
// comparison names each rule again and takes no other change.
const (
	changeText     = "texts with bytes that are no UTF-8, which became U+FFFD"
	changeNoTime   = "empty times, which became the year 1"
	changeFiner    = "times an event was handed over, cut to the millisecond as every column is"
	changeNote     = "reasons of a limit that named a secret or an account's directory"
	changeName     = "candidates without a name, which got the one they were shown by"
	changeLocal    = "fields that name things on this machine, taken out of the shared settings"
	changeSameName = "bindings and chains taken off the live list because a newer one has their name"
	changeNumber   = "events that have another number than the history gave them, which is kept beside"
	changeHash     = "files whose old row gave another hash than its contents have, kept with the contents as they are"
	changeMerged   = "rows of one repository or session, made one"
)

// values is one row by its columns.
type values map[string]any

// sink writes rows of one new database in one transaction at a time.
type sink struct {
	pool  *sql.DB
	tx    *sql.Tx
	rep   *Report
	stmts map[string]*sql.Stmt
}

func openSink(path string, rep *Report) (*sink, error) {
	pool, err := db.OpenRaw(path)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	return &sink{pool: pool, rep: rep}, nil
}

// group runs fn in one transaction.
func (s *sink) group(ctx context.Context, fn func() error) (err error) {
	if s.tx, err = s.pool.BeginTx(ctx, nil); err != nil {
		return fmt.Errorf("write the new stores: %w", err)
	}
	s.stmts = map[string]*sql.Stmt{}
	if err := fn(); err != nil {
		_ = s.tx.Rollback() // fn's error is the one to report
		return err
	}
	if err := s.tx.Commit(); err != nil {
		return fmt.Errorf("write the new stores: %w", err)
	}
	return nil
}

// put inserts one row. It never replaces one: two old rows that would become one by
// accident are an error that names them, and not a loss.
func (s *sink) put(ctx context.Context, table string, row values) error {
	if id, ok := row["id"]; ok && id == nil {
		// SQLite takes NULL as a key, and no other row could name this one.
		return fmt.Errorf("a row for %s has no id: %w", table, errOldValue)
	}
	cols := slices.Sorted(maps.Keys(row))
	key := table + " " + strings.Join(cols, " ")
	stmt, ok := s.stmts[key]
	if !ok {
		var err error
		stmt, err = s.tx.PrepareContext(ctx, `INSERT INTO "`+table+`" ("`+strings.Join(cols, `", "`)+`") VALUES (?`+
			strings.Repeat(", ?", len(cols)-1)+`)`)
		if err != nil {
			return fmt.Errorf("write %s: %w", table, err)
		}
		s.stmts[key] = stmt
	}
	args := make([]any, len(cols))
	for i, col := range cols {
		args[i] = s.storable(table, col, row)
	}
	if _, err := stmt.ExecContext(ctx, args...); err != nil {
		return fmt.Errorf("write %s %s: %w", table, nameOf(row), err)
	}
	return nil
}

// storable repairs a text. One that is stored as it came would be signed as another:
// the encoder rewrites such bytes.
func (s *sink) storable(table, col string, row values) any {
	text, ok := row[col].(string)
	if !ok || utf8.ValidString(text) {
		return row[col]
	}
	s.rep.Changed[changeText]++
	s.rep.note("%s %s: %s had bytes that are no UTF-8", table, nameOf(row), col)
	return strings.ToValidUTF8(text, "\uFFFD")
}

// nameOf names a row by the columns that are keys in the new schema.
func nameOf(row values) string {
	var parts []string
	for _, col := range []string{"id", "key", "binding_id", "chain_id", "common_dir", "scope", "subject", "harness_kind", "session_id", "number", "seq", "run", "rev", "name"} {
		if v, ok := row[col]; ok {
			parts = append(parts, strings.ToValidUTF8(fmt.Sprint(v), "\uFFFD"))
		}
	}
	return strings.Join(parts, " ")
}

const (
	newTime = "2006-01-02T15:04:05.000Z"
	noTime  = "0001-01-01T00:00:00.000Z"
)

// timed is an old time in the one form the stores read. The old columns were
// written to the millisecond in UTC, and rows from the first releases otherwise.
func (s *sink) timed(c *cellReader, col string) string {
	text := c.text(col)
	if text == "" {
		if c.err == nil {
			s.rep.Changed[changeNoTime]++
		}
		return noTime
	}
	at, err := time.Parse(time.RFC3339Nano, text)
	if err != nil {
		c.fail(col)
		return noTime
	}
	return at.UTC().Format(newTime)
}

// timedOrNull is timed for a column that may say there was no such time.
func (s *sink) timedOrNull(c *cellReader, col string) any {
	if c.optional(col) == "" {
		return nil
	}
	return s.timed(c, col)
}

// textOrNull is an optional text, where an empty one says the same as none.
func textOrNull(text string) any {
	if text == "" {
		return nil
	}
	return text
}

// raw is a cell for a column that takes it as it is. A text the old engine stored as
// a blob is a text again.
func raw(row oldRow, col string) any {
	if b, ok := row.cell(col).([]byte); ok {
		return string(b)
	}
	return row.cell(col)
}

func rawOf(row oldRow, cols ...string) values {
	out := values{}
	for _, col := range cols {
		out[col] = raw(row, col)
	}
	return out
}
