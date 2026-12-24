package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/keys"
)

// thisMachine is the id a store is opened with. Without one it writes no list of changes,
// and nothing would check that each edit is in it.
const thisMachine = "01MACHINE"

func openStore(t *testing.T) *Store {
	t.Helper()
	d, err := db.Open(filepath.Join(t.TempDir(), "stores"), db.Options{Machine: thisMachine})
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return Open(d)
}

// openBoundStore is one store with a file applier bound, which is the shape every
// machine has.
func openBoundStore(t *testing.T) *Store {
	t.Helper()
	s, _ := boundStore(t)
	return s
}

// openStoreWith opens a store over a database whose busy waits are the given
// options, for a test that must not wait out the defaults.
func openStoreWith(t *testing.T, o db.Options) *Store {
	t.Helper()
	o.Machine = thisMachine
	d, err := db.Open(filepath.Join(t.TempDir(), "stores"), o)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return Open(d)
}

func writeFile(t *testing.T, path, body string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// seedConfigDir writes one of every file an import consumes, plus a client.pub
// and a directory of the owner's own hook scripts, which no import consumes.
func seedConfigDir(t *testing.T, dir string) {
	t.Helper()

	writeFile(t, filepath.Join(dir, "candidates.json"),
		`[{"harness":"claude","provider":"anthropic","model":"sonnet","roles":["builder"]}]`, 0o644)
	writeFile(t, filepath.Join(dir, "policy.json"),
		`{"order":{"builder":["claude/anthropic/sonnet"]}}`, 0o644)
	writeFile(t, filepath.Join(dir, "roles.json"), `{}`, 0o644)
	writeFile(t, filepath.Join(dir, "prices.json"),
		`{"as_of":"2026-01-01","source":"file","models":{}}`, 0o644)
	writeFile(t, filepath.Join(dir, "servers.json"),
		`{"zen":{"url":"https://zen:7777","fingerprint":"sha256:abcd"}}`, 0o644)

	kp, err := keys.Generate()
	if err != nil {
		t.Fatalf("keys.Generate: %v", err)
	}
	pem, err := keys.MarshalPrivate(kp)
	if err != nil {
		t.Fatalf("keys.MarshalPrivate: %v", err)
	}
	writeFile(t, filepath.Join(dir, "client.key"), string(pem), 0o600)
	writeFile(t, filepath.Join(dir, "client.pub"), "ed25519 fake\n", 0o644)

	writeFile(t, filepath.Join(dir, "hooks", "state_changed.d", "10-first"), "#!/bin/sh\n", 0o755)
	writeFile(t, filepath.Join(dir, "hooks", "state_changed.d", "05-zero"), "#!/bin/sh\n", 0o755)
	writeFile(t, filepath.Join(dir, "hooks", "state_changed.d", "20-data"), "not executable\n", 0o644)
	writeFile(t, filepath.Join(dir, "hooks", "round_started.d", "only"), "#!/bin/sh\n", 0o755)
}

func contains(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

func rm(s string) json.RawMessage { return json.RawMessage(s) }

// seedSections stores each section's raw body in Sections order, so a migration
// test starts from a config with revisions behind it.
func seedSections(t *testing.T, s *Store, sections map[Section]string) {
	t.Helper()
	for _, sec := range Sections {
		body, ok := sections[sec]
		if !ok {
			continue
		}
		if _, err := s.As("test", "seed "+string(sec)).Put(sec, []byte(body)); err != nil {
			t.Fatalf("Put(%s): %v", sec, err)
		}
	}
}

// putRaw writes a section body as rows, past the checks, the stamps and the
// history of a write through the store. A body no write could take apart becomes
// rows no write would leave: one per element of a list, or one holding it all.
func putRaw(tx *db.Tx, sec Section, body []byte) error {
	raw := (&Store{now: atTime(revAt)}).As("import", "")
	if !known(sec) {
		return putRows(tx, db.Setting{Key: string(sec), Value: body})
	}
	items, err := splits(sec, body)
	if err == nil {
		return raw.storeItems(tx, sec, items, true)
	}
	var list []json.RawMessage
	if !namedArraySection(sec) || json.Unmarshal(body, &list) != nil {
		list = []json.RawMessage{body}
	}
	rows := make([]db.Setting, 0, len(list))
	for i, value := range list {
		rows = append(rows, db.Setting{Key: itemKey(sec, "row-"+strconv.Itoa(i)), Value: value, Position: int64(i + 1)})
	}
	return putRows(tx, rows...)
}

func putRows(tx *db.Tx, rows ...db.Setting) error {
	for _, row := range rows {
		row.UpdatedAt = revAt
		if err := tx.SettingPut(row); err != nil {
			return err
		}
	}
	return tx.ConfigVersionBump()
}

// settingRows is every stored row by its key, the removed ones too.
func settingRows(t *testing.T, s *Store) map[string]db.Setting {
	t.Helper()
	rows, err := s.db.Settings(true)
	if err != nil {
		t.Fatalf("Settings: %v", err)
	}
	out := map[string]db.Setting{}
	for _, row := range rows {
		out[row.Key] = row
	}
	return out
}

// writeStamp is the stamp of one setting's last edit as text; ok is false when
// nobody edited it.
func writeStamp(t *testing.T, s *Store, key string) (stamp string, ok bool) {
	t.Helper()
	if row := settingRows(t, s)[key]; row.Stamp != 0 {
		return row.Stamp.String(), true
	}
	return "", false
}

// seedNamelessCandidates stores body without a Store write, as rows of candidates
// that say no name.
func seedNamelessCandidates(t *testing.T, s *Store, body string) {
	t.Helper()
	if err := s.db.Tx(func(t *db.Tx) error { return putRaw(t, Candidates, []byte(body)) }); err != nil {
		t.Fatalf("seed the rows: %v", err)
	}
}

var revAt = time.Date(2026, 9, 24, 12, 0, 0, 0, time.UTC)

func atTime(t time.Time) func() time.Time { return func() time.Time { return t } }

func revChanges(t *testing.T, r db.RevisionRow) []Change {
	t.Helper()
	var cs []Change
	if err := json.Unmarshal(r.Changes, &cs); err != nil {
		t.Fatalf("revision changes %q: %v", r.Changes, err)
	}
	return cs
}
