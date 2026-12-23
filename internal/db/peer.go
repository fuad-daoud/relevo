package db

import (
	"context"
	"fmt"
	"time"

	"github.com/fuad-daoud/relevo/internal/entry"
)

// PeerSync is what the last exchange with a peer left. It is all zero before the first one.
type PeerSync struct {
	// SyncedAt is when the two last had nothing left to give each other.
	SyncedAt time.Time
	// Behind is how many entries the peer had that this machine had not.
	Behind int64
	// Skew is how far the peer's clock is ahead of the one here.
	Skew time.Duration
	// Version is the sync version the peer speaks.
	Version int
	// Error is a word for why nothing is exchanged, never the text of an error. It is empty for
	// a peer that is only away.
	Error string
}

// PeerSynced saves what an exchange with a peer left, and with heads how far the peer said it has
// every list; nil leaves that as it is. A machine that is no peer any more is left alone.
func (d *DB) PeerSynced(machine string, s PeerSync, heads []entry.Head) error {
	return d.privateHalf().Tx(func(t *Tx) error {
		var at *time.Time
		if !s.SyncedAt.IsZero() {
			at = &s.SyncedAt
		}
		if _, err := t.exec(`UPDATE peer SET synced_at = ?, behind = ?, skew_ms = ?, version = ?, error = ? WHERE machine = ?`,
			timeOrNull(at), s.Behind, s.Skew.Milliseconds(), s.Version, s.Error, machine); err != nil {
			return fmt.Errorf("db: peer %s: %w", machine, mapBusy(err))
		}
		if heads != nil {
			// The peer names every list it has, so what it does not name any more it has not.
			if _, err := t.exec(`DELETE FROM peer_head WHERE machine = ?`, machine); err != nil {
				return fmt.Errorf("db: heads of peer %s: %w", machine, mapBusy(err))
			}
		}
		for _, h := range heads {
			if _, err := t.exec(`INSERT INTO peer_head (machine, list, number) SELECT machine, ?, ? FROM peer WHERE machine = ?
				ON CONFLICT (machine, list) DO UPDATE SET number = excluded.number`, h.List, h.Number, machine); err != nil {
				return fmt.Errorf("db: heads of peer %s: %w", machine, mapBusy(err))
			}
		}
		return nil
	})
}

// PeerHead is the last entry of a list that a peer said it has.
type PeerHead struct {
	Machine string
	List    string
	Number  int64
}

func (d *DB) PeerHeads() ([]PeerHead, error) {
	rows, err := d.privateHalf().sqlDB.QueryContext(context.Background(), `SELECT machine, list, number FROM peer_head ORDER BY machine, list`)
	if err != nil {
		return nil, fmt.Errorf("db: heads of peers: %w", mapBusy(err))
	}
	out, err := collectRows(rows, func(s rowScanner) (h PeerHead, err error) {
		err = s.Scan(&h.Machine, &h.List, &h.Number)
		return h, err
	})
	if err != nil {
		return nil, fmt.Errorf("db: heads of peers: %w", mapBusy(err))
	}
	return out, nil
}
