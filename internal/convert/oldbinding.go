package convert

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
)

// oldRecord is a live binding: a binding_record row and its log.
type oldRecord struct {
	ID, Machine, Owner, Name, CreatedAt string
	Row                                 oldRow
	// Events is the log in its own order, without what the entries say until wholeLogs
	// reads them. Its numbers start at 1.
	Events []oldEvent
}

// oldHistory is the copy of a binding the history queries read: a binding row,
// its events and the numbers of its rounds. Its id says nothing about the
// record it was copied from.
type oldHistory struct {
	ID, Machine, Name, CreatedAt string
	Row                          oldRow
	// Events is the copied log in its own order, as a record's. Its numbers start at 0.
	Events []oldEvent
	Rounds []int
}

// oldEvent is one entry of either log. Entry is the JSON log entry as stored, and empty
// while Row is light.
type oldEvent struct {
	Seq, Round          int
	TS, Kind, Direction string
	Entry               string
	Row                 oldRow
}

// oldOrphan is a row whose parent is gone. The old engine did not always
// carry a delete through to the children.
type oldOrphan struct{ Table, Key, Parent string }

// oldBindings is every binding of both old databases with its log, not yet
// told which record and which history are one.
type oldBindings struct {
	Records   []oldRecord
	Histories []oldHistory
	Orphans   []oldOrphan
}

func (r *oldReader) bindings(ctx context.Context) (oldBindings, error) {
	var out oldBindings
	if err := r.readRecords(ctx, &out); err != nil {
		return oldBindings{}, err
	}
	if err := r.readHistories(ctx, &out); err != nil {
		return oldBindings{}, err
	}
	return out, nil
}

func (r *oldReader) readRecords(ctx context.Context, out *oldBindings) error {
	at := map[string]int{}
	if _, err := r.each(ctx, "binding_record", func(row oldRow) error {
		c := cellReader{row: row}
		rec := oldRecord{ID: c.text("id"), Machine: r.machineOf(row), Owner: c.text("owner"),
			Name: c.text("name"), CreatedAt: c.text("created_at"), Row: row}
		at[rec.ID] = len(out.Records)
		out.Records = append(out.Records, rec)
		return c.err
	}); err != nil {
		return err
	}
	if _, err := r.each(ctx, "binding_event", func(row oldRow) error {
		c := cellReader{row: row}
		parent, e := c.text("record_id"), readEvent(&c)
		e.Round = int(c.integer("round"))
		if i, ok := at[parent]; ok {
			out.Records[i].Events = append(out.Records[i].Events, e.light())
		} else {
			out.Orphans = append(out.Orphans, oldOrphan{Table: "binding_event", Key: row.keyText(), Parent: parent})
		}
		return c.err
	}); err != nil {
		return err
	}
	for i := range out.Records {
		sortBySeq(out.Records[i].Events)
	}
	return nil
}

func (r *oldReader) readHistories(ctx context.Context, out *oldBindings) error {
	at := map[string]int{}
	if _, err := r.each(ctx, "binding", func(row oldRow) error {
		c := cellReader{row: row}
		h := oldHistory{ID: c.text("id"), Machine: r.machineOf(row), Name: c.text("name"), CreatedAt: c.text("created_at"), Row: row}
		at[h.ID] = len(out.Histories)
		out.Histories = append(out.Histories, h)
		return c.err
	}); err != nil {
		return err
	}
	numbers := map[string]int{}
	if _, err := r.each(ctx, "round", func(row oldRow) error {
		c := cellReader{row: row}
		parent, number := c.text("binding_id"), int(c.integer("number"))
		numbers[c.text("id")] = number
		if i, ok := at[parent]; ok {
			out.Histories[i].Rounds = append(out.Histories[i].Rounds, number)
		} else {
			out.Orphans = append(out.Orphans, oldOrphan{Table: "round", Key: row.keyText(), Parent: parent})
		}
		return c.err
	}); err != nil {
		return err
	}
	if _, err := r.each(ctx, "event", func(row oldRow) error {
		c := cellReader{row: row}
		parent, e := c.text("binding_id"), readEvent(&c)
		e.Round = historyRound(e.Entry, numbers[c.optional("round_id")])
		if i, ok := at[parent]; ok {
			out.Histories[i].Events = append(out.Histories[i].Events, e.light())
		} else {
			out.Orphans = append(out.Orphans, oldOrphan{Table: "event", Key: row.keyText(), Parent: parent})
		}
		return c.err
	}); err != nil {
		return err
	}
	for i := range out.Histories {
		sortBySeq(out.Histories[i].Events)
		slices.Sort(out.Histories[i].Rounds)
	}
	return nil
}

func readEvent(c *cellReader) oldEvent {
	return oldEvent{Seq: int(c.integer("seq")), TS: c.text("ts"), Kind: c.text("kind"),
		Direction: c.text("direction"), Entry: c.text("entry_json"), Row: c.row}
}

func (e oldEvent) light() oldEvent {
	e.Entry, e.Row = "", e.Row.light()
	return e
}

// wholeEvents reads what the entries of light events say.
func wholeEvents(ctx context.Context, events []oldEvent) ([]oldEvent, error) {
	rows := make([]oldRow, len(events))
	for i, e := range events {
		rows[i] = e.Row
	}
	rows, err := whole(ctx, rows)
	if err != nil {
		return nil, err
	}
	out := slices.Clone(events)
	for i, row := range rows {
		c := cellReader{row: row}
		if out[i].Row, out[i].Entry = row, c.text("entry_json"); c.err != nil {
			return nil, c.err
		}
	}
	return out, nil
}

// historyRound is the round of a history event. The row only links the round's
// own row, and not even that when there is none, so the entry is asked first;
// linked stands in for an entry that cannot be read.
func historyRound(entry string, linked int) int {
	var e struct {
		Round *int `json:"round"`
	}
	if json.Unmarshal([]byte(entry), &e) != nil || e.Round == nil {
		return linked
	}
	return *e.Round
}

func sortBySeq(events []oldEvent) {
	slices.SortStableFunc(events, func(a, b oldEvent) int { return a.Seq - b.Seq })
}

// instant is a stored time as a comparable text. The old version wrote every
// time column to the millisecond, so nothing finer tells two apart. A text
// that is no time equals only itself.
func instant(text string) string {
	t, err := time.Parse(time.RFC3339Nano, text)
	if err != nil {
		return "text " + text
	}
	return fmt.Sprint(t.UnixMilli())
}

// laterOf returns the later of two stored times; an empty one is no time.
func laterOf(a, b string) string {
	x, errX := time.Parse(time.RFC3339Nano, a)
	y, errY := time.Parse(time.RFC3339Nano, b)
	if errX != nil && (errY == nil || a == "") || errX == nil && errY == nil && y.After(x) {
		return b
	}
	return a
}

// historyFields pairs each history column with where a record says the same:
// a column of binding_record, or a path into its JSON. A renamed key has its
// old spelling after it, read when the new one is absent.
var historyFields = map[string]struct {
	column string
	paths  []string
	// unset is what the history says where the record says nothing.
	unset string
}{
	"name":              {column: "name"},
	"cwd":               {column: "cwd"},
	"created_at":        {column: "created_at"},
	"final_state":       {column: "state"},
	"archived_at":       {column: "archived_at"},
	"origin":            {column: "origin"},
	"writer":            {column: "writer"},
	"mastermind_id":     {paths: []string{"planner_id"}},
	"feature":           {paths: []string{"feature"}},
	"ticket":            {paths: []string{"ticket"}},
	"forked_from_round": {paths: []string{"forked_at_round"}},
	"worktree":          {paths: []string{"worktree"}},
	"branch":            {paths: []string{"branch"}},
	"base_commit":       {paths: []string{"base"}},
	"tier":              {paths: []string{"tier"}},
	"gate":              {paths: []string{"gate"}},
	"builder_mode":      {paths: []string{"runner.mode", "builder.mode"}, unset: "pane"},
	"server":            {paths: []string{"runner.server", "builder.server"}},
}

// historyOnly is what a matched history row says that its record does not: every
// column that differs there, and every one that holds something the record has
// no place for.
func historyOnly(h, rec oldRow) (map[string]any, error) {
	c := cellReader{row: rec}
	doc, err := parseJSON(c.text("record_json"))
	if err == nil {
		err = c.err
	}
	if err != nil {
		return nil, fmt.Errorf("%s %s: record_json: %w: %w", rec.table.name, rec.keyText(), errOldValue, err)
	}
	only := map[string]any{}
	for i, col := range h.table.cols {
		said := h.cells[i]
		field, known := historyFields[col]
		if known && sameField(said, recordField(rec, doc, field.column, field.paths, field.unset)) || !known && said == nil {
			continue
		}
		only[col] = said
	}
	return only, nil
}

// sameField takes a NULL and an empty text as one: the history stores NULL
// where the record leaves a key out or keeps "".
func sameField(a, b any) bool {
	if a == "" {
		a = nil
	}
	if b == "" {
		b = nil
	}
	return sameCell(a, b)
}

func recordField(rec oldRow, doc any, column string, paths []string, unset string) any {
	if column != "" {
		return rec.cell(column)
	}
	for _, path := range paths {
		if v, ok := lookUp(doc, path); ok && v != "" {
			return v
		}
	}
	if unset != "" {
		return unset
	}
	return nil
}

// lookUp follows a dotted path into a document, and returns a number as its
// text, which sameCell compares with a number by value.
func lookUp(doc any, path string) (any, bool) {
	for part := range strings.SplitSeq(path, ".") {
		object, ok := doc.(map[string]any)
		if !ok {
			return nil, false
		}
		if doc, ok = object[part]; !ok {
			return nil, false
		}
	}
	if n, ok := doc.(json.Number); ok {
		return n.String(), true
	}
	return doc, true
}
