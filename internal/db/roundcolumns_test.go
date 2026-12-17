package db

import (
	"slices"
	"strings"
	"testing"
	"time"
)

// A writer of round rows that goes round this package takes their columns from here,
// so every column but the key and the binding's own must be there, as it is stored.
func TestRoundColumnsHasEveryColumn(t *testing.T) {
	d := openTestDB(t)
	at := time.Date(2026, 10, 1, 9, 0, 0, 0, time.UTC)
	cost, model := 0.25, "m"
	got := RoundColumns(Round{StartedAt: at, ClosedAt: &at, Model: &model, CostUSD: &cost})
	if got["started_at"] != "2026-10-01T09:00:00.000Z" || got["model"] != "m" || got["cost_usd"] != 0.25 || got["tier"] != nil && got["tier"] != "" {
		t.Errorf("the columns are %v", got)
	}
	ofTheBinding := strings.Fields(`machine owner binding_name project project_url feature ticket mastermind_id server`)
	rows, err := d.sqlDB.Query(`SELECT name FROM pragma_table_info('round') WHERE pk = 0`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		if _, ok := got[name]; ok == slices.Contains(ofTheBinding, name) {
			t.Errorf("round.%s is missing, or is the binding's", name)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
}
