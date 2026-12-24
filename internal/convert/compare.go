package convert

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/fuad-daoud/relevo/internal/db"
)

// The comparison decides whether stores may be used, so it takes nothing from what
// built them: it has its own matching, its own rules and its own way to compare
// values, and shares with the build only the reader of the old files.
// TestTheComparisonSharesNothingWithTheBuild keeps it so.

// Difference is one thing the stores do not hold as the old files do. It names the
// row and the field and never a value, because a value can be a secret.
type Difference struct {
	// Table is the new table, or the old one for a row that went nowhere.
	Table string `json:"table"`
	Key   string `json:"key"`
	Field string `json:"field"`
	What  string `json:"what"`
}

func (d Difference) String() string {
	where := strings.TrimSpace(d.Table + " " + d.Key)
	if d.Field != "" {
		where += ": " + d.Field
	}
	return where + ": " + d.What
}

const (
	whatMissing  = "is missing"
	whatExtra    = "comes from nothing in the old data"
	whatOther    = "is not what the old data says"
	whatNoColumn = "no rule says what it must hold"
)

// comparer holds what the old files say and looks for it in the new ones.
type comparer struct {
	old             *oldReader
	dir, serve      string
	shared, private *sql.DB
	progress        func(string)
	// noting guards found: the files are compared by several at once, while the tables
	// are still read.
	noting sync.Mutex
	found  []Difference
	// dropped counts the old rows and fields that nothing keeps, by the same names
	// as the report: both must have seen the same.
	dropped map[string]int
	// weak is how many rounds had no old row to compare with.
	weak int
	// looked are the new tables that were compared.
	looked map[string]bool

	edits     map[string]edit
	tells     map[string]bool
	repos     map[string]repoRow
	dirs      map[string]repoRow // what each directory of this machine is of
	projects  map[string]bool    // the new ones
	sessionID map[string]string
	bySession map[[3]string]string
	bindings  map[string]newRow
	finished  map[string]bool     // the bindings without a record
	histories map[string][]oldRow // rounds by the history's id
	homes     map[string]home     // a history round's id to where it is now
	files     map[string]map[string]newRow
	// emptySections are those that were there and held nothing.
	emptySections []string
}

// newRow is a row of the new stores by its columns.
type newRow map[string]any

func (r newRow) text(col string) string { s, _ := r[col].(string); return s }

func (r newRow) number(col string) int { n, _ := r[col].(int64); return int(n) }

// Compare reads the old files again, and the stores in dir with handles of its own,
// and returns everything the stores do not hold as the old files do. No difference
// is the only result that allows to use the stores.
func Compare(ctx context.Context, old *oldReader, dir, serveRoot string) ([]Difference, error) {
	found, _, err := compareAll(ctx, old, dir, serveRoot, func(string) {})
	return found, err
}

// compareInto is Compare, which also holds the report to what it counted itself.
func compareInto(ctx context.Context, old *oldReader, dir, serveRoot string, progress func(string), rep *Report) ([]Difference, error) {
	found, c, err := compareAll(ctx, old, dir, serveRoot, progress)
	if err != nil {
		return nil, err
	}
	for _, rule := range slices.Sorted(maps.Keys(c.dropped)) {
		if rep.Dropped[rule] != c.dropped[rule] {
			found = append(found, Difference{Table: "report", Key: rule, What: "not as many were dropped as the report says"})
		}
	}
	for _, rule := range slices.Sorted(maps.Keys(rep.Dropped)) {
		if _, ok := c.dropped[rule]; !ok {
			found = append(found, Difference{Table: "report", Key: rule, What: "no rule drops this"})
		}
	}
	if c.weak > 0 {
		rep.Counts["rounds that only their binding's log could be compared with"] = c.weak
	}
	return found, nil
}

func compareAll(ctx context.Context, old *oldReader, dir, serveRoot string, progress func(string)) ([]Difference, *comparer, error) {
	c := &comparer{old: old, dir: dir, serve: serveRoot, progress: progress, dropped: map[string]int{}, looked: map[string]bool{}}
	var err error
	if c.shared, err = db.OpenRaw(db.SharedPath(dir)); err != nil {
		return nil, nil, fmt.Errorf("compare: %w", err)
	}
	defer func() { _ = c.shared.Close() }() // it was only read
	if c.private, err = db.OpenRaw(db.PrivatePath(dir)); err != nil {
		return nil, nil, fmt.Errorf("compare: %w", err)
	}
	defer func() { _ = c.private.Close() }()
	for _, part := range []func(context.Context) error{
		c.soundFiles, c.readOwn, c.compareProjects, c.compareSessions, c.compareInstallations, c.compareLists, c.compareBindings,
		c.compareFiles, c.compareChains, c.compareSettings, c.compareLimits, c.comparePrivate, c.compareMeta,
		c.countOldRest, c.everyTable,
	} {
		if err := part(ctx); err != nil {
			return nil, nil, fmt.Errorf("compare: %w", err)
		}
	}
	return c.found, c, nil
}

func (c *comparer) differ(table, key, field, what string) {
	c.noting.Lock()
	defer c.noting.Unlock()
	c.found = append(c.found, Difference{table, key, field, what})
}

// soundFiles asks the engine whether the two files are whole and of this format.
func (c *comparer) soundFiles(ctx context.Context) error {
	for _, f := range []struct {
		name string
		pool *sql.DB
	}{{"shared.db", c.shared}, {"private.db", c.private}} {
		var format int
		if err := f.pool.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&format); err != nil {
			return err
		}
		if format != db.Format {
			c.differ(f.name, "", "user_version", whatOther)
		}
		var sound string
		if err := f.pool.QueryRowContext(ctx, `PRAGMA quick_check(1)`).Scan(&sound); err != nil {
			return err
		}
		if sound != "ok" {
			c.differ(f.name, "", "", "the file is damaged: "+sound)
		}
		broken, err := query(ctx, f.pool, `PRAGMA foreign_key_check`)
		if err != nil {
			return err
		}
		for _, row := range broken {
			c.differ(row.text("table"), fmt.Sprint("rowid ", row["rowid"]), "", "its "+row.text("parent")+" is missing")
		}
	}
	return nil
}

// everyTable fails for a table nobody compared, which a later schema may add.
func (c *comparer) everyTable(ctx context.Context) error {
	for _, pool := range []*sql.DB{c.shared, c.private} {
		tables, err := query(ctx, pool, `SELECT name FROM sqlite_schema WHERE type = 'table' AND name NOT LIKE 'sqlite_%'`)
		if err != nil {
			return err
		}
		for _, t := range tables {
			if !c.looked[t.text("name")] {
				c.differ(t.text("name"), "", "", whatNoColumn)
			}
		}
	}
	return nil
}

func query(ctx context.Context, pool *sql.DB, statement string, args ...any) ([]newRow, error) {
	var out []newRow
	err := queryEach(ctx, pool, func(r newRow) error { out = append(out, r); return nil }, statement, args...)
	return out, err
}

func queryEach(ctx context.Context, pool *sql.DB, fn func(newRow) error, statement string, args ...any) error {
	rows, err := pool.QueryContext(ctx, statement, args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	names, err := rows.Columns()
	if err != nil {
		return err
	}
	for rows.Next() {
		cells := make([]any, len(names))
		into := make([]any, len(names))
		for i := range cells {
			into[i] = &cells[i]
		}
		if err := rows.Scan(into...); err != nil {
			return err
		}
		row := make(newRow, len(names))
		for i, name := range names {
			row[name] = cells[i]
		}
		if err := fn(row); err != nil {
			return err
		}
	}
	return rows.Err()
}

// rule checks one cell where no single value is right.
type rule func(got any) bool

// expected are rows by their key, each by its columns. A column holds the value that
// must be there, or a rule.
type expected map[string]map[string]any

// add names a key that two old rows want. One of them would be lost.
func (c *comparer) add(want expected, table, key string, row map[string]any) {
	if _, ok := want[key]; ok {
		c.differ(table, key, "", "two old rows have this key")
		return
	}
	want[key] = row
}

// table compares every row and every column of a new table with what it must hold.
// Both directions count: a row or a column that nothing explains is as wrong as one
// that is missing.
func (c *comparer) table(ctx context.Context, pool *sql.DB, table string, key []string, want expected) error {
	c.looked[table] = true
	left := make(expected, len(want))
	for _, k := range slices.Sorted(maps.Keys(want)) {
		c.add(left, table, repairedKey(k), want[k])
	}
	if err := queryEach(ctx, pool, func(got newRow) error {
		k := repairedKey(keyOfRow(got, key))
		row, ok := left[k]
		if !ok {
			c.differ(table, k, "", whatExtra)
			return nil
		}
		delete(left, k)
		c.row(table, k, got, row)
		return nil
	}, `SELECT * FROM "`+table+`"`); err != nil {
		return err
	}
	for _, k := range slices.Sorted(maps.Keys(left)) {
		c.differ(table, k, "", whatMissing)
	}
	return nil
}

func (c *comparer) row(table, key string, got newRow, want map[string]any) {
	for _, col := range slices.Sorted(maps.Keys(got)) {
		w, ok := want[col]
		if !ok {
			c.differ(table, key, col, whatNoColumn)
			continue
		}
		if !holds(got[col], w) {
			c.differ(table, key, col, whatOther)
		}
	}
}

func holds(got, want any) bool {
	if check, ok := want.(rule); ok {
		return check(got)
	}
	return sameStored(got, want)
}

func keyOfRow(row newRow, key []string) string {
	parts := make([]string, len(key))
	for i, col := range key {
		parts[i] = fmt.Sprint(row[col])
	}
	return strings.Join(parts, " ")
}

// countOldRest counts the tables nothing is kept of, and fails for a table this
// comparison has no rule for.
func (c *comparer) countOldRest(ctx context.Context) error {
	gone := strings.Fields(`ingest_cursor schema_version sync_outbox shared_outbox shared_pending shared_export_state sync_import_mark
		sync_signed_from sync_epoch_cut sync_binding_term sync_writer_after sync_binding_left sync_fenced_change`)
	kept := strings.Fields(`installation repo mastermind binding round event artifact transcript binding_record binding_event round_file
		chains chain_member chain_event chain_check availability_event latency_sample secret session_consent config_import config_doc
		config_revision config_local config_meta config_write_stamp shared_applied kv`)
	for _, f := range c.old.files() {
		tables, err := query(ctx, f.pool, `SELECT name FROM sqlite_schema WHERE type = 'table'`)
		if err != nil {
			return err
		}
		for _, t := range tables {
			name := t.text("name")
			if slices.Contains(gone, name) {
				var n int
				if err := f.pool.QueryRowContext(ctx, `SELECT COUNT(*) FROM "`+name+`"`).Scan(&n); err != nil {
					return err
				}
				if n > 0 {
					c.dropped["table "+name] += n
				}
			} else if !slices.Contains(kept, name) && !slices.Contains(engineTables, name) {
				c.differ(name, "", "", "no rule says where this table goes")
			}
		}
	}
	for _, name := range kept {
		if n := c.old.counts[name].Dropped; n > 0 {
			c.dropped["rows of "+name+" that served cloud sync"] += n
		}
	}
	for _, name := range gone {
		if n := len(c.old.counts[name].Repeats); n > 0 {
			c.dropped["table "+name] -= n
		}
	}
	return nil
}

var errCompare = errors.New("the old data cannot be read as it was before")
