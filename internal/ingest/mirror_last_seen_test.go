package ingest

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/db/dbtest"
)

// TestIngestMirrorLeavesLastSeenAlone pins that a mirror run carries no new
// sighting: re-ingesting an unchanged binding keeps the mastermind row's stamp
// byte-identical and writes no mastermind row, while a moved session
// still records its single insert.
func TestIngestMirrorLeavesLastSeenAlone(t *testing.T) {
	dir := copyFixture(t)
	path := filepath.Join(t.TempDir(), "stores")
	d, err := db.Open(path, db.Options{})
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	sqlDB, err := db.OpenRaw(db.SharedPath(path))
	if err != nil {
		t.Fatalf("db.OpenRaw: %v", err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })

	old := time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC)
	if _, err := d.UpsertMasterMind(db.MasterMind{HarnessKind: "claude", SessionID: "S1", FirstSeen: old, LastSeen: old}); err != nil {
		t.Fatalf("UpsertMasterMind: %v", err)
	}
	before := rawLastSeen(t, sqlDB)
	writes := dbtest.CountWrites(t, path)

	for i := 0; i < 2; i++ {
		if _, err := Ingest(context.Background(), DirSource(dir), d, Deps{}); err != nil {
			t.Fatalf("Ingest %d: %v", i+1, err)
		}
	}

	if after := rawLastSeen(t, sqlDB); after != before {
		t.Errorf("last_seen = %q, want the seeded %q untouched", after, before)
	}
	if ops := writes.Rows(t, "mastermind"); len(ops) != 0 {
		t.Errorf("unchanged mirror runs wrote mastermind rows %q, want none", ops)
	}

	// A moved session is still a first sighting: exactly one insert.
	raw, err := os.ReadFile(filepath.Join(dir, "bind.json"))
	if err != nil {
		t.Fatalf("read bind.json: %v", err)
	}
	const from = `"session_id": "S1"`
	if !strings.Contains(string(raw), from) {
		t.Fatalf("bind.json no longer names session S1; cannot move it")
	}
	moved := strings.Replace(string(raw), from, `"session_id": "S2"`, 1)
	if err := os.WriteFile(filepath.Join(dir, "bind.json"), []byte(moved), 0o644); err != nil {
		t.Fatalf("write bind.json: %v", err)
	}
	if _, err := Ingest(context.Background(), DirSource(dir), d, Deps{}); err != nil {
		t.Fatalf("Ingest moved session: %v", err)
	}
	if ops := writes.Rows(t, "mastermind"); len(ops) != 1 || ops[0] != "INSERT mastermind" {
		t.Errorf("moved session wrote mastermind rows %q, want exactly one insert", ops)
	}
}

// rawLastSeen reads the mirrored session's stamp as stored, so the test pins
// the bytes rather than a parsed instant.
func rawLastSeen(t *testing.T, sqlDB *sql.DB) string {
	t.Helper()
	var lastSeen string
	if err := sqlDB.QueryRow(`SELECT last_seen FROM mastermind WHERE harness_kind = 'claude' AND session_id = 'S1'`).Scan(&lastSeen); err != nil {
		t.Fatalf("select last_seen: %v", err)
	}
	return lastSeen
}
