package db

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestEveryConnectionHasItsPragmas pins that the settings hold on each pooled
// connection and not only the first: eight are held at once, so none is a reused
// one, and each answers for itself.
func TestEveryConnectionHasItsPragmas(t *testing.T) {
	pool, err := OpenRaw(filepath.Join(t.TempDir(), "pragmas.db"))
	if err != nil {
		t.Fatalf("OpenRaw: %v", err)
	}
	t.Cleanup(func() { _ = pool.Close() })

	want := map[string]string{
		"synchronous":        "2",
		"journal_mode":       "wal",
		"foreign_keys":       "1",
		"busy_timeout":       "5000",
		"journal_size_limit": "67108864",
	}
	ctx := context.Background()
	conns := make([]*sql.Conn, 8)
	for i := range conns {
		if conns[i], err = pool.Conn(ctx); err != nil {
			t.Fatalf("connection %d: %v", i, err)
		}
		defer func() { _ = conns[i].Close() }()
	}
	if open := pool.Stats().OpenConnections; open != len(conns) {
		t.Fatalf("the pool holds %d connections, want %d of them at once", open, len(conns))
	}
	for i, conn := range conns {
		for pragma, value := range want {
			var got string
			if err := conn.QueryRowContext(ctx, "PRAGMA "+pragma).Scan(&got); err != nil {
				t.Fatalf("connection %d: PRAGMA %s: %v", i, pragma, err)
			}
			if got != value {
				t.Errorf("connection %d: %s = %s, want %s", i, pragma, got, value)
			}
		}
	}
}

// databaseHashes is the content of the database and its two siblings, with an
// absent file left out.
func databaseHashes(t *testing.T, path string) map[string][sha256.Size]byte {
	t.Helper()
	hashes := make(map[string][sha256.Size]byte)
	for _, suffix := range []string{"", "-wal", "-shm"} {
		body, err := os.ReadFile(path + suffix)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			t.Fatalf("read %s: %v", path+suffix, err)
		}
		hashes[suffix] = sha256.Sum256(body)
	}
	return hashes
}

// TestReadOnlyOpenNeverWrites pins that a read-only handle leaves the database,
// its write-ahead log and the log's index exactly as they were, over its whole
// life: the open, a read of rows that are only in the log, a refused write, and
// the close, which must not fold the log in.
//
// The engine has every reader note in the -shm how far into the log it reads, so
// that a checkpoint does not take those frames away from under it. The writer
// reads first here: its note is then already in place, and any other change to
// the three files is the read-only handle's own.
//
// Only a file that is in use has all three. Beside one whose last handle has
// closed, a read-only open creates an empty -wal and a -shm, which stay after it
// closes, and the database itself is still unchanged.
func TestReadOnlyOpenNeverWrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "relevo.db")
	d := directOpen(t, path, Options{})
	if err := d.KVPut("probe", []byte(`"only in the log"`)); err != nil {
		t.Fatalf("KVPut: %v", err)
	}
	if _, _, err := d.KVGet("probe"); err != nil {
		t.Fatalf("KVGet through the writer: %v", err)
	}
	before := databaseHashes(t, path)
	if len(before) != 3 {
		t.Fatalf("%d files beside the live handle, want the database, its -wal and its -shm", len(before))
	}

	ro, err := OpenReadOnly(path)
	if err != nil {
		t.Fatalf("OpenReadOnly: %v", err)
	}
	if got, ok, err := ro.KVGet("probe"); err != nil || !ok || string(got) != `"only in the log"` {
		t.Errorf("KVGet through the read-only handle = %q, %t, %v; want the row the log holds", got, ok, err)
	}
	if _, err := ro.sqlDB.Exec(`CREATE TABLE refused (n INTEGER)`); err == nil {
		t.Error("a write through the read-only handle succeeded")
	}
	if err := ro.Close(); err != nil {
		t.Fatalf("close the read-only handle: %v", err)
	}

	after := databaseHashes(t, path)
	for suffix, hash := range before {
		if after[suffix] != hash {
			t.Errorf("relevo.db%s changed under a read-only handle", suffix)
		}
	}
}

// TestTheDriverNamesBusyAndConstraintErrors pins the codes a retry and a refusal
// are decided on against real driver errors, which carry the extended code.
func TestTheDriverNamesBusyAndConstraintErrors(t *testing.T) {
	path := filepath.Join(t.TempDir(), "codes.db")
	d := directOpen(t, path, Options{BusyTimeout: 30 * time.Millisecond})
	ctx := context.Background()

	// Version 1 is already present, so this violates the primary key.
	_, err := d.sqlDB.ExecContext(ctx, `INSERT INTO schema_version (version, applied_at) VALUES (1, '2026-01-01T00:00:00.000Z')`)
	if code, _, ok := errCode(err); !ok || code&0xff != sqliteConstraint {
		t.Errorf("errCode(%v) = %d, %t; want a constraint code", err, code, ok)
	}

	holder, err := d.sqlDB.Conn(ctx)
	if err != nil {
		t.Fatalf("holder: %v", err)
	}
	t.Cleanup(func() {
		_, _ = holder.ExecContext(ctx, "ROLLBACK")
		_ = holder.Close()
	})
	if _, err := holder.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		t.Fatalf("BEGIN IMMEDIATE on the holder: %v", err)
	}
	_, err = d.sqlDB.ExecContext(ctx, "BEGIN IMMEDIATE")
	if code, _, ok := errCode(err); !ok || code&0xff != sqliteBusy {
		t.Errorf("errCode(%v) = %d, %t; want a busy code", err, code, ok)
	}
	if !errors.Is(mapBusy(err), ErrBusy) || !IsTransient(err) {
		t.Errorf("a real busy error %v is not ErrBusy or not transient", err)
	}
}
