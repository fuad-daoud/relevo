package convert

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/store"
)

// roundColumns are the columns a round has under their old names.
var roundColumns = []string{"outcome", "candidate", "harness", "provider", "model", "mode", "tier", "commits", "tree", "gate_result", "gate_exit",
	"gate_duration_ms", "in_tokens", "cache_tokens", "write_tokens", "out_tokens", "cost_usd", "cost_basis", "report_outcome", "switches",
	"actor", "account", "queue_wait_ms", "start_kind", "rusage_cpu_ms", "rusage_peak_mem_bytes", "rusage_base_bytes", "rusage_burst_bytes",
	"rusage_burst_secs", "rusage_cpu_some_usec", "rusage_cpu_full_usec", "rusage_mem_some_usec", "rusage_mem_full_usec", "rusage_io_some_usec",
	"rusage_io_full_usec", "rusage_ev_high", "rusage_ev_max", "rusage_ev_oom_kill"}

func (c *comparer) compareRounds(ctx context.Context, subjects []*subject, lives logs) error {
	want, served := expected{}, expected{}
	c.homes = map[string]home{}
	c.files = map[string]map[string]newRow{}
	if err := queryEach(ctx, c.shared, func(got newRow) error {
		id := got.text("binding_id")
		if c.files[id] == nil {
			c.files[id] = map[string]newRow{}
		}
		c.files[id][got.text("name")] = got
		return nil
	}, `SELECT * FROM round_file`); err != nil {
		return err
	}
	// The live log was taken by the comparison of the events, so it is read again.
	if err := c.group(ctx, "binding_event", "record_id", lives); err != nil {
		return err
	}
	for _, s := range subjects {
		labels := map[string]any{"binding_id": s.id, "machine": s.machine, "owner": s.owner, "binding_name": s.got["name"]}
		for _, col := range []string{"project", "project_url", "feature", "ticket", "mastermind_id", "server"} {
			labels[col] = s.got[col]
		}
		closed := map[int]any{}
		add := func(number int, row map[string]any) {
			for col, v := range labels {
				row[col] = v
			}
			row["number"], row["owes_entry"] = int64(number), int64(0)
			closed[number] = row["closed_at"]
			c.add(want, "round", rowText(s.id, number), row)
		}
		if s.history != nil {
			old := cellOf(*s.history, "id")
			for _, r := range c.histories[old] {
				row := map[string]any{"started_at": moment(r.cell("started_at")), "closed_at": momentOrNone(r.cell("closed_at")),
					"needs_owner": waitsFor(s, r.cell("number"))}
				for _, col := range roundColumns {
					row[col] = r.cell(col)
				}
				number := int(r.cell("number").(int64))
				c.homes[cellOf(r, "id")] = home{s.id, number, fileTimeOf(cmp.Or(cellOf(r, "closed_at"), cellOf(r, "started_at")))}
				add(number, row)
			}
			delete(c.histories, old)
		}
		live, err := whole(ctx, lives[s.id])
		if err != nil {
			return err
		}
		if err := c.madeRounds(s, live, closed, add); err != nil {
			return err
		}
		c.wantServed(s, closed, served)
	}
	for id := range c.histories {
		c.differ("round", id, "", "its rounds are in no binding")
	}
	if err := c.table(ctx, c.shared, "round", []string{"binding_id", "number"}, want); err != nil {
		return err
	}
	return c.table(ctx, c.shared, "served_round", []string{"binding_id", "number"}, served)
}

// waitsFor is why a round waits for its owner: what halted its binding, while the
// binding is at this round and halted.
func waitsFor(s *subject, number any) any {
	if s.document["state"] != "needs_you" || !sameStored(number, fmt.Sprint(s.document["round"])) {
		return nil
	}
	halt, _ := s.document["halt"].(string)
	return textOrNone(halt)
}

// madeRounds adds the rounds a log speaks of and the history never had. No old row
// says what they must be, so they are held to what the store computes from the old
// log, and counted.
func (c *comparer) madeRounds(s *subject, live []oldRow, have map[int]any, add func(int, map[string]any)) error {
	if s.record == nil {
		return nil
	}
	var numbers []int
	var log []store.LogEntry
	for _, row := range live {
		number := int(row.cell("round").(int64))
		if _, ok := have[number]; !ok && number > 0 {
			have[number] = nil
			numbers = append(numbers, number)
		}
		var e store.LogEntry
		if err := json.Unmarshal([]byte(cellOf(row, "entry_json")), &e); err != nil {
			c.differ("binding_event", rowText(s.id, row.cell("seq")), "entry_json", "cannot be read")
			continue
		}
		e.Seq, e.Round = int(row.cell("seq").(int64)), number
		log = append(log, e)
	}
	if len(numbers) == 0 {
		return nil
	}
	var b store.Binding
	if err := json.Unmarshal([]byte(cellOf(*s.record, "record_json")), &b); err != nil {
		return fmt.Errorf("binding %s: %w", s.id, err)
	}
	names := map[string]bool{}
	for name := range c.files[s.id] {
		names[name] = true
	}
	for _, n := range numbers {
		c.weak++
		add(n, db.RoundColumns(store.RoundRow(b, log, n, names)))
	}
	return nil
}

// wantServed adds the closed rounds of a client's binding. The old version knew the
// last one it closed, and said of none whether both machines have it.
func (c *comparer) wantServed(s *subject, closed map[int]any, want expected) {
	if s.owner == "" {
		return
	}
	last := 0
	if serve, ok := s.document["serve"].(map[string]any); ok {
		if n, ok := serve["closed_round"].(json.Number); ok {
			v, _ := n.Int64()
			last = int(v)
		}
	}
	open := "" // as the document says, because the old version went by it and not by the row
	if s.document["state"] == "active" {
		open = fmt.Sprint(s.document["round"])
	}
	put := func(n int, at any) {
		want[rowText(s.id, n)] = map[string]any{"binding_id": s.id, "number": int64(n), "closed_at": at, "manifest": "",
			"confirmed_at": nil, "confirmed_by": nil, "needs": int64(2)}
	}
	if last > 0 {
		put(last, moment(s.record.cell("updated_at")))
	}
	for n, at := range closed {
		if at != nil && (last > 0 && n <= last || last == 0 && fmt.Sprint(n) != open) {
			put(n, at)
		}
	}
}
