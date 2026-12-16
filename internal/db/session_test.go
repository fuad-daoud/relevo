package db

import (
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

var (
	seenFirst  = time.Date(2026, 9, 22, 10, 0, 0, 0, time.UTC)
	seenSecond = time.Date(2026, 9, 22, 11, 0, 0, 0, time.UTC)
)

func sessionOf(id, session string, at time.Time) Session {
	return Session{ID: id, HarnessKind: "claude", SessionID: session, FirstSeen: at, LastSeen: at}
}

func seeSessions(t *testing.T, d *DB, sessions ...Session) {
	t.Helper()
	for _, s := range sessions {
		inTx(t, d, func(tx *Tx) error { return tx.SessionSeen(s) })
	}
}

// bySession reads one session's row, with an empty id for none.
func bySession(t *testing.T, d *DB, kind, session string) Session {
	t.Helper()
	s, ok, err := d.SessionBySession(kind, session)
	if err != nil || ok != (s.ID != "") {
		t.Fatalf("SessionBySession(%s, %s) = %+v, %v, %v", kind, session, s, ok, err)
	}
	return s
}

// TestASessionThatRegistersAgainKeepsItsID pins what a lost registry record is brought
// back by: the session's row keeps the id it was first seen with, whatever id it comes
// with later, and the newer of its last times.
func TestASessionThatRegistersAgainKeepsItsID(t *testing.T) {
	d := openTestDB(t)
	first := sessionOf("mm_first", "sess-1", seenFirst)
	first.TranscriptLocator = "/tmp/t1.jsonl"
	seeSessions(t, d, first, sessionOf("mm_second", "sess-1", seenSecond), sessionOf("mm_first", "sess-1", seenFirst))

	want := Session{
		ID: "mm_first", HarnessKind: "claude", SessionID: "sess-1", TranscriptLocator: "/tmp/t1.jsonl",
		FirstSeen: seenFirst, LastSeen: seenSecond,
	}
	if got := bySession(t, d, "claude", "sess-1"); got != want {
		t.Errorf("session = %+v, want %+v", got, want)
	}
	if got := queryStrings(t, d, `SELECT id FROM session`); len(got) != 1 {
		t.Errorf("sessions = %v, want one row", got)
	}
}

// TestASessionThatMovedOnTakesItsRowAlong pins a MasterMind that is in another session
// now: its row, which its bindings name, is found by the new one.
func TestASessionThatMovedOnTakesItsRowAlong(t *testing.T) {
	d := openTestDB(t)
	seeSessions(t, d, sessionOf("mm_first", "sess-1", seenFirst), sessionOf("mm_first", "sess-2", seenSecond))

	got := bySession(t, d, "claude", "sess-2")
	if got.ID != "mm_first" || !got.FirstSeen.Equal(seenFirst) || !got.LastSeen.Equal(seenSecond) {
		t.Errorf("session = %+v, want the first row moved", got)
	}
	if old := bySession(t, d, "claude", "sess-1"); old.ID != "" {
		t.Errorf("the session it left is still %+v", old)
	}
}

// TestASessionThatMovedOntoAKnownOne pins two rows that meet: the one the session has
// answers for it, and neither is lost, because bindings name both.
func TestASessionThatMovedOntoAKnownOne(t *testing.T) {
	d := openTestDB(t)
	seeSessions(t, d, sessionOf("mm_first", "sess-1", seenFirst), sessionOf("mm_second", "sess-2", seenFirst),
		sessionOf("mm_first", "sess-2", seenSecond))

	if got := bySession(t, d, "claude", "sess-2"); got.ID != "mm_second" || !got.LastSeen.Equal(seenSecond) {
		t.Errorf("session = %+v, want mm_second seen again", got)
	}
	if got := bySession(t, d, "claude", "sess-1"); got.ID != "mm_first" {
		t.Errorf("the other session = %+v, want mm_first left alone", got)
	}
}

func TestSessionBySessionMatchesTheWholeKey(t *testing.T) {
	d := openTestDB(t)
	execRaw(t, d, `INSERT INTO session (id, machine, harness_kind, session_id, first_seen, last_seen)
		VALUES ('mm_other', 'other-machine', 'claude', 'sess-1', '2026-09-01T10:00:00.000Z', '2026-09-01T10:00:00.000Z')`)
	if got := bySession(t, d, "claude", "sess-1"); got.ID != "" {
		t.Errorf("another machine's session answers: %+v", got)
	}
	seeSessions(t, d, sessionOf("mm_own", "sess-1", seenFirst))
	if got := bySession(t, d, "claude", "sess-1"); got.ID != "mm_own" {
		t.Errorf("session = %+v, want this machine's own", got)
	}
	for _, k := range [][2]string{{"opencode", "sess-1"}, {"claude", "nope"}} {
		if got := bySession(t, d, k[0], k[1]); got.ID != "" {
			t.Errorf("%v answers %+v, want none", k, got)
		}
	}
}

func TestASessionNeedsItsKey(t *testing.T) {
	d := openTestDB(t)
	for _, s := range []Session{
		{HarnessKind: "claude", SessionID: "s"}, {ID: "mm_x", SessionID: "s"}, {ID: "mm_x", HarnessKind: "claude"},
	} {
		if err := d.Tx(func(tx *Tx) error { return tx.SessionSeen(s) }); !errors.Is(err, ErrInvalid) {
			t.Errorf("SessionSeen(%+v) = %v, want ErrInvalid", s, err)
		}
	}
}

// TestABindingNotesItsSession pins the binding's own half: a session without a row gets
// one, with an id when the binding knows none, one that has a row keeps it untouched, and
// the binding names the row's id.
func TestABindingNotesItsSession(t *testing.T) {
	d, other := openTwoMachines(t, filepath.Join(t.TempDir(), "stores"))
	seeSessions(t, other, sessionOf("mm_theirs", "sess-1", seenFirst))
	seeSessions(t, d, sessionOf("mm_known", "sess-1", seenFirst))

	known := newTestBinding("known", repoSeenAt)
	known.MasterMindID = "mm_lost"
	saveBindingOf(t, d, known, &Session{ID: "mm_lost", HarnessKind: "claude", SessionID: "sess-1", LastSeen: seenSecond})
	fresh := newTestBinding("fresh", repoSeenAt)
	saveBindingOf(t, d, fresh, &Session{HarnessKind: "claude", SessionID: "sess-2"})

	if got := bySession(t, d, "claude", "sess-1"); got.ID != "mm_known" || !got.LastSeen.Equal(seenFirst) {
		t.Errorf("the known session = %+v, want it as it was", got)
	}
	minted := bySession(t, d, "claude", "sess-2")
	if minted.ID == "" || minted.FirstSeen.IsZero() {
		t.Errorf("the new session = %+v, want a row with an id and a time", minted)
	}
	for id, want := range map[string]string{known.ID: "mm_known", fresh.ID: minted.ID} {
		if got, _, err := d.BindingByID(id); err != nil || got.MasterMindID != want {
			t.Errorf("binding %s names %q (%v), want %q", got.Name, got.MasterMindID, err, want)
		}
	}
	var locator sql.Null[string]
	if err := d.sqlDB.QueryRow(`SELECT transcript_locator FROM session WHERE id = ?`, minted.ID).Scan(&locator); err != nil || locator.Valid {
		t.Errorf("transcript_locator = %+v, %v, want NULL", locator, err)
	}
}
