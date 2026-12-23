package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/fuad-daoud/relevo/internal/entry"
	"github.com/fuad-daoud/relevo/internal/keys"
	"github.com/fuad-daoud/relevo/internal/refusal"
)

var (
	// ErrPairedBefore refuses a new key for a machine that another one can know by the key it
	// has: that one holds it to the key for ever.
	ErrPairedBefore = refusal.Sentinel("this machine was paired, and its other machines know it by its key, so it keeps that one; " +
		"for another key it has to become a new machine, with `relevo machine renew`")
	// ErrOpenOnServer refuses one while a server works for the key this machine has.
	ErrOpenOnServer = refusal.Sentinel("a server still works for this machine's key; wait for the round or the chain there to end, or stop it")
)

// ClientKeyPut stores the key this machine is known by, and signs its list with it. Before the
// first pairing any key may take the place of the one there is, and after it only the one that
// the list has. also runs in the transaction that stores the key.
//
// The key and the list are in different databases. A process that dies between the two leaves
// a list with the old key, which the next change or the next pairing signs again, see openList.
// A pairing cannot come between them: it stores its peer where the key is, and only while the
// key is still the one that the other machine was told.
func (d *DB) ClientKeyPut(now time.Time, key keys.Keypair, also func(*Tx) error) error {
	raw, err := keys.MarshalPrivate(key)
	if err != nil {
		return err
	}
	public := keys.MarshalPublic(key.Public, "")
	list, err := d.listKey()
	if err != nil {
		return err
	}
	if err := d.privateHalf().Tx(func(t *Tx) error {
		stored, _, err := t.SecretGet(ClientKey)
		if err != nil {
			return err
		}
		if public != list.publicKey && public != publicOf(stored) {
			if known, err := t.hasPeer(); err != nil || known || list.paired {
				return errors.Join(err, ErrPairedBefore)
			}
		}
		if also != nil {
			if err := also(t); err != nil {
				return err
			}
		}
		return t.SecretPut(ClientKey, raw, now)
	}); err != nil {
		return err
	}
	if list.publicKey == "" || list.publicKey == public || list.paired {
		return nil
	}
	_, err = d.ListOpen(now)
	return err
}

// KeyLost reports whether this machine was paired and has another key than its list, or none,
// or went on without its list for that reason: ErrKeyLost is then what every entry fails with.
// It asks for the stored key, as a process that has the right one in memory has it until it ends.
func (d *DB) KeyLost() (bool, error) {
	list, err := d.listKey()
	if err != nil || !list.paired || list.publicKey == "" {
		return false, err
	}
	if list.ended {
		return true, nil
	}
	read := d.privateHalf().SecretGet
	if d.signer != nil {
		read = d.signer.read
	}
	raw, _, err := read(ClientKey)
	return err == nil && publicOf(raw) != list.publicKey, err
}

// publicOf is empty for a stored key that is missing or cannot be read.
func publicOf(raw []byte) string {
	key, err := keys.ParsePrivate(raw)
	if err != nil {
		return ""
	}
	return keys.MarshalPublic(key.Public, "")
}

// listedKey is what this machine's list says of its key, the zero value where it has no list.
type listedKey struct {
	publicKey     string
	ended, paired bool
}

func (d *DB) listKey() (l listedKey, err error) {
	ctx := context.Background()
	err = d.sqlDB.QueryRowContext(ctx, `SELECT public_key, ends_at IS NOT NULL FROM list WHERE machine = ?`, d.machine).Scan(&l.publicKey, &l.ended)
	if errors.Is(err, sql.ErrNoRows) {
		return l, nil
	}
	if err != nil {
		return l, fmt.Errorf("db: the key of this machine's list: %w", mapBusy(err))
	}
	l.paired, err = everPaired(ctx, d.sqlDB, d.machine)
	return l, err
}

func (t *Tx) everPaired() (bool, error) { return everPaired(t.ctx, t.conn, t.machine) }

// everPaired reports whether another machine can have some of what this one wrote. The peers do
// not say that, since one that was removed is none.
func everPaired(ctx context.Context, q queryer, machine string) (yes bool, err error) {
	if err := q.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM list WHERE machine <> ?1)
		OR EXISTS (SELECT 1 FROM entry e JOIN list l ON l.id = e.list WHERE e.kind = ?2 AND e.key <> ?1 AND l.machine = ?1)`,
		machine, string(entry.KindMachine)).Scan(&yes); err != nil {
		return false, fmt.Errorf("db: whether this machine was paired: %w", mapBusy(err))
	}
	return yes, nil
}

// FreeOfServers returns ErrOpenOnServer while a server works for the key this machine has.
func (d *DB) FreeOfServers() error {
	var works bool
	if err := d.sqlDB.QueryRowContext(context.Background(), `SELECT
			EXISTS (SELECT 1 FROM round r JOIN binding b ON b.id = r.binding_id
				WHERE b.machine = ?1 AND b.owner = '' AND b.removed_at IS NULL AND COALESCE(b.server, '') <> '' AND r.outcome = ?2
				AND EXISTS (SELECT 1 FROM event p WHERE p.binding_id = r.binding_id AND p.round = r.number AND p.kind IN ('prompt', 'plan')))
			OR EXISTS (SELECT 1 FROM chain WHERE machine = ?1 AND owner = '' AND removed_at IS NULL AND COALESCE(server, '') <> '' AND status = ?3)`,
		d.machine, OutcomeOpen, runningStatus).Scan(&works); err != nil {
		return fmt.Errorf("db: rounds on servers: %w", mapBusy(err))
	}
	if works {
		return ErrOpenOnServer
	}
	return nil
}

// resignBatch is how many entries are in memory at once: a machine can have years of them.
const resignBatch = 256

// signAgain signs this machine's whole list with key and returns where it ends, so that another
// machine can check all of it with one key. The entry that names the key names the new one, so
// every hash after it is a new one too. That is only possible while no other machine has any of it.
func (t *Tx) signAgain(id string, key keys.Keypair) (*ownList, error) {
	last := &ownList{id: id, key: key.Private}
	publicKey := keys.MarshalPublic(key.Public, "")
	for {
		rows, err := t.conn.QueryContext(t.ctx, `SELECT number, at, kind, key, value, files, hash, signature
			FROM entry WHERE list = ? AND number > ? ORDER BY number LIMIT ?`, id, last.number, resignBatch)
		if err != nil {
			return nil, fmt.Errorf("db: sign list %s again: %w", id, mapBusy(err))
		}
		part, err := collectRows(rows, scanEntry)
		if err != nil {
			return nil, fmt.Errorf("db: sign list %s again after %d: %w", id, last.number, err)
		}
		if len(part) == 0 {
			break
		}
		for _, e := range part {
			e.List = id
			if err := t.signEntryAgain(&e, last, publicKey); err != nil {
				return nil, fmt.Errorf("db: sign entry %s/%d again: %w", id, e.Number, err)
			}
			last.number, last.hash = e.Number, e.Hash
		}
	}
	for _, stmt := range []string{`UPDATE list SET public_key = ? WHERE machine = ?`, `UPDATE machine SET public_key = ? WHERE id = ?`} {
		if _, err := t.exec(stmt, publicKey, t.machine); err != nil {
			return nil, fmt.Errorf("db: sign this machine's list again: %w", mapBusy(err))
		}
	}
	return last, nil
}

func (t *Tx) signEntryAgain(e *entry.Entry, after *ownList, publicKey string) error {
	if e.Kind == entry.KindMachine && e.Key == t.machine {
		var v entry.Machine
		if err := json.Unmarshal(e.Value, &v); err != nil {
			return err
		}
		v.PublicKey = publicKey
		raw, err := entry.Encode(v)
		if err != nil {
			return err
		}
		e.Value = raw
		if _, err := t.exec(`UPDATE entry SET value = ? WHERE list = ? AND number = ?`, packer().EncodeAll(raw, nil), e.List, e.Number); err != nil {
			return mapBusy(err)
		}
	}
	entry.Sign(after.key, after.hash, e)
	_, err := t.exec(`UPDATE entry SET hash = ?, signature = ? WHERE list = ? AND number = ?`, e.Hash[:], e.Signature, e.List, e.Number)
	return mapBusy(err)
}
