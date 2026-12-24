package convert

import "context"

// syncOnKey holds whether cloud sync was on. v0.27.3 wrote it together with the
// setting, which the reader leaves out.
const syncOnKey = "sync.enabled"

// unsent counts what the old version still had to exchange with the owner's other
// machines: edits from them it had not taken in yet, and, where cloud sync was on,
// rows it had not sent. None of it is in the new stores, so a person decides about it.
//
// Triggers fill the queues of what to send on every machine, so where cloud sync was
// never on they are full and mean nothing.
func (r *oldReader) unsent(ctx context.Context) (int, error) {
	queues := []string{"shared_pending"}
	on, _, err := r.kvValue(ctx, syncOnKey)
	if err != nil {
		return 0, err
	}
	if string(on) == "true" {
		queues = append(queues, "sync_outbox", "shared_outbox")
	}
	n := 0
	for _, table := range queues {
		if _, err := r.each(ctx, table, func(row oldRow) error {
			if r.waits(row) {
				n++
			}
			return nil
		}); err != nil {
			return 0, err
		}
	}
	return n, nil
}

// waits reports whether the old version would still exchange a row of a queue, and whether
// it matters. Both files have every queue, and it works through one: rows go out from the
// shared file, documents go out and come in by the local one, so what the other file holds
// stays there for ever. The rows of installations are no changes: one is queued each time a
// machine is seen.
func (r *oldReader) waits(row oldRow) bool {
	if row.table.name != "sync_outbox" {
		return r.local == nil || row.file == r.local
	}
	return row.file == r.shared && row.cell("tbl") != "installation"
}
