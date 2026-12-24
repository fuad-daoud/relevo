package convert

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// heldInColumns are the keys of an entry that its row says, and their columns.
var heldInColumns = []string{"path", "confirmed", "delivered_at", "route", "admitted_at"}

// historyColumns are the columns of a history's event that were filled from its
// entry.
var historyColumns = []string{"note", "path", "delivered_at", "confirmed", "late", "flagged", "flagged_by"}

// aside is an event's old_entry that is more than the history's entry alone.
type aside struct {
	Entry   json.RawMessage            `json:"entry"`
	Columns map[string]any             `json:"columns"`
	Live    map[string]json.RawMessage `json:"live"`
}

// kept is one new event with its old_entry taken apart.
type kept struct {
	row     newRow
	history string // the history's entry where it is its own, "" where it is the live one
	aside   aside
	live    *oldRow
	taken   bool
}

func (c *comparer) compareEvents(ctx context.Context, subjects []*subject, lives, histories logs) error {
	c.looked["event"] = true
	for _, s := range subjects {
		// One binding at a time, because all logs at once can be more than there is memory.
		live, err := whole(ctx, lives[s.id])
		if err != nil {
			return err
		}
		delete(lives, s.id)
		var history []oldRow
		if s.history != nil {
			id := cellOf(*s.history, "id")
			if history, err = whole(ctx, histories[id]); err != nil {
				return err
			}
			delete(histories, id)
		}
		// An event of no binding breaks a foreign key, which soundFiles reports.
		var events []*kept
		if err := queryEach(ctx, c.shared, func(got newRow) error { events = append(events, &kept{row: got}); return nil },
			`SELECT * FROM event WHERE binding_id = ? ORDER BY seq`, s.id); err != nil {
			return err
		}
		c.compareLog(s.id, events, live, history)
	}
	for _, left := range []struct {
		table string
		rows  logs
	}{{"binding_event", lives}, {"event", histories}} {
		for id := range left.rows {
			c.differ(left.table, id, "", "its events are in no binding")
		}
	}
	return nil
}

// compareLog compares one binding's events with its two old logs. The live log keeps
// its numbers. What only the history had follows it, in the order of time.
func (c *comparer) compareLog(id string, events []*kept, live, history []oldRow) {
	bySeq := map[int]oldRow{}
	last := 0
	for _, row := range live {
		n := int(row.cell("seq").(int64))
		bySeq[n] = row
		last = max(last, n)
	}
	var before newRow
	for _, e := range events {
		key := rowText(id, e.row["seq"])
		c.takeApart(e, key)
		if row, ok := bySeq[e.row.number("seq")]; ok {
			delete(bySeq, e.row.number("seq"))
			e.live = &row
			c.compareEntry(key, e, row)
		} else {
			if e.row.number("seq") != last+1 || before != nil && e.row.text("ts") < before.text("ts") {
				c.differ("event", key, "seq", "does not follow the event before it")
			}
			last, before = last+1, e.row
		}
	}
	for n := range bySeq {
		c.differ("event", rowText(id, n), "", whatMissing)
	}
	groups := map[string][]*kept{}
	for _, e := range events {
		k := fmt.Sprint(e.row["round"], " ", e.row["ts"], " ", e.row["kind"], " ", directionToday(e.row.text("direction")))
		groups[k] = append(groups[k], e)
	}
	for _, row := range history {
		k := entryKey(row, c.roundOfEntry(row))
		if !c.takeHistory(groups[k], row) {
			c.differ("event", rowText(id, "from the history's", row.cell("seq")), "", "no event holds it")
		}
	}
	for _, e := range events {
		key := rowText(id, e.row["seq"])
		switch {
		case e.taken:
		case e.live == nil:
			c.differ("event", key, "", whatExtra)
		case e.history != "" || e.aside.Columns != nil:
			c.differ("event", key, "old_entry", "is of no event of the history")
		}
	}
}

func rowText(parts ...any) string { return strings.TrimSuffix(fmt.Sprintln(parts...), "\n") }

// roundOfEntry is the round of a history's event: what its entry says, else the one
// of the round it is linked to.
func (c *comparer) roundOfEntry(row oldRow) any {
	if n, ok := objectOf(cellOf(row, "entry_json"))["round"]; ok && n != nil {
		return n
	}
	for _, r := range c.histories[cellOf(row, "binding_id")] {
		if r.cell("id") == row.cell("round_id") {
			return r.cell("number")
		}
	}
	return 0
}

func (c *comparer) takeApart(e *kept, key string) {
	text := e.row.text("old_entry")
	if e.row["old_entry"] == nil {
		return
	}
	object := objectOf(text)
	if object == nil {
		c.differ("event", key, "old_entry", "cannot be read")
		return
	}
	for name := range object {
		if name != "entry" && name != "columns" && name != "live" {
			e.history = text
			return
		}
	}
	dec := json.NewDecoder(strings.NewReader(text))
	dec.UseNumber()
	if err := dec.Decode(&e.aside); err != nil || len(object) == 0 {
		c.differ("event", key, "old_entry", "cannot be read")
	}
	e.history = string(e.aside.Entry)
}

// compareEntry compares a new event with the live one of its number, column by
// column and key by key.
func (c *comparer) compareEntry(key string, e *kept, row oldRow) {
	was := objectOf(cellOf(row, "entry_json"))
	if was == nil {
		c.differ("binding_event", key, "entry_json", "is no object")
		return
	}
	want := map[string]any{"binding_id": row.cell("record_id"), "seq": row.cell("seq"), "round": row.cell("round"), "ts": moment(row.cell("ts")),
		"kind": row.cell("kind"), "direction": row.cell("direction"), "confirmed": row.cell("confirmed"),
		"delivered_at": momentOrNone(row.cell("delivered_at")), "route": textOrNone(cellOf(row, "route"))}
	c.entryOf(want, was, e)
	c.row("event", key, e.row, want)
	c.overruled(key, e, was)
}

// entryOf adds what an entry says of the columns that are made from it alone.
func (c *comparer) entryOf(want, was map[string]any, e *kept) {
	path, _ := was["path"].(string)
	admitted, _ := was["admitted_at"].(string)
	rest := map[string]any{}
	for k, v := range was {
		if !slices.Contains(heldInColumns, k) {
			rest[k] = v
		}
	}
	want["path"], want["admitted_at"] = textOrNone(path), momentOrNone(admitted)
	want["entry"] = rule(func(got any) bool {
		text, _ := got.(string)
		now, err := document(text)
		return err == nil && equalValues(now, rest)
	})
	want["old_entry"] = rule(func(any) bool { return true }) // takeApart and takeHistory look at it
}

// overruled checks the keys of an entry that its row said otherwise: old_entry has
// each, and only those.
func (c *comparer) overruled(key string, e *kept, was map[string]any) {
	for _, name := range heldInColumns {
		said, there := was[name]
		raw, set := e.aside.Live[name]
		if set {
			now, err := document(string(raw))
			if !there || err != nil || !equalValues(now, said) {
				c.differ("event", key, "old_entry", "has another "+name+" than the entry")
			}
			continue
		}
		if there && !columnHolds(e.row[name], said) {
			c.differ("event", key, "old_entry", "does not have the entry's own "+name)
		}
	}
	for name := range e.aside.Live {
		if !slices.Contains(heldInColumns, name) {
			c.differ("event", key, "old_entry", "has "+name+" for no reason")
		}
	}
}

// columnHolds reports whether a column says what the key of an entry did. Columns
// hold a moment to the millisecond.
func columnHolds(column, said any) bool {
	if saysNothing(said) {
		text, isText := column.(string)
		return column == nil || column == int64(0) || isText && text == ""
	}
	switch said := said.(type) {
	case bool:
		return column == int64(1)
	case json.Number:
		return sameStored(column, said.String()) || column != nil && equalNumbers(fmt.Sprint(column), said.String())
	case string:
		text, ok := column.(string)
		return ok && (text == said || repairedFrom(said, text) || moment(text) == moment(said) && sameMoment(text, text))
	}
	return false
}

// takeHistory finds the event that holds one of the history's, and takes it, so that
// two alike need two.
func (c *comparer) takeHistory(group []*kept, row oldRow) bool {
	entry := cellOf(row, "entry_json")
	for _, own := range []bool{true, false} {
		for _, e := range group {
			if e.taken || own != (e.history != "" || e.live == nil) {
				continue
			}
			text := e.history
			if text == "" {
				text = entryTextOf(e)
			}
			if e.live == nil && e.history == "" {
				if !c.holdsHistoryAlone(e, entry) {
					continue
				}
			} else if !equalTexts(text, entry) && !repairedFrom(text, entry) {
				continue
			}
			if !columnsHeld(e, row) {
				continue
			}
			e.taken = true
			return true
		}
	}
	return false
}

func entryTextOf(e *kept) string {
	if e.live == nil {
		return ""
	}
	return cellOf(*e.live, "entry_json")
}

// holdsHistoryAlone compares an event that only the history had.
func (c *comparer) holdsHistoryAlone(e *kept, entry string) bool {
	was := objectOf(entry)
	if was == nil {
		return false
	}
	want := map[string]any{}
	c.entryOf(want, was, e)
	if !holds(e.row["entry"], want["entry"]) || !holds(e.row["admitted_at"], want["admitted_at"]) {
		return false
	}
	for _, name := range heldInColumns {
		said, there := was[name]
		raw, set := e.aside.Live[name]
		if set {
			now, err := document(string(raw))
			if !there || err != nil || !equalValues(now, said) {
				return false
			}
		} else if there && !columnHolds(e.row[name], said) {
			return false
		}
	}
	return true
}

// columnsHeld compares the columns of a history's event: each is in old_entry, or
// says what the entry does.
func columnsHeld(e *kept, row oldRow) bool {
	// The history counted from 0, so an event has one number more than there.
	if number, ok := e.aside.Columns["seq"]; ok {
		if !sameStored(number, row.cell("seq")) {
			return false
		}
	} else if row.cell("seq") != int64(e.row.number("seq")-1) {
		return false
	}
	// The two logs may have a word each for one direction, and the event has the live one's.
	if word, ok := e.aside.Columns["direction"]; ok {
		if !sameStored(word, row.cell("direction")) {
			return false
		}
	} else if !sameStored(e.row["direction"], row.cell("direction")) {
		return false
	}
	was := objectOf(cellOf(row, "entry_json"))
	for _, col := range historyColumns {
		v := row.cell(col)
		if aside, ok := e.aside.Columns[col]; ok {
			if !sameStored(aside, v) && (aside != nil || v != nil) {
				return false
			}
			continue
		}
		if !columnHolds(v, was[col]) {
			return false
		}
	}
	if e.live == nil {
		// Its own row is the history's, and a path only its entry has is there too.
		path, _ := was["path"].(string)
		return sameStored(e.row["path"], textOrNone(cmp.Or(cellOf(row, "path"), path))) && sameStored(e.row["confirmed"], row.cell("confirmed")) &&
			sameStored(e.row["delivered_at"], momentOrNone(row.cell("delivered_at"))) && e.row["ts"] == moment(row.cell("ts"))
	}
	return true
}
