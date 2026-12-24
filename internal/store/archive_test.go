package store

import (
	"errors"
	"os"
	"testing"
	"time"
)

// TestArchiveSealsAndFreesTheName pins the archive: round files sealed into
// round_file, the directory gone, and the name free to bind again.
func TestArchiveSealsAndFreesTheName(t *testing.T) {
	s := newStore(t)
	if err := s.Save(newBinding("webshop", "/repo")); err != nil {
		t.Fatalf("Save: %v", err)
	}
	entry := LogEntry{TS: time.Unix(1, 0).UTC(), Round: 1, Direction: DirToBuilder, Kind: KindPrompt, Confirmed: true}
	if err := s.AppendLog("webshop", entry); err != nil {
		t.Fatalf("AppendLog: %v", err)
	}
	if err := os.WriteFile(s.PromptPath("webshop", 1), []byte("round 1 plan\n"), 0o644); err != nil {
		t.Fatalf("write plan: %v", err)
	}

	dest, err := s.Archive("webshop")
	if err != nil {
		t.Fatalf("Archive: %v", err)
	}
	if dest != "" {
		t.Errorf("Archive path = %q, want \"\" (nothing is tarred)", dest)
	}
	if _, err := s.Load("webshop"); !errors.Is(err, ErrNotFound) {
		t.Errorf("archived binding must be gone from the live set, got %v", err)
	}
	if _, err := os.Stat(s.Dir("webshop")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the binding directory must be gone after an archive, got %v", err)
	}

	a, ok, err := s.Removed("webshop")
	if err != nil || !ok {
		t.Fatalf("Removed = %v, %v, want the archived binding", ok, err)
	}
	if a.Binding.Name != "webshop" || !a.Binding.Archived || a.RecordID == "" {
		t.Errorf("ArchivedBinding = %+v, want webshop with a record id", a)
	}
	if a.ArchivedAt.IsZero() {
		t.Error("ArchivedAt is zero, want the archive stamp")
	}

	events, err := s.ArchivedLog(a.RecordID)
	if err != nil {
		t.Fatalf("ArchivedLog: %v", err)
	}
	if len(events) != 1 || events[0].Kind != KindPrompt || events[0].Seq != 1 {
		t.Errorf("ArchivedLog = %+v, want the one plan entry", events)
	}

	// The round file survives as a sealed row, readable on the old path.
	body, err := s.ReadFile(s.PromptPath("webshop", 1))
	if err != nil || string(body) != "round 1 plan\n" {
		t.Errorf("ReadFile(plan) = %q, %v; want the sealed plan", body, err)
	}

	if err := s.Save(newBinding("webshop", "/repo")); err != nil {
		t.Errorf("archiving must free the name and the working tree: %v", err)
	}
}

// TestReadFileResolvesTheMostRecentlyArchivedRecord pins the archived half of
// sealedLookup: the binding that left the live list last answers for the name.
func TestReadFileResolvesTheMostRecentlyArchivedRecord(t *testing.T) {
	s := newStore(t)
	for _, round := range []string{"first", "second"} {
		if err := s.Save(newBinding("webshop", "/repo")); err != nil {
			t.Fatalf("Save: %v", err)
		}
		if err := os.WriteFile(s.PromptPath("webshop", 1), []byte(round+"\n"), 0o644); err != nil {
			t.Fatalf("write plan: %v", err)
		}
		if _, err := s.Archive("webshop"); err != nil {
			t.Fatalf("Archive: %v", err)
		}
	}

	body, err := s.ReadFile(s.PromptPath("webshop", 1))
	if err != nil || string(body) != "second\n" {
		t.Errorf("ReadFile = %q, %v; want the newest archived record's plan", body, err)
	}

	a, ok, err := s.Removed("webshop")
	if err != nil || !ok {
		t.Fatalf("Removed = %v, %v", ok, err)
	}
	if plan, ok, err := s.ArchivedFile(a.RecordID, "001-prompt.md"); err != nil || !ok || string(plan) != "second\n" {
		t.Errorf("the newest removed binding's plan = %q, %v, %v, want the second's", plan, ok, err)
	}
}

// TestHasArchivedNamesAnArchivedBinding pins the archived-name read a chain
// create asks before writing: true after the archive, false for a live and
// for an unknown name.
func TestHasArchivedNamesAnArchivedBinding(t *testing.T) {
	s := newStore(t)
	if err := s.Save(newBinding("shop", "/repo")); err != nil {
		t.Fatalf("Save shop: %v", err)
	}
	if err := s.Save(newBinding("live", "/other")); err != nil {
		t.Fatalf("Save live: %v", err)
	}
	if _, err := s.Archive("shop"); err != nil {
		t.Fatalf("Archive shop: %v", err)
	}
	for _, tc := range []struct {
		name string
		want bool
	}{
		{"shop", true},
		{"live", false},
		{"unknown", false},
	} {
		got, err := s.HasArchived(tc.name)
		if err != nil {
			t.Fatalf("HasArchived(%s): %v", tc.name, err)
		}
		if got != tc.want {
			t.Errorf("HasArchived(%s) = %t, want %t", tc.name, got, tc.want)
		}
	}
}

// TestArchivedLogDecodesEntries pins ArchivedLog against a stored record:
// the entry says what it is, and Seq, Confirmed, DeliveredAt and Route come
// from its columns.
func TestArchivedLogDecodesEntries(t *testing.T) {
	s := newStore(t)
	b := newBinding("webshop", "/repo")
	delivered := time.Date(2026, 9, 10, 10, 2, 0, 0, time.UTC)
	e1 := LogEntry{TS: time.Date(2026, 9, 10, 10, 0, 0, 0, time.UTC), Round: 1, Direction: DirToBuilder, Kind: KindPrompt, Confirmed: true}
	e2 := LogEntry{
		TS: time.Date(2026, 9, 10, 10, 1, 0, 0, time.UTC), Round: 1, Direction: DirToMasterMind,
		Kind: KindReport, Confirmed: true, DeliveredAt: &delivered, Route: "channel",
	}
	if err := s.WithLock(func(tx *Tx) error { return tx.SaveWithLog(b, e1, e2) }); err != nil {
		t.Fatalf("SaveWithLog: %v", err)
	}
	if _, err := s.Archive("webshop"); err != nil {
		t.Fatalf("Archive: %v", err)
	}

	archived, ok, err := s.Removed("webshop")
	if err != nil || !ok {
		t.Fatalf("Removed = %v, %v", ok, err)
	}
	entries, err := s.ArchivedLog(archived.RecordID)
	if err != nil {
		t.Fatalf("ArchivedLog: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("len(entries) = %d, want 2", len(entries))
	}
	if entries[0].Seq != 1 || entries[1].Seq != 2 {
		t.Errorf("seqs = %d, %d; want 1, 2", entries[0].Seq, entries[1].Seq)
	}
	if !entries[1].Confirmed || entries[1].Route != "channel" || entries[1].DeliveredAt == nil {
		t.Errorf("entries[1] = %+v, want the promoted confirm columns", entries[1])
	}

	// An entry of a binding that is gone reads as one of a live one does.
	if _, err := s.ArchivedLog("missing"); err != nil {
		t.Errorf("ArchivedLog of no binding: %v, want an empty log", err)
	}
}
