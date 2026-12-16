package db

import (
	"database/sql"
	"errors"
	"testing"
	"time"
)

// TestUpsertMasterMindByID pins the id-first write: relevo's mastermind records carry
// their own id, so ingest upserts by that id -- inserting it first, then
// updating the columns a move can change.
func TestUpsertMasterMindByID(t *testing.T) {
	d := openTestDB(t)
	t1 := time.Date(2026, 9, 22, 10, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 9, 22, 11, 0, 0, 0, time.UTC)

	const id = "pl_aaaaaaaaaaaa"
	got, err := d.UpsertMasterMind(MasterMind{
		ID:          id,
		HarnessKind: "claude",
		SessionID:   "sess-1",
		FirstSeen:   t1,
		LastSeen:    t1,
	})
	if err != nil {
		t.Fatalf("UpsertMasterMind (insert): %v", err)
	}
	if got != id {
		t.Fatalf("UpsertMasterMind returned %q, want the record's own id %q", got, id)
	}

	// A locator an older relevo wrote into the column is state already on
	// disk: this write API no longer carries one, and must not clear it.
	if _, err := d.sqlDB.Exec(`UPDATE mastermind SET transcript_locator = '/tmp/t1.jsonl' WHERE id = ?`, id); err != nil {
		t.Fatalf("seed transcript_locator: %v", err)
	}

	// The same id, a moved session: the row keeps its id and takes the new
	// session and last_seen.
	got, err = d.UpsertMasterMind(MasterMind{
		ID:          id,
		HarnessKind: "claude",
		SessionID:   "sess-2",
		LastSeen:    t2,
	})
	if err != nil {
		t.Fatalf("UpsertMasterMind (update): %v", err)
	}
	if got != id {
		t.Fatalf("UpsertMasterMind (update) returned %q, want %q", got, id)
	}

	p, ok, err := d.MasterMindBySession("claude", "sess-2")
	if err != nil {
		t.Fatalf("MasterMindBySession: %v", err)
	}
	if !ok {
		t.Fatal("MasterMindBySession found no row for the moved session")
	}
	if p.ID != id || p.HarnessKind != "claude" {
		t.Errorf("row = %+v, want id %s kind claude", p, id)
	}
	if !p.LastSeen.Equal(t2) {
		t.Errorf("last_seen = %v, want %v", p.LastSeen, t2)
	}
	if !p.FirstSeen.Equal(t1) {
		t.Errorf("first_seen = %v, want %v (unchanged)", p.FirstSeen, t1)
	}

	var locator sql.Null[string]
	if err := d.sqlDB.QueryRow(`SELECT transcript_locator FROM mastermind WHERE id = ?`, id).Scan(&locator); err != nil {
		t.Fatalf("select transcript_locator: %v", err)
	}
	if !locator.Valid || locator.V != "/tmp/t1.jsonl" {
		t.Errorf("transcript_locator = %v, want the stored /tmp/t1.jsonl untouched", locator)
	}

	var count int
	if err := d.sqlDB.QueryRow(`SELECT COUNT(*) FROM mastermind`).Scan(&count); err != nil {
		t.Fatalf("count mastermind: %v", err)
	}
	if count != 1 {
		t.Errorf("mastermind has %d rows, want 1", count)
	}
}

// TestUpsertMasterMindByIDConflictingNaturalKey pins the guard the natural-key
// unique index gives: one (harness_kind, session_id) can never belong to two
// ids.
func TestUpsertMasterMindByIDConflictingNaturalKey(t *testing.T) {
	d := openTestDB(t)
	t1 := time.Date(2026, 9, 22, 10, 0, 0, 0, time.UTC)

	// A row that predates the record ids: UpsertMasterMind mints it.
	existing, err := d.UpsertMasterMind(MasterMind{HarnessKind: "claude", SessionID: "sess-1", FirstSeen: t1, LastSeen: t1})
	if err != nil {
		t.Fatalf("UpsertMasterMind: %v", err)
	}

	_, err = d.UpsertMasterMind(MasterMind{
		ID:          "pl_aaaaaaaaaaaa",
		HarnessKind: "claude",
		SessionID:   "sess-1",
		LastSeen:    t1,
	})
	if !errors.Is(err, ErrInvalid) {
		t.Fatalf("UpsertMasterMind by id onto a taken natural key = %v, want ErrInvalid", err)
	}

	p, ok, err := d.MasterMindBySession("claude", "sess-1")
	if err != nil {
		t.Fatalf("MasterMindBySession: %v", err)
	}
	if !ok || p.ID != existing {
		t.Errorf("row = %+v (ok %v), want the original id %s", p, ok, existing)
	}

	var count int
	if err := d.sqlDB.QueryRow(`SELECT COUNT(*) FROM mastermind`).Scan(&count); err != nil {
		t.Fatalf("count mastermind: %v", err)
	}
	if count != 1 {
		t.Errorf("mastermind has %d rows, want 1", count)
	}
}

func TestMasterMindBySession(t *testing.T) {
	d := openTestDB(t)
	t1 := time.Date(2026, 9, 22, 10, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 9, 22, 11, 0, 0, 0, time.UTC)

	id, err := d.UpsertMasterMind(MasterMind{
		HarnessKind: "claude",
		SessionID:   "sess-1",
		FirstSeen:   t1,
		LastSeen:    t2,
	})
	if err != nil {
		t.Fatalf("UpsertMasterMind: %v", err)
	}

	p, ok, err := d.MasterMindBySession("claude", "sess-1")
	if err != nil {
		t.Fatalf("MasterMindBySession: %v", err)
	}
	if !ok {
		t.Fatal("MasterMindBySession reported no row")
	}
	if p.ID != id || p.HarnessKind != "claude" || p.SessionID != "sess-1" {
		t.Errorf("row = %+v", p)
	}
	if !p.FirstSeen.Equal(t1) || !p.LastSeen.Equal(t2) {
		t.Errorf("times = %v..%v, want %v..%v", p.FirstSeen, p.LastSeen, t1, t2)
	}

	// The kind is part of the key, and a miss is not an error.
	if _, ok, err := d.MasterMindBySession("opencode", "sess-1"); err != nil || ok {
		t.Errorf("MasterMindBySession(other kind) = ok %v, err %v; want no row", ok, err)
	}
	if _, ok, err := d.MasterMindBySession("claude", "nope"); err != nil || ok {
		t.Errorf("MasterMindBySession(unknown) = ok %v, err %v; want no row and no error", ok, err)
	}
}

// TestMasterMindBySessionIsOriginScoped pins the natural-key lookup to the
// handle's origin, like the (origin, harness_kind, session_id) index the upsert
// guards: on a machine database carrying more than one installation, a session
// another installation registered must not answer for this one.
func TestMasterMindBySessionIsOriginScoped(t *testing.T) {
	d := openTestDB(t)
	if _, err := d.sqlDB.Exec(`INSERT INTO mastermind (id, machine, harness_kind, session_id, first_seen, last_seen)
		VALUES ('pl_other', 'other-installation', 'claude', 'sess-1', '2026-09-01T10:00:00.000Z', '2026-09-01T10:00:00.000Z')`); err != nil {
		t.Fatalf("seed other-origin row: %v", err)
	}

	if _, ok, err := d.MasterMindBySession("claude", "sess-1"); err != nil || ok {
		t.Errorf("MasterMindBySession over another origin = ok %v, err %v; want no row", ok, err)
	}

	if _, err := d.UpsertMasterMind(MasterMind{HarnessKind: "claude", SessionID: "sess-1"}); err != nil {
		t.Fatalf("UpsertMasterMind: %v", err)
	}
	if _, ok, err := d.MasterMindBySession("claude", "sess-1"); err != nil || !ok {
		t.Errorf("MasterMindBySession over this origin = ok %v, err %v; want the row", ok, err)
	}
}
