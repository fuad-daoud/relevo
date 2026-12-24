package db

import (
	"context"
	"crypto/ed25519"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/fuad-daoud/relevo/internal/entry"
	"github.com/fuad-daoud/relevo/internal/keys"
	"github.com/fuad-daoud/relevo/internal/refusal"
)

// ErrNoList refuses an entry on a handle that has no list of its own: one opened for no
// machine, one opened for reading, or one of the private database.
var ErrNoList = errors.New("this handle writes no list of changes")

// ErrKeyLost reports a machine that was paired and does not have the key any more that the
// others know it by, so none of them would take what it signs. Its list ends, and it goes on
// alone.
var ErrKeyLost = refusal.Sentinel("this machine does not have the key any more that its other machines know it by; " +
	"it has to become a new machine, with `relevo machine renew`")

// ownList is this machine's list as this transaction has left it.
type ownList struct {
	id     string
	number int64
	hash   [32]byte
	key    ed25519.PrivateKey
}

// EntryAppend adds one entry to this machine's list, in the transaction of the change it
// tells of. The caller's transaction holds the only turn to write, so no other entry can
// get the same number.
//
// The first entry ever opens the list, which begins with what is stored already.
func (t *Tx) EntryAppend(now time.Time, kind entry.Kind, key string, value any, files []string) (entry.Entry, error) {
	if _, err := t.openList(now); err != nil {
		return entry.Entry{}, err
	}
	return t.appendEntry(now, kind, key, value, files)
}

// ListOpen makes this machine's list, beginning with everything stored that this machine
// would have told of, and reports whether it did. A list that is there already has the stored
// key after it, also where this handle holds the one before in memory, which still fits a list
// that nobody has signed again yet.
func (d *DB) ListOpen(now time.Time) (opened bool, err error) {
	if d.signer != nil {
		if err := d.signer.load(); err != nil {
			return false, err
		}
	}
	err = d.Tx(func(t *Tx) error {
		opened, err = t.openList(now)
		return err
	})
	return opened, err
}

// openList finds this machine's list for the rest of the transaction, and makes it when
// there is none. opened is whether this call made it.
//
// A list that has another key than this machine is signed again with that one as long as no
// other machine can have any of it, so a process that died after it stored a new key left
// nothing to mend. After that it is ErrKeyLost.
func (t *Tx) openList(now time.Time) (opened bool, err error) {
	if t.own != nil {
		return false, nil
	}
	if t.signer == nil {
		return false, fmt.Errorf("db: entry: %w", ErrNoList)
	}
	l := &ownList{}
	var publicKey string
	var hash []byte
	var ended bool
	err = t.queryRow(`SELECT l.id, l.public_key, l.ends_at IS NOT NULL, e.number, e.hash FROM list l JOIN entry e ON e.list = l.id
		WHERE l.machine = ? ORDER BY e.number DESC LIMIT 1`, t.machine).Scan(&l.id, &publicKey, &ended, &l.number, &hash)
	if errors.Is(err, sql.ErrNoRows) {
		return true, t.beginList(now)
	}
	if err != nil {
		return false, fmt.Errorf("db: the end of this machine's list: %w", mapBusy(err))
	}
	key, fits, keyErr := t.signer.keyFor(publicKey)
	if keyErr != nil && !errors.Is(keyErr, errUnusableKey) {
		return false, keyErr
	}
	if fits && !ended {
		copy(l.hash[:], hash)
		l.key = key.Private
		t.own = l
		return false, nil
	}
	if paired, err := t.everPaired(); err != nil {
		return false, err
	} else if paired {
		return false, fmt.Errorf("db: entry: %w", ErrKeyLost)
	}
	if keyErr != nil {
		return false, keyErr
	}
	t.own, err = t.signAgain(l.id, key)
	return false, err
}

// beginList makes this machine's list, with the entry that says which machine it is and
// everything that is stored.
func (t *Tx) beginList(now time.Time) error {
	key, _, err := t.signer.keyFor("")
	if err != nil {
		return err
	}
	publicKey := keys.MarshalPublic(key.Public, "")
	l := &ownList{id: NewID(), key: key.Private}
	for _, w := range []struct {
		stmt string
		args []any
	}{
		{`INSERT INTO list (id, machine, public_key) VALUES (?, ?, ?)`, []any{l.id, t.machine, publicKey}},
		// The id stands for a name nobody has given yet.
		{`INSERT INTO machine (id, name, public_key, first_seen) VALUES (?1, ?1, ?2, ?3)
			ON CONFLICT (id) DO UPDATE SET public_key = excluded.public_key`, []any{t.machine, publicKey, formatTime(now)}},
	} {
		if _, err := t.exec(w.stmt, w.args...); err != nil {
			return fmt.Errorf("db: open this machine's list: %w", mapBusy(err))
		}
	}
	t.own = l
	if err := t.tellMachine(now); err != nil {
		return err
	}
	if t.news != nil {
		// What this transaction did so far is told with everything else.
		t.news = &news{}
	}
	return t.tellEverything(now)
}

// endList ends the list of a machine where it is now: of another one that was removed, or of
// this one, when a change was made that is not in its list as its key is lost. A key that came
// back would leave a gap there that nobody could see, so the list never goes on. One that ended
// earlier than here ends here now, and one that ended later stays so: another machine may have
// more of it than this one.
func (t *Tx) endList(machine string) error {
	if _, err := t.exec(`UPDATE list SET ends_at = MAX(COALESCE(ends_at, 0), (SELECT COALESCE(MAX(e.number), 0) FROM entry e WHERE e.list = list.id))
		WHERE machine = ?`, machine); err != nil {
		return fmt.Errorf("db: end the list of machine %s: %w", machine, mapBusy(err))
	}
	return nil
}

func (t *Tx) appendEntry(now time.Time, kind entry.Kind, key string, value any, files []string) (entry.Entry, error) {
	raw, err := entry.Encode(value)
	if err != nil {
		return entry.Entry{}, fmt.Errorf("db: entry of %s %s: %w", kind, key, err)
	}
	// The connection would repair these on their way in, and the hash is made before that.
	key = strings.ToValidUTF8(key, replacementText)
	files = slices.Compact(slices.Sorted(slices.Values(files)))
	if files == nil {
		files = []string{}
	}
	e := entry.Entry{
		List: t.own.id, Number: t.own.number + 1, At: now.UTC().Truncate(time.Millisecond),
		Kind: kind, Key: key, Value: raw, Files: files,
	}
	entry.Sign(t.own.key, t.own.hash, &e)
	names, err := json.Marshal(files)
	if err != nil {
		return entry.Entry{}, fmt.Errorf("db: entry of %s %s: %w", kind, key, err)
	}
	if _, err := t.exec(`INSERT INTO entry (list, number, at, kind, key, value, files, hash, signature, applied)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 1)`,
		e.List, e.Number, entry.FormatTime(e.At), string(kind), key, packer().EncodeAll(raw, nil), string(names),
		e.Hash[:], e.Signature); err != nil {
		return entry.Entry{}, fmt.Errorf("db: entry %d: %w", e.Number, mapBusy(err))
	}
	t.own.number, t.own.hash, t.added = e.Number, e.Hash, true
	return e, nil
}

// packer and unpacker are shared, because each holds tables of its own and is safe for
// several goroutines. Their options are constants zstd accepts, so neither can fail.
var packer = sync.OnceValue(func() *zstd.Encoder {
	enc, _ := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.EncoderLevelFromZstd(3)), zstd.WithEncoderConcurrency(1))
	return enc
})

var unpacker = sync.OnceValue(func() *zstd.Decoder {
	dec, _ := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1))
	return dec
})

// ListHeads returns the last entry of every list here, this machine's and the others'. A list that
// ended is told of and read up to its end alone: this machine may have taken more of it before it
// heard that its machine was removed, which nobody who gets the list later is to have. One that
// ended before its first entry is left out.
func (d *DB) ListHeads() ([]entry.Head, error) {
	rows, err := d.sqlDB.QueryContext(context.Background(), `SELECT l.id, l.machine, l.public_key, e.number, e.hash
		FROM list l JOIN entry e ON e.list = l.id AND e.number = (SELECT MAX(number) FROM entry WHERE list = l.id AND number <= COALESCE(l.ends_at, number))
		ORDER BY l.id`)
	if err != nil {
		return nil, fmt.Errorf("db: list heads: %w", mapBusy(err))
	}
	out, err := collectRows(rows, func(s rowScanner) (entry.Head, error) {
		var h entry.Head
		var hash []byte
		err := s.Scan(&h.List, &h.Machine, &h.PublicKey, &h.Number, &hash)
		copy(h.Hash[:], hash)
		return h, err
	})
	if err != nil {
		return nil, fmt.Errorf("db: list heads: %w", mapBusy(err))
	}
	return out, nil
}

// entryOverhead is what an entry weighs beside its value and its files' names: its
// numbers, hash and signature.
const entryOverhead = 256

// ListRead returns the entries of a list after a number, in order, at most max and as many as fit
// in maxBytes. The first one comes whatever its size: a reader asks on from the last entry it
// got, and with none it would ask for the same for ever.
func (d *DB) ListRead(list string, after int64, max, maxBytes int) (out []entry.Entry, err error) {
	rows, err := d.sqlDB.QueryContext(context.Background(), `SELECT number, at, kind, key, value, files, hash, signature
		FROM entry WHERE list = ?1 AND number > ?2 AND number <= COALESCE((SELECT ends_at FROM list WHERE id = ?1), number) ORDER BY number LIMIT ?3`, list, after, max)
	if err != nil {
		return nil, fmt.Errorf("db: read list %s: %w", list, mapBusy(err))
	}
	defer func() { _ = rows.Close() }() // what it read is checked below
	size := 0
	for rows.Next() {
		e, err := scanEntry(rows)
		if err != nil {
			return nil, fmt.Errorf("db: read list %s after %d: %w", list, after, err)
		}
		e.List = list
		size += entryOverhead + len(e.Key) + len(e.Value)
		for _, f := range e.Files {
			size += len(f)
		}
		if len(out) > 0 && size > maxBytes {
			return out, nil
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("db: read list %s: %w", list, mapBusy(err))
	}
	return out, nil
}

func scanEntry(s rowScanner) (entry.Entry, error) {
	var e entry.Entry
	var packed, hash []byte
	var kind, files string
	if err := s.Scan(&e.Number, textTime{&e.At}, &kind, &e.Key, &packed, &files, &hash, &e.Signature); err != nil {
		return e, mapBusy(err)
	}
	e.Kind = entry.Kind(kind)
	copy(e.Hash[:], hash)
	value, err := unpacker().DecodeAll(packed, nil)
	if err != nil {
		return e, fmt.Errorf("entry %d: %w", e.Number, err)
	}
	e.Value = value
	if err := json.Unmarshal([]byte(files), &e.Files); err != nil {
		return e, fmt.Errorf("entry %d: files: %w", e.Number, err)
	}
	return e, nil
}

// told reports whether this machine's list has an entry of a key.
func (t *Tx) told(kind entry.Kind, key string) (bool, error) {
	var yes bool
	if err := t.queryRow(`SELECT EXISTS (SELECT 1 FROM entry WHERE kind = ? AND key = ?
		AND list = (SELECT id FROM list WHERE machine = ?))`, string(kind), key, t.machine).Scan(&yes); err != nil {
		return false, fmt.Errorf("db: entries of %s %s: %w", kind, key, mapBusy(err))
	}
	return yes, nil
}

// toldByAny reports whether any list that is here has an entry of a key, whoever made it.
func (t *Tx) toldByAny(kind entry.Kind, key string) (yes bool, err error) {
	if err := t.queryRow(`SELECT EXISTS (SELECT 1 FROM entry WHERE kind = ? AND key = ?)`, string(kind), key).Scan(&yes); err != nil {
		return false, fmt.Errorf("db: entries of %s %s: %w", kind, key, mapBusy(err))
	}
	return yes, nil
}

// RoundTold returns the entry of this machine's list that has a round as it is here now. ok is
// false for a round that has none: nothing was told of it, some news of it is still owed, or
// this machine tells nothing any more, see ErrKeyLost.
func (d *DB) RoundTold(bindingID string, number int) (list string, at int64, ok bool, err error) {
	err = d.sqlDB.QueryRowContext(context.Background(), `SELECT e.list, e.number FROM entry e JOIN list l ON l.id = e.list
		WHERE e.kind = ? AND e.key = ? AND l.machine = ? AND l.ends_at IS NULL
			AND NOT EXISTS (SELECT 1 FROM round WHERE binding_id = ? AND number = ? AND owes_entry = 1)
		ORDER BY e.number DESC LIMIT 1`,
		string(entry.KindRound), roundKey(bindingID, number), d.machine, bindingID, number).Scan(&list, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return "", 0, false, nil
	}
	if err != nil {
		return "", 0, false, fmt.Errorf("db: the entry of round %d of %s: %w", number, bindingID, mapBusy(err))
	}
	return list, at, true, nil
}

// roundKey is the key of a round's entries.
func roundKey(bindingID string, number int) string { return fmt.Sprintf("%s/%d", bindingID, number) }
