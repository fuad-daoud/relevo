package db

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/fuad-daoud/relevo/internal/entry"
	"github.com/fuad-daoud/relevo/internal/keys"
	"github.com/fuad-daoud/relevo/internal/refusal"
)

var (
	// ErrPairedBefore refuses a new key for what this machine wrote once another machine can
	// have some of it: that one would hold it to the old key for ever.
	ErrPairedBefore = errors.New("this machine was paired before, and the other one knows it by its key")
	// ErrOpenOnServer refuses it while a server works for the key this machine has.
	ErrOpenOnServer = refusal.Sentinel("a server still works for this machine's key; wait for the round or the chain there to end, or stop it")
)

// resignBatch is how many entries are in memory at once: a machine can have years of them.
const resignBatch = 256

// ListResign signs everything this machine wrote again, with key, so that another machine
// can check all of it with one. The entry that names the key names the new one, so every
// hash after it is a new one too. That is only possible while no other machine has any of it.
//
// The caller stores key as NextClientKey before, and as ClientKey after.
func (t *Tx) ListResign(now time.Time, key keys.Keypair) error {
	if err := t.mayResign(); err != nil {
		return err
	}
	if _, err := t.openList(now); err != nil {
		return err
	}
	publicKey := keys.MarshalPublic(key.Public, "")
	rows, err := t.conn.QueryContext(t.ctx, `SELECT id FROM list WHERE machine = ? AND public_key <> ?`, t.machine, publicKey)
	if err != nil {
		return fmt.Errorf("db: this machine's lists: %w", mapBusy(err))
	}
	lists, err := collectRows(rows, scanString)
	if err != nil {
		return fmt.Errorf("db: this machine's lists: %w", mapBusy(err))
	}
	for _, id := range lists {
		last, err := t.resignList(id, key, publicKey)
		if err != nil {
			return err
		}
		if id == t.own.id {
			t.own = last
		}
	}
	for _, stmt := range []string{`UPDATE list SET public_key = ? WHERE machine = ?`, `UPDATE machine SET public_key = ? WHERE id = ?`} {
		if _, err := t.exec(stmt, publicKey, t.machine); err != nil {
			return fmt.Errorf("db: sign this machine's lists again: %w", mapBusy(err))
		}
	}
	return nil
}

// mayResign says whether what this machine wrote is still its alone. The peers do not
// answer that, since one that was removed is none.
func (t *Tx) mayResign() error {
	var paired, onServer bool
	if err := t.queryRow(`SELECT
			EXISTS (SELECT 1 FROM list WHERE machine <> ?1)
				OR EXISTS (SELECT 1 FROM entry e JOIN list l ON l.id = e.list WHERE e.kind = ?2 AND e.key <> ?1 AND l.machine = ?1),
			EXISTS (SELECT 1 FROM round r JOIN binding b ON b.id = r.binding_id
				WHERE b.machine = ?1 AND b.owner = '' AND b.removed_at IS NULL AND COALESCE(b.server, '') <> '' AND r.outcome = ?3
				AND EXISTS (SELECT 1 FROM event p WHERE p.binding_id = r.binding_id AND p.round = r.number AND p.kind IN ('prompt', 'plan')))
				OR EXISTS (SELECT 1 FROM chain WHERE machine = ?1 AND owner = '' AND removed_at IS NULL AND COALESCE(server, '') <> '' AND status = ?4)`,
		t.machine, string(entry.KindMachine), OutcomeOpen, runningStatus).Scan(&paired, &onServer); err != nil {
		return fmt.Errorf("db: sign this machine's lists again: %w", mapBusy(err))
	}
	switch {
	case paired:
		return ErrPairedBefore
	case onServer:
		return ErrOpenOnServer
	}
	return nil
}

// resignList signs one list again and returns where it ends.
func (t *Tx) resignList(id string, key keys.Keypair, publicKey string) (*ownList, error) {
	last := &ownList{id: id, key: key.Private}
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
			return last, nil
		}
		for _, e := range part {
			e.List = id
			if err := t.resignEntry(&e, last, publicKey); err != nil {
				return nil, fmt.Errorf("db: sign entry %s/%d again: %w", id, e.Number, err)
			}
			last.number, last.hash = e.Number, e.Hash
		}
	}
}

func (t *Tx) resignEntry(e *entry.Entry, after *ownList, publicKey string) error {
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
