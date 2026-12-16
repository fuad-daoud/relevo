package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// SessionBySession returns the row of one harness session of this machine, whose id a
// session that registers again takes back. A session another machine registered is not
// this one's.
func (d *DB) SessionBySession(kind, session string) (Session, bool, error) {
	var s Session
	err := d.sqlDB.QueryRowContext(context.Background(),
		`SELECT id, harness_kind, session_id, transcript_locator, first_seen, last_seen
			FROM session WHERE `+machineScope+` AND harness_kind = ? AND session_id = ?`, d.machine, kind, session).
		Scan(&s.ID, &s.HarnessKind, &s.SessionID, orEmpty{&s.TranscriptLocator}, textTime{&s.FirstSeen}, textTime{&s.LastSeen})
	if errors.Is(err, sql.ErrNoRows) {
		return Session{}, false, nil
	}
	if err != nil {
		return Session{}, false, fmt.Errorf("db: session %s/%s: %w", kind, session, mapBusy(err))
	}
	return s, true, nil
}

func (s Session) valid() error {
	if s.ID == "" || s.HarnessKind == "" || s.SessionID == "" {
		return fmt.Errorf("db: session: an id, a harness kind and a session id are required: %w", ErrInvalid)
	}
	return nil
}

const insertSession = `INSERT INTO session (id, machine, harness_kind, session_id, transcript_locator, first_seen, last_seen)
	VALUES (?, ?, ?, ?, ?, ?, ?)`

func (t *Tx) sessionArgs(s Session) []any {
	if s.LastSeen.IsZero() {
		s.LastSeen = time.Now()
	}
	if s.FirstSeen.IsZero() {
		s.FirstSeen = s.LastSeen
	}
	return []any{s.ID, t.machine, s.HarnessKind, s.SessionID, nullIfEmpty(s.TranscriptLocator),
		formatTime(s.FirstSeen), formatTime(s.LastSeen)}
}

// SessionSeen records that a session registered or was used. A session that has a row
// keeps that row's id, because bindings name it. A MasterMind that moved on to another
// session takes its row along, so that its bindings are found by the session it is in.
func (t *Tx) SessionSeen(s Session) error {
	if err := s.valid(); err != nil {
		return err
	}
	if _, err := t.exec(insertSession+`
		ON CONFLICT (machine, harness_kind, session_id) DO UPDATE SET
			last_seen = MAX(last_seen, excluded.last_seen),
			transcript_locator = COALESCE(excluded.transcript_locator, transcript_locator)
		ON CONFLICT (id) DO UPDATE SET
			harness_kind = excluded.harness_kind, session_id = excluded.session_id,
			last_seen = MAX(last_seen, excluded.last_seen), transcript_locator = excluded.transcript_locator
			WHERE machine = excluded.machine`, t.sessionArgs(s)...); err != nil {
		return fmt.Errorf("db: session %s: %w", s.ID, mapBusy(err))
	}
	return nil
}

// sessionKnown gives a binding's session a row if it has none. One that is there is
// left alone: the registry says when a session was last seen, not a binding.
func (t *Tx) sessionKnown(s Session) error {
	if s.ID == "" {
		s.ID = NewID()
	}
	if err := s.valid(); err != nil {
		return err
	}
	if _, err := t.exec(insertSession+` ON CONFLICT DO NOTHING`, t.sessionArgs(s)...); err != nil {
		return fmt.Errorf("db: session %s: %w", s.ID, mapBusy(err))
	}
	return nil
}
