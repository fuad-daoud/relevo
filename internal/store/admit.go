package store

import (
	"fmt"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
)

// This file holds the delivery-state half of the round log: the admit marker a
// push route writes, and the scans that read it. They live beside log.go rather
// than in it only to keep both files under the size ceiling; the API the rest
// of relevo calls is declared in log.go next to its confirm and pending
// siblings.

// claimableForMasterMind is pendingForMasterMind's claimable sibling: the same
// oldest-first scan, but it also skips an entry a push route already admitted.
// An admitted entry is in that route's own queue, so a reader that claimed it
// would present a payload the user is about to read twice, and would confirm an
// entry the session has not taken.
func (s *Store) claimableForMasterMind(name string) (LogEntry, int, bool, error) {
	entries, err := s.readLog(name)
	if err != nil {
		return LogEntry{}, 0, false, err
	}

	for i, e := range entries {
		if e.Direction == DirToMasterMind && !e.Confirmed && e.AdmittedAt == nil {
			return e, i, true, nil
		}
	}

	return LogEntry{}, 0, false, nil
}

// claimableForMasterMindThrough is claimableForMasterMind's through-round
// sibling.
func (s *Store) claimableForMasterMindThrough(name string, round int) ([]PendingEntry, error) {
	entries, err := s.readLog(name)
	if err != nil {
		return nil, err
	}

	var pending []PendingEntry
	for i, e := range entries {
		if e.Direction == DirToMasterMind && !e.Confirmed && e.AdmittedAt == nil && (round <= 0 || e.Round <= round) {
			pending = append(pending, PendingEntry{Entry: e, Idx: i})
		}
	}

	return pending, nil
}

// entryAt returns the idx'th event in Seq order.
//
// It takes an index rather than re-deriving "the entry we must have meant", so a
// caller that holds the lock across pendingForMasterMind and this call changes exactly
// the entry it read. doing names the change in an error.
func (s *Store) entryAt(doing, name string, idx int) (*db.DB, db.Event, error) {
	// This write does not pass through read, and the name still becomes a path
	// in the sibling helpers, so it takes the same first-line refusal.
	if err := s.ownName(name); err != nil {
		return nil, db.Event{}, err
	}
	d, err := s.dbForWrite()
	if err != nil {
		return nil, db.Event{}, err
	}
	id, err := s.liveID(d, name)
	if err != nil {
		return nil, db.Event{}, err
	}
	var events []db.Event
	if id != "" {
		if events, err = d.EventsAfter(id, 0); err != nil {
			return nil, db.Event{}, fmt.Errorf("read log for %q: %w", name, err)
		}
	}
	if idx < 0 || idx >= len(events) {
		return nil, db.Event{}, fmt.Errorf("%s entry %d for %q: log has %d entries", doing, idx, name, len(events))
	}
	return d, events[idx], nil
}

// confirmIndex marks the idx'th event in Seq order as delivered by route. A confirmed
// one stays as it was confirmed first.
func (s *Store) confirmIndex(name string, idx int, route string) error {
	d, ev, err := s.entryAt("confirm", name, idx)
	if err != nil || ev.Confirmed {
		return err
	}
	return d.Tx(func(tx *db.Tx) error { return tx.EventConfirm(ev.BindingID, ev.Seq, time.Now().UTC(), route) })
}

// admitIndex marks the idx'th event in Seq order as admitted by a push route.
// It is idempotent, so the route that retries a tick cannot move the stamp, and
// whoever confirmed an entry has read it already.
func (s *Store) admitIndex(name string, idx int) error {
	d, ev, err := s.entryAt("admit", name, idx)
	if err != nil || ev.Confirmed || ev.AdmittedAt != nil {
		return err
	}
	now := time.Now().UTC()
	return d.Tx(func(tx *db.Tx) error { return tx.EventAdmit(ev.BindingID, ev.Seq, &now) })
}

// clearAdmitIndex takes the admit stamp off the idx'th event in Seq order. It is
// idempotent too, and leaves a confirmed entry alone.
//
// Clearing is how a bounded admit ends: the entry stops being invisible to every
// reader, which is what lets the push path offer it again and lets the
// background wait claim it.
func (s *Store) clearAdmitIndex(name string, idx int) error {
	d, ev, err := s.entryAt("clear admit on", name, idx)
	if err != nil || ev.Confirmed || ev.AdmittedAt == nil {
		return err
	}
	return d.Tx(func(tx *db.Tx) error { return tx.EventAdmit(ev.BindingID, ev.Seq, nil) })
}
