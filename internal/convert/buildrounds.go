package convert

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/store"
)

// roundFacts are the columns a round keeps under their old names.
var roundFacts = cols(`outcome candidate harness provider model mode tier commits tree gate_result gate_exit gate_duration_ms
	in_tokens cache_tokens write_tokens out_tokens cost_usd cost_basis report_outcome switches actor account queue_wait_ms start_kind
	rusage_cpu_ms rusage_peak_mem_bytes rusage_base_bytes rusage_burst_bytes rusage_burst_secs rusage_cpu_some_usec
	rusage_cpu_full_usec rusage_mem_some_usec rusage_mem_full_usec rusage_io_some_usec rusage_io_full_usec rusage_ev_high
	rusage_ev_max rusage_ev_oom_kill`)

// buildRounds writes a binding's rounds: the history's rows, and one made from the
// log for each round that never got any.
func (b *builder) buildRounds(ctx context.Context, m matched, one newBinding) error {
	labels := values{"binding_id": m.ID, "machine": one.row["machine"], "owner": one.row["owner"], "binding_name": one.row["name"]}
	for _, col := range []string{"project", "project_url", "feature", "ticket", "mastermind_id", "server"} {
		labels[col] = one.row[col]
	}
	closed := map[int]string{}
	put := func(number int, v values) error {
		for col, label := range labels {
			v[col] = label
		}
		v["number"] = number
		if at, ok := v["closed_at"].(string); ok {
			closed[number] = at
		}
		b.rep.Counts["rounds"]++
		return b.shared.put(ctx, "round", v)
	}
	if m.History != nil {
		for _, row := range b.roundRows[m.History.ID] {
			number, v, err := b.roundOf(row, one.b)
			if err != nil {
				return err
			}
			if err := put(number, v); err != nil {
				return err
			}
		}
	}
	if len(m.MissingRounds) > 0 {
		log, err := liveLog(m)
		if err != nil {
			return err
		}
		for _, n := range m.MissingRounds {
			b.rep.Counts["rounds made from a binding's log"]++
			if err := put(n, db.RoundColumns(store.RoundRow(one.b, log, n, b.names[m.ID]))); err != nil {
				return err
			}
		}
	}
	if m.Record == nil || m.Record.Owner == "" {
		return nil
	}
	served := one.servedRounds(closed)
	for _, n := range sortedRounds(served) {
		b.rep.Counts["closed rounds held for a client"]++
		if err := b.shared.put(ctx, "served_round", values{"binding_id": m.ID, "number": n, "closed_at": served[n], "manifest": "", "needs": db.HistoryNeeds}); err != nil {
			return err
		}
	}
	return nil
}

// roundOf is the history's row of a round of a binding.
func (b *builder) roundOf(row oldRow, of store.Binding) (number int, v values, err error) {
	c := cellReader{row: row}
	v = rawOf(row, roundFacts...)
	v["started_at"], v["closed_at"] = b.shared.timed(&c, "started_at"), b.shared.timedOrNull(&c, "closed_at")
	number = int(c.integer("number"))
	// As the store writes the row of the round a binding is at.
	if of.State == store.StateNeedsYou && number == of.Round {
		v["needs_owner"] = textOrNull(of.Halt)
	}
	return number, v, c.err
}

// liveLog is the record's own log, as the code that computes a round reads it.
func liveLog(m matched) ([]store.LogEntry, error) {
	var log []store.LogEntry
	for _, e := range m.Record.Events {
		var entry store.LogEntry
		if err := json.Unmarshal([]byte(e.Entry), &entry); err != nil {
			return nil, fmt.Errorf("binding %s: entry %d: %w: %w", m.ID, e.Seq, errOldValue, err)
		}
		entry.Seq, entry.Round = e.Seq, e.Round
		log = append(log, entry)
	}
	return log, nil
}

// columnKeys are the keys of an entry that its row says now. The old version had
// them in both, and went by the row.
var columnKeys = []string{"path", "confirmed", "delivered_at", "route", "admitted_at"}

// oldSaid is an event's old_entry when the history's entry alone does not tell it all.
type oldSaid struct {
	Entry json.RawMessage `json:"entry,omitempty"`
	// Columns are those of the history's row that its entry says otherwise or not.
	Columns map[string]any `json:"columns,omitempty"`
	// Live are the keys of the live entry that its row said otherwise.
	Live map[string]json.RawMessage `json:"live,omitempty"`
}

func (b *builder) buildEvents(ctx context.Context, m matched) error {
	for _, e := range m.Events {
		from := e.Live
		if from == nil {
			from = e.History
		}
		v, live, err := b.eventOf(*from, e.Live != nil)
		if err != nil {
			return fmt.Errorf("binding %s: entry %d: %w", m.ID, e.Seq, err)
		}
		v["binding_id"], v["seq"], v["round"] = m.ID, e.Seq, from.Round
		if hasOwnNumber(e) {
			b.rep.Changed[changeNumber]++
		}
		old, err := oldEntryOf(e, live)
		if err != nil {
			return fmt.Errorf("binding %s: entry %d: %w", m.ID, e.Seq, err)
		}
		v["old_entry"] = textOrNull(old)
		if err := b.shared.put(ctx, "event", v); err != nil {
			return err
		}
	}
	return nil
}

// eventOf takes an entry apart into its row. left are the keys the row overruled.
func (b *builder) eventOf(e oldEvent, live bool) (v values, left map[string]json.RawMessage, err error) {
	c := cellReader{row: e.Row}
	v = values{"ts": b.shared.timed(&c, "ts"), "kind": e.Kind, "direction": e.Direction, "entry": e.Entry,
		"confirmed": c.integer("confirmed"), "delivered_at": b.shared.timedOrNull(&c, "delivered_at")}
	var entry map[string]json.RawMessage
	if _, err := parseJSON(e.Entry); err != nil {
		return nil, nil, fmt.Errorf("%w: %w", errOldValue, err)
	}
	if err := json.Unmarshal([]byte(e.Entry), &entry); err != nil || entry == nil {
		return nil, nil, fmt.Errorf("the entry is no object: %w", errOldValue)
	}
	said := func(key string) any {
		var text string
		if json.Unmarshal(entry[key], &text) != nil || text == "" {
			return nil
		}
		return text
	}
	v["path"], v["route"] = said("path"), said("route")
	if at, ok := said("admitted_at").(string); ok {
		if v["admitted_at"], err = timeOf(at); err != nil {
			return nil, nil, err
		}
	}
	if live {
		v["route"] = textOrNull(c.optional("route"))
	} else if at := raw(e.Row, "path"); at != nil && at != "" {
		v["path"] = at
	}
	if c.err != nil {
		return nil, nil, c.err
	}
	left = map[string]json.RawMessage{}
	for _, key := range columnKeys {
		if value, ok := entry[key]; ok {
			if !rowSays(v[key], value) {
				left[key] = value
			} else if finerThanStored(value) {
				b.rep.Changed[changeFiner]++
			}
			delete(entry, key)
		}
	}
	text, err := json.Marshal(entry)
	if err != nil {
		return nil, nil, err
	}
	v["entry"] = string(text)
	return v, left, nil
}

// rowSays reports whether a column holds what a key of the entry said. A time is in
// the column to the millisecond, as it was in the old one.
func rowSays(column any, value json.RawMessage) bool {
	said, err := parseJSON(string(value))
	if err != nil {
		return false
	}
	switch said := said.(type) {
	case bool:
		return (column == int64(1)) == said
	case nil:
		return column == nil
	case string:
		text, ok := column.(string)
		return said == "" && column == nil || ok && (text == said || instant(text) == instant(said))
	}
	return false
}

// finerThanStored reports a time with more digits than a column has.
func finerThanStored(value json.RawMessage) bool {
	var text string
	if json.Unmarshal(value, &text) != nil {
		return false
	}
	at, err := time.Parse(time.RFC3339Nano, text)
	return err == nil && !at.Equal(at.Truncate(time.Millisecond))
}

// oldEntryOf is what the history said of an entry, where that is not what its new
// row says.
func oldEntryOf(e matchedEvent, live map[string]json.RawMessage) (string, error) {
	said := oldSaid{Live: live}
	if len(live) == 0 {
		said.Live = nil
	}
	if e.History != nil {
		var err error
		if said.Columns, err = columnsOnly(*e.History); err != nil {
			return "", err
		}
		if hasOwnNumber(e) {
			said.Columns["seq"] = e.History.Seq
		}
		if e.Live != nil && e.History.Direction != e.Live.Direction {
			said.Columns["direction"] = e.History.Direction
		}
	}
	if said.Live == nil && len(said.Columns) == 0 {
		return e.OldEntry, nil
	}
	if e.OldEntry != "" {
		said.Entry = json.RawMessage(e.OldEntry)
	}
	raw, err := json.Marshal(said)
	return string(raw), err
}

// hasOwnNumber reports whether the history had an event under a number the new one
// does not tell. It counted from 0, and the live log from 1.
func hasOwnNumber(e matchedEvent) bool { return e.History != nil && e.History.Seq != e.Seq-1 }

// columnsOnly are the columns of a history event that its own entry says otherwise
// or not. The old version filled them from the entry, so there are few.
func columnsOnly(e oldEvent) (map[string]any, error) {
	doc, err := parseJSON(e.Entry)
	if err != nil {
		return nil, fmt.Errorf("the history's entry: %w: %w", errOldValue, err)
	}
	entry, ok := doc.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("the history's entry is no object: %w", errOldValue)
	}
	only := map[string]any{}
	for _, col := range []string{"note", "path", "delivered_at", "confirmed", "late", "flagged", "flagged_by"} {
		column := raw(e.Row, col)
		if columnIn(column, entry[col]) {
			continue
		}
		only[col] = column
	}
	return only, nil
}

// columnIn compares a column with the key it was filled from. The old version wrote
// NULL, 0 and nothing for a key that was not there.
func columnIn(column, said any) bool {
	if said == nil || said == "" || said == false {
		return column == nil || column == "" || column == int64(0)
	}
	if said == true {
		return column == int64(1)
	}
	if text, ok := said.(string); ok {
		at, ok := column.(string)
		return ok && (at == text || instant(at) == instant(text))
	}
	if n, ok := said.(json.Number); ok {
		return sameCell(column, n.String())
	}
	return false
}

func timeOf(text string) (string, error) {
	at, err := parseOldTime(text)
	if err != nil {
		return "", errors.Join(errOldValue, err)
	}
	return at.UTC().Format(newTime), nil
}
