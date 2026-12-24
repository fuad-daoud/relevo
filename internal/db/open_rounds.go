package db

import (
	"context"
	"fmt"
)

// OpenRoundsOnFinishedBindings counts rounds still open on bindings that are
// done or archived, and how many bindings carry them. Only this machine's own count: what
// another one left open is not for this one to put right.
func (d *DB) OpenRoundsOnFinishedBindings() (rounds, bindings int, err error) {
	if err := d.sqlDB.QueryRowContext(context.Background(),
		`SELECT COUNT(*), COUNT(DISTINCT binding_id) FROM round
			WHERE outcome = 'open' AND `+ofBinding(machineScope+` AND (state = 'done' OR (`+archivedAt+`) IS NOT NULL)`), d.machine).Scan(&rounds, &bindings); err != nil {
		return 0, 0, fmt.Errorf("db: open rounds on finished bindings: %w", mapBusy(err))
	}
	return rounds, bindings, nil
}
