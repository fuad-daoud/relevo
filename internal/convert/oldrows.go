package convert

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// errOldValue reports a stored value that is not what its column holds.
var errOldValue = errors.New("unexpected value in the old database")

// oldRow is one row of an old table with every column of it. A cell is nil,
// int64, float64, string or []byte, as the file stores it: text is handed out
// byte for byte, invalid UTF-8 included.
type oldRow struct {
	table *oldTable
	cells []any
	// file and rowid say where it is. A row out of a document has neither.
	file  *oldFile
	rowid int64
}

// leftOut stands for a cell that light did not keep.
type leftOut struct{}

// light is the row without the texts of an event that can be long. All logs together can
// be larger than the memory of a small server, so only one binding's are held whole.
func (r oldRow) light() oldRow {
	r.cells = slices.Clone(r.cells)
	for _, col := range []string{"entry_json", "note"} {
		if i := r.table.index(col); i >= 0 {
			r.cells[i] = leftOut{}
		}
	}
	return r
}

// beforeALog is called before the texts of one more log are read. A test measures there
// what of the logs before it is still held: nothing outside a loop over the bindings could
// see that.
var beforeALog = func() {}

// whole reads light rows again. Each was picked out of both files before, so its place
// in its file is all that is asked for.
func whole(ctx context.Context, rows []oldRow) ([]oldRow, error) {
	beforeALog()
	again := map[*oldFile]*sql.Stmt{}
	defer func() {
		for _, stmt := range again {
			_ = stmt.Close() // it was only read
		}
	}()
	out := make([]oldRow, len(rows))
	for i, row := range rows {
		stmt := again[row.file]
		if stmt == nil {
			var err error
			if stmt, err = row.file.pool.PrepareContext(ctx, selectOld(row.table)+" WHERE rowid = ?"); err != nil {
				return nil, fmt.Errorf("read %s of %s: %w", row.table.name, row.file.path, err)
			}
			again[row.file] = stmt
		}
		var err error
		if out[i], err = scanOld(row.table, stmt.QueryRowContext(ctx, row.rowid)); err != nil {
			return nil, fmt.Errorf("read %s %s of %s again: %w", row.table.name, row.keyText(), row.file.path, err)
		}
		out[i].file = row.file
	}
	return out, nil
}

// oldRepeat is a key both files hold. Its row was handed out once.
type oldRepeat struct {
	Table, Key string
	// Differs says the two rows were not equal, and Lost is then the one that
	// was not handed out.
	Differs bool
	Lost    oldRow
}

// oldCount says where the rows of one table came from. What was handed out is
// always Shared + Local + Documents - len(Repeats) - Dropped.
type oldCount struct {
	Shared, Local int
	// Documents counts rows read out of a kv document that v0.27.3 had not
	// moved into the table yet.
	Documents int
	// Dropped counts rows left out because nothing reads them any more. One
	// both files hold is dropped once and a repeat once.
	Dropped int
	Repeats []oldRepeat
}

// each hands every row of table to fn, from both files, in the order each file
// got them. Where both hold one key, the table's scope picks the row. Rows
// nothing reads any more are only counted.
func (r *oldReader) each(ctx context.Context, table string, fn func(oldRow) error) (oldCount, error) {
	t, err := oldTableNamed(table)
	if err != nil {
		return oldCount{}, err
	}
	var count oldCount
	for _, f := range r.files() {
		other, err := r.twins(ctx, t, f)
		if err != nil {
			return oldCount{}, err
		}
		n, err := eachIn(ctx, f, t, func(row oldRow) error {
			repeat, err := other.repeat(ctx, row, f == r.local)
			if err != nil {
				return err
			}
			if repeat != nil {
				count.Repeats = append(count.Repeats, *repeat)
				return nil
			}
			if name, ok := row.cell(t.key[0]).(string); ok && slices.Contains(t.unread, name) {
				count.Dropped++
				return nil
			}
			return fn(row)
		})
		other.close()
		if err != nil {
			return oldCount{}, err
		}
		if f == r.local {
			count.Local = n
		} else {
			count.Shared = n
		}
	}
	if err := r.eachInDocuments(ctx, t, &count, fn); err != nil {
		return oldCount{}, err
	}
	r.counts[table] = count
	return count, nil
}

func eachIn(ctx context.Context, f *oldFile, t *oldTable, fn func(oldRow) error) (n int, err error) {
	rows, err := f.pool.QueryContext(ctx, selectOld(t)+" ORDER BY rowid")
	if err != nil {
		return 0, fmt.Errorf("read %s of %s: %w", t.name, f.path, err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		row, err := scanOld(t, rows)
		if err != nil {
			return n, fmt.Errorf("read %s of %s: %w", t.name, f.path, err)
		}
		n++
		row.file = f
		if err := fn(row); err != nil {
			return n, err
		}
	}
	if err := rows.Err(); err != nil {
		return n, fmt.Errorf("read %s of %s: %w", t.name, f.path, err)
	}
	return n, nil
}

func selectOld(t *oldTable) string {
	return `SELECT rowid, "` + strings.Join(t.cols, `", "`) + `" FROM "` + t.name + `"`
}

func scanOld(t *oldTable, s interface{ Scan(...any) error }) (oldRow, error) {
	row := oldRow{table: t, cells: make([]any, len(t.cols))}
	into := []any{&row.rowid}
	for i := range row.cells {
		into = append(into, &row.cells[i])
	}
	if err := s.Scan(into...); err != nil {
		return oldRow{}, err
	}
	for i, v := range row.cells {
		col := t.cols[i]
		b, ok := v.([]byte)
		switch {
		case ok && !slices.Contains(t.blobs, col) && t.codecs[col] == "":
			// SQLite keeps a text that was bound as bytes as a blob.
			row.cells[i] = string(b)
		case ok && b == nil:
			// The driver gives a blob of no bytes back as a nil slice, and would
			// store that slice as NULL again.
			row.cells[i] = []byte{}
		}
	}
	return row, nil
}

// twinFinder looks a row's key up in the other file. Its stmt is nil when no
// key there can be the same thing as a key here.
type twinFinder struct {
	stmt *sql.Stmt
	path string
}

func (r *oldReader) twins(ctx context.Context, t *oldTable, f *oldFile) (twinFinder, error) {
	if r.local == nil || t.scope == scopeEach {
		return twinFinder{}, nil
	}
	other := r.local
	if f == r.local {
		other = r.shared
	}
	// Most tables are empty in one of the files, and a lookup per row of a
	// large one is then all for nothing.
	var any bool
	if err := other.pool.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM "`+t.name+`")`).Scan(&any); err != nil {
		return twinFinder{}, fmt.Errorf("read %s of %s: %w", t.name, other.path, err)
	}
	if !any {
		return twinFinder{}, nil
	}
	// IS and not =, because a text primary key may be NULL.
	stmt, err := other.pool.PrepareContext(ctx, selectOld(t)+` WHERE "`+strings.Join(t.key, `" IS ? AND "`)+`" IS ?`)
	if err != nil {
		return twinFinder{}, fmt.Errorf("read %s of %s: %w", t.name, other.path, err)
	}
	return twinFinder{stmt: stmt, path: other.path}, nil
}

// repeat reports row when the other file's row for its key stands in its place.
func (w twinFinder) repeat(ctx context.Context, row oldRow, local bool) (*oldRepeat, error) {
	if w.stmt == nil {
		return nil, nil
	}
	key := make([]any, len(row.table.key))
	for i, col := range row.table.key {
		key[i] = row.cell(col)
	}
	twin, err := scanOld(row.table, w.stmt.QueryRowContext(ctx, key...))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s of %s: %w", row.table.name, w.path, err)
	}
	shared, mine := row, twin
	if local {
		shared, mine = twin, row
	}
	localStands, err := localStands(shared, mine)
	if err != nil {
		return nil, err
	}
	if localStands == local {
		return nil, nil
	}
	repeat := &oldRepeat{Table: row.table.name, Key: row.keyText()}
	for i := range row.cells {
		if !sameCell(row.cells[i], twin.cells[i]) {
			repeat.Differs, repeat.Lost = true, row
		}
	}
	return repeat, nil
}

func (w twinFinder) close() {
	if w.stmt != nil {
		_ = w.stmt.Close()
	}
}

// localStands decides between the two files' rows for one key. It is asked
// once from each file and must answer alike, or a row would come twice or not
// at all.
func localStands(shared, local oldRow) (bool, error) {
	switch shared.table.scope {
	case scopeLocal:
		return true, nil
	case scopeVersion:
		s, l := cellReader{row: shared}, cellReader{row: local}
		stands := l.integer("version") >= s.integer("version")
		return stands, errors.Join(s.err, l.err)
	case scopeStamp:
		s, l := cellReader{row: shared}, cellReader{row: local}
		was, now := s.stamp("stamp"), l.stamp("stamp")
		if was == now && shared.table.index("origin") >= 0 {
			// Two machines can issue one stamp; the old version then takes the
			// higher origin.
			return l.text("origin") >= s.text("origin"), errors.Join(s.err, l.err)
		}
		return now >= was, errors.Join(s.err, l.err)
	default:
		return false, nil
	}
}

// cell panics on a column the table does not have, and on one the row was read without:
// the names are this package's own, so it is a mistake in the code and never in the data.
func (r oldRow) cell(col string) any {
	i := r.table.index(col)
	if i < 0 {
		panic("convert: no column " + r.table.name + "." + col)
	}
	if _, ok := r.cells[i].(leftOut); ok {
		panic("convert: " + r.table.name + "." + col + " was left out")
	}
	return r.cells[i]
}

// keyText names the row in a report. A key is never a secret's value.
func (r oldRow) keyText() string {
	key := make([]any, len(r.table.key))
	for i, col := range r.table.key {
		key[i] = r.cell(col)
		if b, ok := key[i].([]byte); ok {
			key[i] = string(b)
		}
	}
	// Text, numbers and nil always encode.
	text, _ := json.Marshal(key)
	return string(text)
}

// machineOf is the installation a row belongs to: the one writing it now, else
// the one that made it, else this one. Only a table whose rows say so may be
// asked: the rows of the others belong to their parent's machine.
func (r *oldReader) machineOf(row oldRow) string {
	if row.table.index("origin") < 0 {
		panic("convert: rows of " + row.table.name + " name no machine")
	}
	for _, col := range []string{"writer", "origin"} {
		if i := row.table.index(col); i >= 0 {
			if id, _ := row.cells[i].(string); id != "" {
				return id
			}
		}
	}
	return r.self
}

// oldBody is a column that may be compressed, as stored, so a frame can be
// kept instead of being made again.
type oldBody struct {
	Stored []byte
	Zstd   bool
}

func (b oldBody) plain() ([]byte, error) {
	if b.Zstd {
		return decodeColumn(b.Stored, codecZstd)
	}
	return b.Stored, nil
}

// body reads a column that has a codec column beside it.
func (r oldRow) body(col string) (oldBody, error) {
	codec, ok := r.table.codecs[col]
	if !ok {
		panic("convert: no codec for " + r.table.name + "." + col)
	}
	c := cellReader{row: r}
	stored, kind := c.bytes(col), c.integer(codec)
	if c.err != nil {
		return oldBody{}, c.err
	}
	if kind != codecPlain && kind != codecZstd {
		return oldBody{}, fmt.Errorf("%s %s: %s %d: %w", r.table.name, r.keyText(), codec, kind, errOldCodec)
	}
	return oldBody{Stored: stored, Zstd: kind == codecZstd}, nil
}

// cellReader reads a row's cells as the types its columns hold, and keeps the
// first that is something else.
type cellReader struct {
	row oldRow
	err error
}

func (c *cellReader) fail(col string) {
	if c.err == nil {
		c.err = fmt.Errorf("%s %s: %s holds %T: %w", c.row.table.name, c.row.keyText(), col, c.row.cell(col), errOldValue)
	}
}

func (c *cellReader) text(col string) string {
	// A document or an entry can be long, so a text is not copied.
	if v, ok := c.row.cell(col).(string); ok {
		return v
	}
	return string(c.bytes(col))
}

// optional is text with NULL as "".
func (c *cellReader) optional(col string) string {
	if c.row.cell(col) == nil {
		return ""
	}
	return c.text(col)
}

func (c *cellReader) bytes(col string) []byte {
	switch v := c.row.cell(col).(type) {
	case string:
		return []byte(v)
	case []byte:
		return v
	}
	c.fail(col)
	return nil
}

func (c *cellReader) integer(col string) int64 {
	v, ok := c.row.cell(col).(int64)
	if !ok {
		c.fail(col)
	}
	return v
}

// stamp reads a hybrid clock value. They are decimal text of no fixed width,
// so comparing them as text would put 9 after 10.
func (c *cellReader) stamp(col string) uint64 {
	v, err := strconv.ParseUint(c.text(col), 10, 64)
	if err != nil {
		c.fail(col)
	}
	return v
}

// sameCell compares two cells by value: the same bytes are equal whether a
// file stores them as text or as a blob, and the same number however written.
func sameCell(a, b any) bool {
	if a == nil || b == nil {
		return a == b
	}
	x, xNumber := cellText(a)
	y, yNumber := cellText(b)
	if bytes.Equal(x, y) {
		return true
	}
	return (xNumber || yNumber) && sameNumber(string(x), string(y))
}

func cellText(v any) (text []byte, number bool) {
	switch v := v.(type) {
	case string:
		return []byte(v), false
	case []byte:
		return v, false
	case int64:
		return strconv.AppendInt(nil, v, 10), true
	case float64:
		return strconv.AppendFloat(nil, v, 'g', -1, 64), true
	}
	return fmt.Append(nil, v), false
}
