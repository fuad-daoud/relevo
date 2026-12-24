package db

import (
	"context"
	"fmt"
	"slices"
	"time"
)

// HistoryNeeds is the Needs of a round that a server held before its data was converted. Any
// client of the server may collect such a round, see HistoryRounds.
const HistoryNeeds = 2

// ServedRound is one round a server holds for a client, and whether that has all of it.
type ServedRound struct {
	BindingID string
	Number    int
	ClosedAt  time.Time
	// Manifest is the hash that was confirmed.
	Manifest string
	// ConfirmedAt is when a machine said that every machine of its owner holds all of the
	// round, nil until then, and nil again when anything of the round changed afterwards.
	ConfirmedAt *time.Time
	// Needs is HistoryNeeds or 1, and counts nothing.
	Needs int
}

const servedRoundCols = `s.binding_id, s.number, s.closed_at, s.manifest, s.confirmed_at, s.needs`

func (r *ServedRound) targets() []any {
	return []any{&r.BindingID, &r.Number, textTime{&r.ClosedAt}, &r.Manifest, textTimePtr{&r.ConfirmedAt}, &r.Needs}
}

// ServedRounds returns the rounds a server holds of one binding, ascending.
func (d *DB) ServedRounds(bindingID string) ([]ServedRound, error) {
	rows, err := d.sqlDB.QueryContext(context.Background(),
		`SELECT `+servedRoundCols+` FROM served_round s WHERE s.binding_id = ? ORDER BY s.number ASC`, bindingID)
	if err != nil {
		return nil, fmt.Errorf("db: served rounds of %s: %w", bindingID, mapBusy(err))
	}
	out, err := collectRows(rows, func(s rowScanner) (r ServedRound, err error) { return r, s.Scan(r.targets()...) })
	if err != nil {
		return nil, fmt.Errorf("db: served rounds of %s: %w", bindingID, mapBusy(err))
	}
	return out, nil
}

// WaitingRound is a served round that nobody has confirmed, with what a person and the
// client need to know of its binding.
type WaitingRound struct {
	ServedRound
	Name                string
	LinkMachine, LinkID string
	// Removed says the binding is not on the live list any more.
	Removed bool
	// Bytes is the size of the round's files.
	Bytes int64
}

// WaitingRounds returns owner's unconfirmed rounds, the one that closed first first,
// whether their binding is still live or not.
func (d *DB) WaitingRounds(owner string) ([]WaitingRound, error) {
	return d.waitingRounds(`b.owner = ? ORDER BY s.closed_at ASC, s.binding_id ASC, s.number ASC`, owner)
}

func (d *DB) waitingRounds(where string, args ...any) ([]WaitingRound, error) {
	rows, err := d.sqlDB.QueryContext(context.Background(), `SELECT `+servedRoundCols+`,
			b.name, b.link_machine, b.link_id, b.removed_at IS NOT NULL,
			(SELECT SUM(bytes) FROM round_file f WHERE f.binding_id = s.binding_id AND f.round = s.number)
		FROM served_round s JOIN binding b ON b.id = s.binding_id
		WHERE b.machine = ? AND s.confirmed_at IS NULL AND `+where, append([]any{d.machine}, args...)...)
	if err != nil {
		return nil, fmt.Errorf("db: unconfirmed rounds: %w", mapBusy(err))
	}
	out, err := collectRows(rows, func(s rowScanner) (WaitingRound, error) {
		var r WaitingRound
		err := s.Scan(append(r.targets(), &r.Name, &r.LinkMachine, &r.LinkID, &r.Removed, orZero[int64]{&r.Bytes})...)
		return r, err
	})
	if err != nil {
		return nil, fmt.Errorf("db: unconfirmed rounds: %w", mapBusy(err))
	}
	return out, nil
}

// RemovedServed returns the bindings of owner that are off the live list and not yet
// deleted.
func (d *DB) RemovedServed(owner string) ([]Binding, error) {
	return d.listBindings("removed served bindings",
		machineScope+` AND owner = ? AND owner <> '' AND removed_at IS NOT NULL ORDER BY removed_at ASC`, d.machine, owner)
}

// ServedConfirm records that the client holds the round that manifest names, wherever its
// owner wants it to be held.
func (t *Tx) ServedConfirm(bindingID string, number int, manifest string, at time.Time) error {
	if manifest == "" {
		return fmt.Errorf("db: confirm round %d of %s: no manifest: %w", number, bindingID, ErrInvalid)
	}
	res, err := t.exec(`UPDATE served_round SET manifest = ?, confirmed_at = ? WHERE binding_id = ? AND number = ?`,
		manifest, formatTime(at), bindingID, number)
	if err != nil {
		return fmt.Errorf("db: confirm round %d of %s: %w", number, bindingID, mapBusy(err))
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return fmt.Errorf("db: confirm round %d of %s: it is not held for anybody: %w", number, bindingID, ErrInvalid)
	}
	return nil
}

// ServedUnconfirm takes back the confirmation of a round that has changed since: what the
// client holds is not the round any more.
func (t *Tx) ServedUnconfirm(bindingID string, number int) error {
	if _, err := t.exec(`UPDATE served_round SET manifest = '', confirmed_at = NULL
		WHERE binding_id = ? AND number = ? AND (manifest <> '' OR confirmed_at IS NOT NULL)`, bindingID, number); err != nil {
		return fmt.Errorf("db: round %d of %s is not confirmed any more: %w", number, bindingID, mapBusy(err))
	}
	return nil
}

// holdClosed makes a server wait for every round up to the newest one that closed for
// the owner. One in between may be missing: its close could not be recorded.
func (t *Tx) holdClosed(b Binding, at time.Time) error {
	if b.ServedClosed < 1 {
		return nil
	}
	upTo := fmt.Sprint(b.ServedClosed)
	return t.holdRounds(b.ID, at, `SELECT ?1 AS binding_id, `+upTo+` AS number
		UNION SELECT binding_id, number FROM (`+everyRound+`) WHERE binding_id = ?1 AND number < `+upTo)
}

// everyRound is each round that a binding has anything of. An entry that names no round
// belongs to the first one.
const everyRound = `SELECT binding_id, number FROM round
	UNION SELECT binding_id, MAX(round, 1) FROM event
	UNION SELECT binding_id, round FROM round_file`

// HoldEveryRound makes a server wait for a confirmation of every round of the binding,
// also of one that never closed, or whose close could not be recorded. A binding that
// ends calls it, because nothing else will close those. One without an owner is nobody
// else's, and has none.
func (t *Tx) HoldEveryRound(bindingID string, at time.Time) error {
	return t.holdRounds(bindingID, at, `SELECT * FROM (`+everyRound+`)
		WHERE EXISTS (SELECT 1 FROM binding WHERE id = ?1 AND owner <> '')`)
}

func (t *Tx) holdRounds(bindingID string, at time.Time, rounds string) error {
	if _, err := t.exec(`INSERT INTO served_round (binding_id, number, closed_at, manifest)
		SELECT binding_id, number, ?2, '' FROM (`+rounds+`) WHERE binding_id = ?1
		ON CONFLICT (binding_id, number) DO NOTHING`, bindingID, formatTime(at)); err != nil {
		return fmt.Errorf("db: hold the rounds of %s: %w", bindingID, mapBusy(err))
	}
	return nil
}

// RoundTake commits what came from a server of one round: its files, and its row when
// the history has none, as for a round that began and ended while this machine was away.
func (t *Tx) RoundTake(bindingID string, number int, row *Round, files []RoundFile) error {
	for _, f := range files {
		if f.Round != number {
			return fmt.Errorf("db: take round %d of %s: %s is of round %d: %w", number, bindingID, f.Name, f.Round, ErrInvalid)
		}
		if _, err := t.RoundFilePut(bindingID, f); err != nil {
			return err
		}
	}
	if row == nil {
		return nil
	}
	known, err := t.RoundNumbers(bindingID)
	if err != nil || slices.Contains(known, number) {
		return err
	}
	r := *row
	r.Number = number
	_, err = t.putRound(bindingID, r)
	return err
}

// ServersUsed returns the servers that the bindings of owner ran on, also those off the
// live list.
func (d *DB) ServersUsed(owner string) ([]string, error) {
	rows, err := d.sqlDB.QueryContext(context.Background(),
		`SELECT DISTINCT server FROM binding WHERE machine = ? AND owner = ? AND server <> '' ORDER BY server`, d.machine, owner)
	if err != nil {
		return nil, fmt.Errorf("db: servers used: %w", mapBusy(err))
	}
	servers, err := collectRows(rows, func(s rowScanner) (name string, err error) { return name, s.Scan(&name) })
	if err != nil {
		return nil, fmt.Errorf("db: servers used: %w", mapBusy(err))
	}
	return servers, nil
}
