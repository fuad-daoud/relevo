package oldfixture

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"
)

// Start is when the fixtures' bindings were made.
var Start = time.Date(2026, 10, 1, 9, 0, 0, 0, time.UTC)

// Stored is a time as every time column of the old version holds it.
func Stored(at time.Time) string { return at.UTC().Format("2006-01-02T15:04:05.000Z") }

// Event is one log entry. After counts from the binding's creation, so two
// entries with one After were written in the same millisecond.
type Event struct {
	Round           int
	After           time.Duration
	Kind, Direction string
	// JSON is the live entry, and History the copy's where it differs. Either
	// is made from the fields above when empty.
	JSON, History string
	// LiveOnly and HistoryOnly leave the entry out of the other log.
	LiveOnly, HistoryOnly bool
}

// Binding is one binding as the old version keeps it: a record with its log,
// and a copy for the history with ids of its own.
type Binding struct {
	Name, Owner string
	// Machine wrote it; empty means a row from before rows named one.
	Machine string
	Created time.Time
	// RecordID and HistoryID are empty for a half that is not there.
	RecordID, HistoryID string
	// Archived is empty for a live record.
	Archived string
	Events   []Event
	// Rounds are the round rows the history has.
	Rounds []int
	// Record and History set further columns of the two rows.
	Record, History map[string]any
}

// Rows are the binding's rows in relevo.db.
func (b Binding) Rows(t testing.TB) []Row {
	t.Helper()
	var rows []Row
	created := Stored(b.Created)
	if b.RecordID != "" {
		doc, err := json.Marshal(map[string]any{"name": b.Name, "cwd": "/w/" + b.Name, "round": len(b.Rounds),
			"state": "active", "owner": b.Owner, "runner": map[string]any{"kind": "claude", "mode": "headless"}, "created_at": created})
		must(t, err)
		values := map[string]any{"id": b.RecordID, "owner": b.Owner, "name": b.Name, "state": "active", "cwd": "/w/" + b.Name,
			"record_json": string(doc), "created_at": created, "updated_at": created, "origin": b.Machine, "writer": b.Machine}
		if b.Archived != "" {
			values["archived_at"] = b.Archived
		}
		rows = append(rows, with("binding_record", values, b.Record))
	}
	roundID := func(n int) string { return fmt.Sprintf("%s-r%d", b.HistoryID, n) }
	if b.HistoryID != "" {
		rows = append(rows, with("binding", map[string]any{"id": b.HistoryID, "name": b.Name, "cwd": "/w/" + b.Name,
			"builder_mode": "headless", "created_at": created, "final_state": "active", "ingest_source": "live",
			"origin": b.Machine, "writer": b.Machine}, b.History))
		for _, n := range b.Rounds {
			rows = append(rows, Row{"round", map[string]any{"id": roundID(n), "binding_id": b.HistoryID, "number": n,
				"started_at": created, "outcome": "reported"}})
		}
	}
	live, copied := 0, 0
	for _, e := range b.Events {
		at := b.Created.Add(e.After)
		entry := e.JSON
		if entry == "" {
			entry = fmt.Sprintf(`{"ts":%q,"round":%d,"direction":%q,"kind":%q}`, at.Format(time.RFC3339Nano), e.Round, e.Direction, e.Kind)
		}
		if b.RecordID != "" && !e.HistoryOnly {
			live++
			rows = append(rows, Row{"binding_event", map[string]any{"record_id": b.RecordID, "seq": live, "ts": Stored(at),
				"round": e.Round, "direction": e.Direction, "kind": e.Kind, "entry_json": entry}})
		}
		if b.HistoryID == "" || e.LiveOnly {
			continue
		}
		if e.History != "" {
			entry = e.History
		}
		values := map[string]any{"id": fmt.Sprintf("%s-e%d", b.HistoryID, copied), "binding_id": b.HistoryID, "seq": copied,
			"ts": Stored(at), "kind": e.Kind, "direction": e.Direction, "entry_json": entry}
		for _, n := range b.Rounds {
			if n == e.Round {
				values["round_id"] = roundID(n)
			}
		}
		rows = append(rows, Row{"event", values})
		copied++
	}
	return rows
}

func with(table string, values, more map[string]any) Row {
	for name, v := range more {
		values[name] = v
	}
	return Row{table, values}
}

// Log is an ordinary log of rounds: each is asked for and reported, an hour
// apart.
func Log(rounds ...int) []Event {
	var events []Event
	for i, n := range rounds {
		at := time.Duration(i) * time.Hour
		events = append(events,
			Event{Round: n, After: at + time.Minute, Kind: "prompt", Direction: "to_runner"},
			Event{Round: n, After: at + 30*time.Minute, Kind: "report", Direction: "to_planner"})
	}
	return events
}
