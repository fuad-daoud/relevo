package db

import (
	"context"
	"encoding/json"
	"fmt"
)

// HistoryRounds returns up to limit unconfirmed rounds of every client from before the
// conversion, by binding and number, which begin after the given one. One that was handed
// over is not among them: it is the client's that it was given to.
func (d *DB) HistoryRounds(bindingID string, number, limit int) ([]WaitingRound, error) {
	return d.waitingRounds(`b.owner <> '' AND b.link_id <> b.id AND s.needs = ? AND (s.binding_id, s.number) > (?, ?)
		ORDER BY s.binding_id ASC, s.number ASC LIMIT ?`, HistoryNeeds, bindingID, number, limit)
}

// OldFacts is what the conversion kept of a round and its binding that neither the round's
// row nor its log says. The binding's document is not given while the binding is live, as it may
// still be written, nor when it went on after the conversion: it says how the newest round
// stands, and that is for the one client whose round it is. So this changes only when the
// binding leaves the live list.
func (d *DB) OldFacts(bindingID string, number int) (json.RawMessage, error) {
	var text string
	if err := d.sqlDB.QueryRowContext(context.Background(), `SELECT json_object(
			'binding', CASE WHEN removed_at IS NOT NULL
				AND NOT EXISTS (SELECT 1 FROM served_round WHERE binding_id = binding.id AND needs <> ?) THEN doc END,
			'old_row', old_row,
			'old_entries', (SELECT json_group_object(seq, old_entry) FROM event
				WHERE binding_id = binding.id AND MAX(round, 1) = ? AND old_entry IS NOT NULL))
		FROM binding WHERE id = ?`, HistoryNeeds, number, bindingID).Scan(&text); err != nil {
		return nil, fmt.Errorf("db: what the conversion kept of round %d of %s: %w", number, bindingID, mapBusy(err))
	}
	return json.RawMessage(text), nil
}
