package db

import (
	"context"
	"crypto/ed25519"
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
)

// ownListKey is the store_meta row naming the list this machine writes.
const ownListKey = "own_list"

// ErrNoList refuses an entry on a handle that has no list of its own: one opened for no
// machine, one opened for reading, or one of the private database.
var ErrNoList = errors.New("this handle writes no list of changes")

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
// would have told of, and reports whether it did. With a list already there it does
// nothing.
func (d *DB) ListOpen(now time.Time) (opened bool, err error) {
	err = d.Tx(func(t *Tx) error {
		opened, err = t.openList(now)
		return err
	})
	return opened, err
}

// openList finds this machine's list for the rest of the transaction, and makes it when
// there is none. opened is whether this call made it.
func (t *Tx) openList(now time.Time) (opened bool, err error) {
	if t.own != nil {
		return false, nil
	}
	if t.signer == nil {
		return false, fmt.Errorf("db: entry: %w", ErrNoList)
	}
	id, ok, err := t.MetaGet(ownListKey)
	if err != nil {
		return false, err
	}
	if !ok {
		key, err := t.signer.keyFor("")
		if err != nil {
			return false, err
		}
		if err := t.newList(now, key); err != nil {
			return false, err
		}
		if t.news != nil {
			// What this transaction did so far is told with everything else.
			t.news = &news{}
		}
		return true, t.tellEverything(now)
	}
	return false, t.resumeList(now, id)
}

// resumeList goes on with a list that is there. Where the machine has another key by now
// it ends there and a new one begins, because nobody could check both halves with one key.
func (t *Tx) resumeList(now time.Time, id string) error {
	l := &ownList{id: id}
	var publicKey string
	var hash []byte
	err := t.queryRow(`SELECT l.public_key, e.number, e.hash FROM list l JOIN entry e ON e.list = l.id
		WHERE l.id = ? ORDER BY e.number DESC LIMIT 1`, id).Scan(&publicKey, &l.number, &hash)
	if err != nil {
		return fmt.Errorf("db: the end of this machine's list: %w", mapBusy(err))
	}
	key, err := t.signer.keyFor(publicKey)
	if err != nil {
		return err
	}
	if keys.MarshalPublic(key.Public, "") == publicKey {
		copy(l.hash[:], hash)
		l.key = key.Private
		t.own = l
		return nil
	}
	if _, err := t.exec(`UPDATE list SET ends_at = ? WHERE id = ?`, l.number, id); err != nil {
		return fmt.Errorf("db: end this machine's list: %w", mapBusy(err))
	}
	return t.newList(now, key)
}

// newList begins a list for this machine, with the entry that says which machine it is.
func (t *Tx) newList(now time.Time, key keys.Keypair) error {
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
	if err := t.MetaPut(ownListKey, l.id); err != nil {
		return err
	}
	t.own = l
	return t.tellMachine(now)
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
	t.own.number, t.own.hash = e.Number, e.Hash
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

// ListHeads returns the last entry of every list here, this machine's and the others'.
func (d *DB) ListHeads() ([]entry.Head, error) {
	rows, err := d.sqlDB.QueryContext(context.Background(), `SELECT l.id, l.machine, l.public_key, e.number, e.hash
		FROM list l LEFT JOIN entry e ON e.list = l.id AND e.number = (SELECT MAX(number) FROM entry WHERE list = l.id)
		ORDER BY l.id`)
	if err != nil {
		return nil, fmt.Errorf("db: list heads: %w", mapBusy(err))
	}
	out, err := collectRows(rows, func(s rowScanner) (entry.Head, error) {
		var h entry.Head
		var hash []byte
		err := s.Scan(&h.List, &h.Machine, &h.PublicKey, orZero[int64]{&h.Number}, &hash)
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

// ListRead returns the entries of a list after a number, in order, as many as fit in
// maxBytes. The first one comes whatever its size: a reader asks on from the last entry it
// got, and with none it would ask for the same for ever.
func (d *DB) ListRead(list string, after int64, maxBytes int) (out []entry.Entry, err error) {
	rows, err := d.sqlDB.QueryContext(context.Background(), `SELECT number, at, kind, key, value, files, hash, signature
		FROM entry WHERE list = ? AND number > ? ORDER BY number`, list, after)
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
		AND list = (SELECT value FROM store_meta WHERE key = ?))`, string(kind), key, ownListKey).Scan(&yes); err != nil {
		return false, fmt.Errorf("db: entries of %s %s: %w", kind, key, mapBusy(err))
	}
	return yes, nil
}
