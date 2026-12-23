package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"
	"unicode/utf8"

	"github.com/fuad-daoud/relevo/internal/entry"
)

// What the lists of other machines need of the database. Who may write an entry, and what
// follows from one, is internal/machinesync's to decide: nothing here checks a signature.

// Arriving makes the rest of the transaction no news of this machine. The change in it is
// another list's, and telling of it would send it out again as this machine's own.
func (t *Tx) Arriving() { t.news = nil }

// ListOf returns a list and its last entry; ok is false for one that is not known here.
func (d *DB) ListOf(id string) (entry.Head, bool, error) {
	return listOf(context.Background(), d.sqlDB, id)
}

func (t *Tx) ListOf(id string) (entry.Head, bool, error) { return listOf(t.ctx, t.conn, id) }

func listOf(ctx context.Context, q queryer, id string) (entry.Head, bool, error) {
	l := entry.Head{List: id}
	var hash []byte
	err := q.QueryRowContext(ctx, `SELECT l.machine, l.public_key, e.number, e.hash
		FROM list l LEFT JOIN entry e ON e.list = l.id AND e.number = (SELECT MAX(number) FROM entry WHERE list = l.id)
		WHERE l.id = ?`, id).Scan(&l.Machine, &l.PublicKey, orZero[int64]{&l.Number}, &hash)
	if errors.Is(err, sql.ErrNoRows) {
		return entry.Head{}, false, nil
	}
	if err != nil {
		return entry.Head{}, false, fmt.Errorf("db: list %s: %w", id, mapBusy(err))
	}
	copy(l.Hash[:], hash)
	return l, true, nil
}

// ListBegan returns when the list of a machine was begun, the zero time where it is not here.
func (t *Tx) ListBegan(machine string) (at time.Time, err error) {
	err = t.queryRow(`SELECT e.at FROM entry e JOIN list l ON l.id = e.list WHERE l.machine = ? AND e.number = 1`, machine).Scan(textTime{&at})
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return at, fmt.Errorf("db: the list of machine %s: %w", machine, mapBusy(err))
	}
	return at, nil
}

// ListPut makes a list of another machine known. ErrInvalid refuses a second one of a machine,
// which began again without its data.
func (t *Tx) ListPut(id, machine, publicKey string) error {
	_, err := t.exec(`INSERT INTO list (id, machine, public_key) VALUES (?, ?, ?)`, id, machine, publicKey)
	if err != nil && isConstraint(err) {
		return notStorable("list "+id, fmt.Errorf("the machine %s has another one here; it has to become a new machine, with `relevo machine renew` there", machine))
	}
	if err != nil {
		return fmt.Errorf("db: list %s: %w", id, mapBusy(err))
	}
	return nil
}

// EntryHash returns the hash of one entry; ok is false when it is not here.
func (d *DB) EntryHash(list string, number int64) (hash [32]byte, ok bool, err error) {
	return entryHash(context.Background(), d.sqlDB, list, number)
}

func (t *Tx) EntryHash(list string, number int64) (hash [32]byte, ok bool, err error) {
	return entryHash(t.ctx, t.conn, list, number)
}

func entryHash(ctx context.Context, q queryer, list string, number int64) (hash [32]byte, ok bool, err error) {
	var raw []byte
	err = q.QueryRowContext(ctx, `SELECT hash FROM entry WHERE list = ? AND number = ?`, list, number).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return hash, false, nil
	}
	if err != nil {
		return hash, false, fmt.Errorf("db: entry %s/%d: %w", list, number, mapBusy(err))
	}
	copy(hash[:], raw)
	return hash, true, nil
}

// EntryPut stores an entry that another list's machine made, as it came. One that is not
// applied waits for a version that can.
func (t *Tx) EntryPut(e entry.Entry, applied bool) error {
	names := slices.Sorted(slices.Values(e.Files))
	if names == nil {
		names = []string{}
	}
	// The connection repairs text that is not UTF-8, and whoever gets the entry from here
	// could then not check it any more.
	for _, s := range append([]string{e.Key, string(e.Kind)}, names...) {
		if !utf8.ValidString(s) {
			return fmt.Errorf("db: entry %s/%d: it has text that is not UTF-8: %w", e.List, e.Number, ErrInvalid)
		}
	}
	files, err := json.Marshal(names)
	if err != nil {
		return fmt.Errorf("db: entry %s/%d: %w", e.List, e.Number, err)
	}
	if _, err := t.exec(`INSERT INTO entry (list, number, at, kind, key, value, files, hash, signature, applied)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		e.List, e.Number, entry.FormatTime(e.At), string(e.Kind), e.Key, packer().EncodeAll(e.Value, nil), string(files),
		e.Hash[:], e.Signature, applied); err != nil {
		return fmt.Errorf("db: entry %s/%d: %w", e.List, e.Number, mapBusy(err))
	}
	t.added = true
	return nil
}

// EntryApplied notes whether what an entry says is done.
func (t *Tx) EntryApplied(list string, number int64, applied bool) error {
	if _, err := t.exec(`UPDATE entry SET applied = ? WHERE list = ? AND number = ?`, applied, list, number); err != nil {
		return fmt.Errorf("db: entry %s/%d: %w", list, number, mapBusy(err))
	}
	return nil
}

// MadeEntry is an entry and the machine whose list it is in.
type MadeEntry struct {
	entry.Entry
	Machine string
}

const madeEntryCols = `e.number, e.at, e.kind, e.key, e.value, e.files, e.hash, e.signature, e.list, l.machine`

func madeEntries(ctx context.Context, q queryer, what, where string, args ...any) ([]MadeEntry, error) {
	rows, err := q.QueryContext(ctx, `SELECT `+madeEntryCols+` FROM entry e JOIN list l ON l.id = e.list
		WHERE `+where+` ORDER BY e.list, e.number`, args...)
	if err != nil {
		return nil, fmt.Errorf("db: %s: %w", what, mapBusy(err))
	}
	out, err := collectRows(rows, func(s rowScanner) (m MadeEntry, err error) {
		var list string
		m.Entry, err = scanEntry(withMore{s, []any{&list, &m.Machine}})
		m.List = list
		return m, err
	})
	if err != nil {
		return nil, fmt.Errorf("db: %s: %w", what, mapBusy(err))
	}
	return out, nil
}

// withMore scans columns that a query has after the ones its scan function knows.
type withMore struct {
	rowScanner
	more []any
}

func (s withMore) Scan(dest ...any) error { return s.rowScanner.Scan(append(dest, s.more...)...) }

// EntriesUnapplied returns the entries that wait for a version that can apply them, list
// by list in order.
func (d *DB) EntriesUnapplied() ([]MadeEntry, error) {
	return madeEntries(context.Background(), d.sqlDB, "entries that wait", `e.applied = 0`)
}

// EntriesOf returns every entry of one key, whoever made it, a list's own in order.
func (d *DB) EntriesOf(kind entry.Kind, key string) ([]MadeEntry, error) {
	return madeEntries(context.Background(), d.sqlDB, "entries of "+key, `e.kind = ? AND e.key = ?`, string(kind), key)
}

func (t *Tx) EntriesOf(kind entry.Kind, key string) ([]MadeEntry, error) {
	return madeEntries(t.ctx, t.conn, "entries of "+key, `e.kind = ? AND e.key = ?`, string(kind), key)
}

// EntriesSince returns what the same list says of the same key after this entry and is done
// here, in order.
func (t *Tx) EntriesSince(e entry.Entry) ([]entry.Entry, error) {
	made, err := madeEntries(t.ctx, t.conn, "entries of "+e.Key, `e.list = ? AND e.kind = ? AND e.key = ? AND e.applied = 1 AND e.number > ?`,
		e.List, string(e.Kind), e.Key, e.Number)
	out := make([]entry.Entry, len(made))
	for i, m := range made {
		out[i] = m.Entry
	}
	return out, err
}
