package convert

import "context"

// syncOnKey holds whether cloud sync was on. v0.27.3 wrote it together with the
// setting, which the reader leaves out.
const syncOnKey = "sync.enabled"

// Unsent counts what the old version still had to exchange with the owner's other
// machines: edits from them it had not taken in yet, and, where cloud sync was on,
// rows it had not sent. None of it is in the new stores, so whoever converts asks
// first, and a person decides.
//
// Triggers fill the queues of what to send on every machine, so where cloud sync was
// never on they are full and mean nothing.
func Unsent(ctx context.Context, root string) (int, error) {
	old, err := openOld(ctx, root)
	if err != nil {
		return 0, err
	}
	defer old.close()
	queues := []string{"shared_pending"}
	on, _, err := old.kvValue(ctx, syncOnKey)
	if err != nil {
		return 0, err
	}
	if string(on) == "true" {
		queues = append(queues, "sync_outbox", "shared_outbox")
	}
	n := 0
	for _, table := range queues {
		if _, err := old.each(ctx, table, func(oldRow) error { n++; return nil }); err != nil {
			return 0, err
		}
	}
	return n, old.unchanged()
}
