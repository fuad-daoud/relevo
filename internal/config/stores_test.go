package config

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/db/dbtest"
)

// seedEverySection stores every section the registry names, plus one
// secret, through the store as a caller does.
func seedEverySection(t *testing.T, s *Store) {
	t.Helper()
	bodies := everySectionBody(t)
	for _, sec := range Sections {
		if _, err := s.As("test", "seed "+string(sec)).Put(sec, []byte(bodies[sec])); err != nil {
			t.Fatalf("Put(%s): %v", sec, err)
		}
	}
	if err := s.As("test", "seed other.secret").PutSecret(otherSecret, []byte("test-key")); err != nil {
		t.Fatalf("PutSecret(other.secret): %v", err)
	}
}

// everySectionBody is one valid stored body for every section the registry names.
func everySectionBody(t *testing.T) map[Section]string {
	t.Helper()
	bodies := map[Section]string{
		Candidates: `[{"harness":"claude","provider":"anthropic","model":"sonnet","roles":["builder"]}]`,
		Policy:     `{"order":{"builder":["claude/anthropic/sonnet"]}}`,
		Roles:      `{}`,
		Prices:     `{"as_of":"2026-01-01","source":"file","models":{}}`,
		Servers:    `{"zen":{"url":"https://zen:7777","fingerprint":"sha256:abcd"}}`,
		Agents:     `{"my-exec":{"shape":"writer","native":{"claude":{"agent":"my-exec"}}}}`,
		Actors:     `{"builder-1":{"shape":"writer","agent":"my-exec"}}`,
		Accounts:   `[{"name":"work","harness":"claude","groups":["anthropic"],"config_dir":"/tmp/claude-work"}]`,
		Repos:      `{"aaaaaaaa":{"name":"shared"}}`,
		Workflows:  storedWorkflows,
	}
	for _, sec := range Sections {
		if _, ok := bodies[sec]; !ok {
			t.Fatalf("no body for section %s; every stored section needs one here", sec)
		}
	}
	return bodies
}

// assertFullConfig reads through s and reports every section and secret missing.
func assertFullConfig(t *testing.T, s *Store) {
	t.Helper()
	for _, sec := range Sections {
		body, ok, err := s.Body(sec)
		if err != nil {
			t.Fatalf("Body(%s): %v", sec, err)
		}
		if !ok || len(body) == 0 {
			t.Errorf("section %s is not readable through this handle", sec)
		}
	}
	ts, ok, err := s.Secret(otherSecret)
	if err != nil {
		t.Fatalf("Secret(other.secret): %v", err)
	}
	if !ok || string(ts) != "test-key" {
		t.Errorf("the other.secret secret = %q (present %t), want the seeded value", ts, ok)
	}
}

// TestSectionsAreSharedAndSecretsArePrivate pins which file each half of the
// config is in, read from outside the store: every section and its history in the
// shared database, every secret in the private one and nowhere else.
func TestSectionsAreSharedAndSecretsArePrivate(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "stores")
	d, err := db.Open(dir, db.Options{Machine: thisMachine})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	s := Open(d)
	seedEverySection(t, s)
	assertFullConfig(t, s)

	shared, private := dbtest.RawOpen(t, db.SharedPath(dir)), dbtest.RawOpen(t, db.PrivatePath(dir))
	var sections, secrets int
	if err := shared.QueryRow(`SELECT count(DISTINCT substr(key, 1, instr(key || '/', '/') - 1)) FROM setting`).Scan(&sections); err != nil || sections != len(Sections) {
		t.Errorf("shared.db holds %d sections, %v, want %d", sections, err, len(Sections))
	}
	if err := private.QueryRow(`SELECT count(*) FROM secret WHERE name = ?`, otherSecret).Scan(&secrets); err != nil || secrets != 1 {
		t.Errorf("private.db holds %d rows of the secret, %v, want one", secrets, err)
	}
	for table, file := range map[string]*sql.DB{"secret": shared, "setting": private, "setting_revision": private} {
		if err := file.QueryRow(`SELECT 1 FROM ` + table).Err(); err == nil || !strings.Contains(err.Error(), "no such table") {
			t.Errorf("the other file answers for %s: %v", table, err)
		}
	}
}

// TestTheSecretStoreRoundTrips pins the secret surface a caller with no
// transaction handle holds.
func TestTheSecretStoreRoundTrips(t *testing.T) {
	const secret, value = "serve.tls.cert", "a certificate"
	dbStore := db.SecretStore{DB: openStore(t).db}
	if err := dbStore.SecretPut(secret, []byte(value), time.Now().UTC()); err != nil {
		t.Fatalf("SecretPut: %v", err)
	}
	got, ok, err := dbStore.SecretGet(secret)
	if err != nil || !ok || string(got) != value {
		t.Errorf("read back through the store = %q (present %t, err %v), want %q", got, ok, err, value)
	}
	if names, err := dbStore.SecretNames(); err != nil {
		t.Fatalf("SecretNames: %v", err)
	} else if !contains(names, secret) {
		t.Errorf("SecretNames = %v, want it to name %s", names, secret)
	}
	if err := dbStore.SecretDelete(secret); err != nil {
		t.Fatalf("SecretDelete: %v", err)
	}
	if _, ok, err := dbStore.SecretGet(secret); err != nil {
		t.Fatalf("SecretGet after delete: %v", err)
	} else if ok {
		t.Error("a deleted secret is still readable through the store")
	}
}
