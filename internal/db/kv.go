package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// The key-value surface: one row holds one whole JSON document. Reads come on
// both *DB and *Tx; writes are *Tx only, with *DB wrappers that open a
// transaction.
//
// The rows are in the private database, so a *DB method goes there whichever
// handle it is called on, and a transaction has to be one of Private. The
// usage-limit ledgers are the exception, see ledgerKeys.

// ledgerKeys are the documents kept in store_meta instead of kv. A limit is
// recorded together with the stamp that says this machine wrote it last, and the
// stamps and the clock are in the shared database: from the private one the pair
// could not be one transaction. A transaction that writes one is therefore of the
// shared database, and cannot touch any other key.
var ledgerKeys = []string{"ledger", "serve.ledger"}

func isLedger(key string) bool { return slices.Contains(ledgerKeys, key) }

// fileOf is the database key's row is in.
func (d *DB) fileOf(key string) *DB {
	if isLedger(key) {
		return d
	}
	return d.Private()
}

// KV is the minimal key-value surface the small stores share. Packages that
// must not import internal/store take a db.KV instead.
type KV interface {
	KVGet(key string) ([]byte, bool, error)
	KVPut(key string, value []byte) error
	KVDelete(key string) error
}

var _ KV = (*DB)(nil)

// KVGet returns the JSON document stored for key; ok is false when the row is
// absent.
func (d *DB) KVGet(key string) ([]byte, bool, error) {
	return kvGet(context.Background(), d.fileOf(key).sqlDB, key)
}

func (t *Tx) KVGet(key string) ([]byte, bool, error) { return kvGet(t.ctx, t.conn, key) }

// KVScanLive returns every live-overlay document in one statement, keyed by
// its full kv key. A listing merges these by record id instead of reading one
// key per row, so its kv cost stays constant whatever the row count.
func (d *DB) KVScanLive() (map[string][]byte, error) {
	return kvScanLive(context.Background(), d.Private().sqlDB)
}

func (t *Tx) KVScanLive() (map[string][]byte, error) { return kvScanLive(t.ctx, t.conn) }

// kvScanLiveRow is one kv row the live scan returns.
type kvScanLiveRow struct {
	key   string
	value []byte
}

func scanKVScanLiveRow(s rowScanner) (kvScanLiveRow, error) {
	var key, value string
	if err := s.Scan(&key, &value); err != nil {
		return kvScanLiveRow{}, err
	}
	return kvScanLiveRow{key: key, value: []byte(value)}, nil
}

// kvScanLive reads the whole live-overlay namespace in a single ranged
// statement. The bounds are exactly the `live/` prefix: `/` (0x2F) and `0`
// (0x30) are adjacent bytes, so the interval holds precisely the keys starting
// with `live/` whatever follows. A ranged read stays one constant-size
// statement for any row count, where a batched IN list would grow with it.
func kvScanLive(ctx context.Context, q queryer) (map[string][]byte, error) {
	rows, err := q.QueryContext(ctx, `SELECT key, value_json FROM kv WHERE key >= 'live/' AND key < 'live0'`)
	if err != nil {
		return nil, fmt.Errorf("db: kv scan live: %w", mapBusy(err))
	}
	pairs, err := collectRows(rows, scanKVScanLiveRow)
	if err != nil {
		return nil, fmt.Errorf("db: kv scan live: %w", mapBusy(err))
	}
	out := make(map[string][]byte, len(pairs))
	for _, p := range pairs {
		out[p.key] = p.value
	}
	return out, nil
}

func kvGet(ctx context.Context, q queryer, key string) ([]byte, bool, error) {
	if isLedger(key) {
		value, ok, err := metaGet(ctx, q, key)
		if err != nil || !ok {
			return nil, false, err
		}
		return []byte(value), true, nil
	}
	var value string
	err := q.QueryRowContext(ctx, `SELECT value_json FROM kv WHERE key = ?`, key).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("db: kv get %s: %w", key, mapBusy(err))
	}
	return []byte(value), true, nil
}

// KVPut upserts key's whole document in one short transaction. value must be
// valid JSON, else ErrInvalid: the row's contract is one exact JSON document.
func (d *DB) KVPut(key string, value []byte) error {
	return d.fileOf(key).Tx(func(t *Tx) error { return t.KVPut(key, value) })
}

func (t *Tx) KVPut(key string, value []byte) error {
	if !json.Valid(value) {
		return fmt.Errorf("db: kv put %s: value is not valid JSON: %w", key, ErrInvalid)
	}
	if isLedger(key) {
		return t.MetaPut(key, string(value))
	}
	if _, err := t.exec(`INSERT OR REPLACE INTO kv (key, value_json, updated_at) VALUES (?, ?, ?)`,
		key, string(value), time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		return fmt.Errorf("db: kv put %s: %w", key, mapBusy(err))
	}
	return nil
}

func (d *DB) KVDelete(key string) error {
	return d.fileOf(key).Tx(func(t *Tx) error { return t.KVDelete(key) })
}

func (t *Tx) KVDelete(key string) error {
	if isLedger(key) {
		return t.metaDelete(key)
	}
	if _, err := t.exec(`DELETE FROM kv WHERE key = ?`, key); err != nil {
		return fmt.Errorf("db: kv delete %s: %w", key, mapBusy(err))
	}
	return nil
}

// KVKeys returns every key with the given prefix, sorted. It lists the kv rows
// alone, so a ledger is not among them.
func (d *DB) KVKeys(prefix string) ([]string, error) {
	return kvKeys(context.Background(), d.Private().sqlDB, prefix)
}

func (t *Tx) KVKeys(prefix string) ([]string, error) { return kvKeys(t.ctx, t.conn, prefix) }

func kvKeys(ctx context.Context, q queryer, prefix string) ([]string, error) {
	rows, err := q.QueryContext(ctx, `SELECT key FROM kv ORDER BY key`)
	if err != nil {
		return nil, fmt.Errorf("db: kv keys: %w", mapBusy(err))
	}
	keys, err := collectRows(rows, scanString)
	if err != nil {
		return nil, fmt.Errorf("db: kv keys: %w", mapBusy(err))
	}
	var out []string
	for _, key := range keys {
		if strings.HasPrefix(key, prefix) {
			out = append(out, key)
		}
	}
	return out, nil
}

// PrefixKV wraps a KV so every key is namespaced with Prefix, which is how the
// serve-wide gate and availability records live under `serve.` in the one
// machine database without colliding with this machine's own rows.
type PrefixKV struct {
	KV     KV
	Prefix string
}

var _ KV = PrefixKV{}

func (p PrefixKV) KVGet(key string) ([]byte, bool, error) { return p.KV.KVGet(p.Prefix + key) }

func (p PrefixKV) KVPut(key string, value []byte) error { return p.KV.KVPut(p.Prefix+key, value) }

func (p PrefixKV) KVDelete(key string) error { return p.KV.KVDelete(p.Prefix + key) }

// KVKeys returns every key whose full name starts with Prefix + prefix, with
// Prefix stripped, so a caller sees the keys of its own namespace. The KV
// interface carries no KVKeys, so the store is asked through a narrow
// assertion; a store that cannot list keys yields none.
func (p PrefixKV) KVKeys(prefix string) ([]string, error) {
	lister, ok := p.KV.(interface {
		KVKeys(prefix string) ([]string, error)
	})
	if !ok {
		return nil, nil
	}
	keys, err := lister.KVKeys(p.Prefix + prefix)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, strings.TrimPrefix(k, p.Prefix))
	}
	return out, nil
}

// KVTx is the kv surface inside one BEGIN IMMEDIATE transaction.
type KVTx interface {
	KVGet(key string) ([]byte, bool, error)
	KVPut(key string, value []byte) error
	KVDelete(key string) error
	KVKeys(prefix string) ([]string, error)
}

// DBTxKV is the transactional kv surface the mastermind registry and the channel
// claims need: the four kv calls plus Tx to run a read-modify-write atomically.
type DBTxKV interface {
	KVTx
	Tx(fn func(KVTx) error) error
}

// TxKV adapts a *DB to DBTxKV: the four kv calls use the handle's own short
// transactions, and Tx narrows a transaction on the private database to KVTx.
type TxKV struct{ DB *DB }

var _ DBTxKV = TxKV{}

func (a TxKV) KVGet(key string) ([]byte, bool, error) { return a.DB.KVGet(key) }

func (a TxKV) KVPut(key string, value []byte) error { return a.DB.KVPut(key, value) }

func (a TxKV) KVDelete(key string) error { return a.DB.KVDelete(key) }

func (a TxKV) KVKeys(prefix string) ([]string, error) { return a.DB.KVKeys(prefix) }

func (a TxKV) Tx(fn func(KVTx) error) error {
	return a.DB.Private().Tx(func(t *Tx) error { return fn(t) })
}
