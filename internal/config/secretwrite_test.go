package config

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/fuad-daoud/relevo/internal/keys"
)

// TestNoRevisionEverCarriesASecretValue pins every way a secret is written: a
// person's set, a removal, the re-marshal of an old client key and a key file an
// import takes in. Each records the name of the secret and nothing of its value.
func TestNoRevisionEverCarriesASecretValue(t *testing.T) {
	t.Parallel()

	const canary = "CANARY-3f9a-plaintext-that-must-never-be-recorded"
	s := openStore(t)
	kp, err := keys.Generate()
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	key := mustMarshal(t, kp)

	if err := s.PutSecret(otherSecret, []byte(canary)); err != nil {
		t.Fatalf("PutSecret: %v", err)
	}
	if err := s.SecretDelete(otherSecret); err != nil {
		t.Fatalf("SecretDelete: %v", err)
	}
	seedRawSecret(t, s, SecretClientKey, legacyPEM(t, kp))
	if wrote, err := s.NormalizeClientKey(); err != nil || !wrote {
		t.Fatalf("NormalizeClientKey = %v, %v; want a write", wrote, err)
	}
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "client.key"), string(key), 0o600)
	if _, err := s.ImportFiles(dir, revAt); err != nil {
		t.Fatalf("ImportFiles: %v", err)
	}

	rows, err := s.Log(0)
	if err != nil {
		t.Fatalf("Log: %v", err)
	}
	secretLine := strings.Split(strings.TrimSpace(string(key)), "\n")[1]
	var named []string
	for _, row := range rows {
		for _, c := range revChanges(t, row) {
			named = append(named, c.Path+" "+c.Op)
		}
		text := string(row.Changes) + row.Message + row.Source + string(row.Snapshot)
		if strings.Contains(text, canary) || strings.Contains(text, secretLine) {
			t.Errorf("revision %d carries a secret value:\n%s", row.Rev, text)
		}
	}
	want := "secret.client.key set|secret.client.key set|secret.other.secret remove|secret.other.secret set"
	if got := strings.Join(named, "|"); got != want {
		t.Errorf("recorded %s, want one line per write, newest first: %s", got, want)
	}
}

// TestRemovingAnAbsentSecretRecordsNothing pins that a removal with nothing to
// remove leaves no revision claiming one.
func TestRemovingAnAbsentSecretRecordsNothing(t *testing.T) {
	t.Parallel()

	s := openStore(t)
	if err := s.SecretDelete(otherSecret); err != nil {
		t.Fatalf("SecretDelete: %v", err)
	}
	if got := revisionCount(t, s); got != 0 {
		t.Errorf("revisions = %d after removing nothing, want none", got)
	}
}

// TestAMalformedClientKeyIsNotStored pins that a client key is parsed before it is
// written: a value that is no key leaves the stored one and no revision.
func TestAMalformedClientKeyIsNotStored(t *testing.T) {
	t.Parallel()

	s := openStore(t)
	if err := s.PutSecret(SecretClientKey, []byte("not a key")); err == nil {
		t.Error("PutSecret stored a client key that does not parse")
	}
	if _, ok, err := s.db.SecretGet(SecretClientKey); err != nil || ok {
		t.Errorf("the key is present %v (%v), want nothing stored", ok, err)
	}
	if rows, err := s.Log(0); err != nil || len(rows) != 0 {
		t.Errorf("Log = %d revisions, %v, want none", len(rows), err)
	}
}
