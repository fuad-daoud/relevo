package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// Peers and the invite are in the private database: a *DB read goes there by itself, and
// a transaction that touches one has to be one of Private.

// Peer is a machine this one was paired with. Its name and key are in KnownMachine.
type Peer struct {
	Machine     string
	Address     string
	Fingerprint string
	// Dials is whether this machine connects to the peer, and not the other way round.
	Dials    bool
	PairedAt time.Time
	PeerSync
}

func (d *DB) Peers() ([]Peer, error) {
	rows, err := d.privateHalf().sqlDB.QueryContext(context.Background(),
		`SELECT machine, address, fingerprint, dials, paired_at, synced_at, behind, skew_ms, version, error FROM peer ORDER BY machine`)
	if err != nil {
		return nil, fmt.Errorf("db: peers: %w", mapBusy(err))
	}
	out, err := collectRows(rows, func(s rowScanner) (p Peer, err error) {
		var skew int64
		var synced *time.Time
		err = s.Scan(&p.Machine, &p.Address, &p.Fingerprint, &p.Dials, textTime{&p.PairedAt},
			textTimePtr{&synced}, &p.Behind, &skew, &p.Version, &p.Error)
		if synced != nil {
			p.SyncedAt = *synced
		}
		p.Skew = time.Duration(skew) * time.Millisecond
		return p, err
	})
	if err != nil {
		return nil, fmt.Errorf("db: peers: %w", mapBusy(err))
	}
	return out, nil
}

// PeerPut saves a peer over the one with the same machine. How the exchanges with that one went
// goes: a machine that joins again may be reached another way and begins anew. How far it said it
// has each list stays, as a daemon that runs saves that only when it changes.
func (t *Tx) PeerPut(p Peer) error {
	if _, err := t.exec(`INSERT OR REPLACE INTO peer (machine, address, fingerprint, dials, paired_at) VALUES (?, ?, ?, ?, ?)`,
		p.Machine, p.Address, p.Fingerprint, p.Dials, formatTime(p.PairedAt)); err != nil {
		return fmt.Errorf("db: peer %s: %w", p.Machine, mapBusy(err))
	}
	return nil
}

func (t *Tx) hasPeer() (yes bool, err error) {
	if err := t.queryRow(`SELECT EXISTS (SELECT 1 FROM peer)`).Scan(&yes); err != nil {
		return false, fmt.Errorf("db: peers: %w", mapBusy(err))
	}
	return yes, nil
}

func (t *Tx) PeerDelete(machine string) error {
	for _, table := range []string{"peer", "peer_head"} {
		if _, err := t.exec(`DELETE FROM `+table+` WHERE machine = ?`, machine); err != nil {
			return fmt.Errorf("db: delete peer %s: %w", machine, mapBusy(err))
		}
	}
	return nil
}

// Invite is one offer to pair. Code is a secret.
type Invite struct {
	ID        string
	Code      []byte
	ExpiresAt time.Time
	Tries     int
}

// InviteGet returns the one invite there is, whether it can still be used or not.
func (d *DB) InviteGet() (Invite, bool, error) {
	return inviteGet(context.Background(), d.privateHalf().sqlDB)
}

func (t *Tx) InviteGet() (Invite, bool, error) { return inviteGet(t.ctx, t.conn) }

func inviteGet(ctx context.Context, q queryer) (v Invite, ok bool, err error) {
	err = q.QueryRowContext(ctx, `SELECT id, code, expires_at, tries FROM invite`).
		Scan(&v.ID, &v.Code, textTime{&v.ExpiresAt}, &v.Tries)
	if errors.Is(err, sql.ErrNoRows) {
		return Invite{}, false, nil
	}
	if err != nil {
		return Invite{}, false, fmt.Errorf("db: invite: %w", mapBusy(err))
	}
	return v, true, nil
}

// InvitePut saves an invite in the place of whichever there was.
func (t *Tx) InvitePut(v Invite) error {
	if _, err := t.exec(`DELETE FROM invite WHERE id <> ?`, v.ID); err != nil {
		return fmt.Errorf("db: replace the invite: %w", mapBusy(err))
	}
	if _, err := t.exec(`INSERT OR REPLACE INTO invite (id, code, expires_at, tries) VALUES (?, ?, ?, ?)`,
		v.ID, v.Code, formatTime(v.ExpiresAt), v.Tries); err != nil {
		return fmt.Errorf("db: save the invite: %w", mapBusy(err))
	}
	return nil
}

func (t *Tx) InviteDelete(id string) error {
	if _, err := t.exec(`DELETE FROM invite WHERE id = ?`, id); err != nil {
		return fmt.Errorf("db: delete the invite: %w", mapBusy(err))
	}
	return nil
}
