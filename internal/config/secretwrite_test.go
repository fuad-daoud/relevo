package config

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/flock"
	"github.com/fuad-daoud/relevo/internal/keys"
)

// openImpatientStore is a config store whose writes give up at once, and the
// folder its databases are in.
func openImpatientStore(t *testing.T) (*Store, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "stores")
	d, err := db.Open(dir, db.Options{Machine: thisMachine, Busy: 50 * time.Millisecond})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return Open(d).As("test", ""), dir
}

// withoutHistory runs fn while another writer keeps the shared database, which
// stops a secret's write exactly where a crash before the history line would.
func withoutHistory(t *testing.T, dir string, fn func()) {
	t.Helper()
	release, err := flock.Acquire(context.Background(), db.SharedPath(dir)+".lock", time.Second)
	if err != nil {
		t.Fatalf("hold the shared database: %v", err)
	}
	defer release()
	fn()
}

// historyPaths is every path the config history names, oldest first.
func historyPaths(t *testing.T, s *Store) []string {
	t.Helper()
	rows, err := s.Log(0)
	if err != nil {
		t.Fatalf("Log: %v", err)
	}
	var out []string
	for _, row := range slices.Backward(rows) {
		out = append(out, string(row.Changes))
	}
	return out
}

func newClientKey(t *testing.T) []byte {
	t.Helper()
	kp, err := keys.Generate()
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	pem, err := keys.MarshalPrivate(kp)
	if err != nil {
		t.Fatalf("MarshalPrivate: %v", err)
	}
	return pem
}

// TestSecretSurvivesACrashBeforeItsHistoryLine pins the order of the two writes
// that no transaction holds together: stopped between them, a set secret is
// stored, a removed one is gone and an imported one is stored with its file still
// there, and what is missing is the line. Doing it again gives the line.
func TestSecretSurvivesACrashBeforeItsHistoryLine(t *testing.T) {
	s, dir := openImpatientStore(t)
	withoutHistory(t, dir, func() {
		err := s.PutSecret("vendor.key", []byte("one"))
		if !errors.Is(err, db.ErrBusy) || !strings.Contains(err.Error(), "set vendor.key is done") {
			t.Errorf("PutSecret = %v, want the busy history named and the secret said to be stored", err)
		}
	})
	if got, ok, err := s.Secret("vendor.key"); err != nil || !ok || string(got) != "one" {
		t.Fatalf("the secret = %q, %v, %v after the crash, want it stored", got, ok, err)
	}
	if lines := historyPaths(t, s); len(lines) != 0 {
		t.Errorf("history = %v, want no line", lines)
	}
	if err := s.PutSecret("vendor.key", []byte("one")); err != nil {
		t.Fatalf("PutSecret again: %v", err)
	}

	withoutHistory(t, dir, func() {
		if err := s.SecretDelete("vendor.key"); !errors.Is(err, db.ErrBusy) {
			t.Errorf("SecretDelete = %v, want ErrBusy", err)
		}
	})
	if _, ok, err := s.Secret("vendor.key"); err != nil || ok {
		t.Errorf("the removed secret is there: %v, %v", ok, err)
	}

	configDir := t.TempDir()
	keyFile := filepath.Join(configDir, clientKeyFile)
	if err := os.WriteFile(keyFile, newClientKey(t), 0o600); err != nil {
		t.Fatal(err)
	}
	withoutHistory(t, dir, func() {
		if _, err := s.ImportFiles(configDir, time.Now()); !errors.Is(err, db.ErrBusy) {
			t.Errorf("ImportFiles = %v, want ErrBusy", err)
		}
	})
	if _, ok, err := s.Secret(SecretClientKey); err != nil || !ok {
		t.Errorf("the imported key is missing: %v, %v", ok, err)
	}
	if _, err := os.Stat(keyFile); err != nil {
		t.Errorf("the key file is gone before the import finished: %v", err)
	}
	if _, err := s.ImportFiles(configDir, time.Now()); err != nil {
		t.Fatalf("ImportFiles again: %v", err)
	}
	lines := historyPaths(t, s)
	if len(lines) != 2 || !strings.Contains(lines[0], "secret.vendor.key") || !strings.Contains(lines[1], "secret."+SecretClientKey) {
		t.Errorf("history = %v, want one line for each write that finished", lines)
	}
}

// TestHistoryNeverHoldsASecretValue reads the shared database's own bytes after
// every way a secret is written: the history names it, and its value is nowhere
// in the file that leaves this machine.
func TestHistoryNeverHoldsASecretValue(t *testing.T) {
	s, dir := openImpatientStore(t)
	const value = "correct-horse-battery-staple"
	if err := s.PutSecret("vendor.key", []byte(value)); err != nil {
		t.Fatalf("PutSecret: %v", err)
	}
	set, imported := newClientKey(t), newClientKey(t)
	if err := s.PutSecret(SecretClientKey, set); err != nil {
		t.Fatalf("PutSecret(client.key): %v", err)
	}
	configDir := t.TempDir()
	for name, body := range map[string][]byte{clientKeyFile: imported, FileName(Policy): []byte(`{"max_switches":3}`)} {
		if err := os.WriteFile(filepath.Join(configDir, name), body, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.ImportFiles(configDir, time.Now()); err != nil {
		t.Fatalf("ImportFiles: %v", err)
	}
	if err := s.SecretDelete("vendor.key"); err != nil {
		t.Fatalf("SecretDelete: %v", err)
	}

	if lines := historyPaths(t, s); len(lines) != 4 || !strings.Contains(lines[3], "remove") {
		t.Fatalf("history = %v, want a line for each of the four writes", lines)
	}
	if !holdsBytes(t, db.SharedPath(dir), "secret.vendor.key") {
		t.Error("the shared database does not name the secret, so this test looks at the wrong bytes")
	}
	for name, secret := range map[string]string{
		"vendor.key": value, "the set client.key": pemBody(set), "the imported client.key": pemBody(imported),
	} {
		if holdsBytes(t, db.SharedPath(dir), secret) {
			t.Errorf("the shared database holds the value of %s", name)
		}
	}
	if !holdsBytes(t, db.PrivatePath(dir), pemBody(imported)) {
		t.Error("the private database does not hold the imported key")
	}
}

// pemBody is the line of a key file that is the key.
func pemBody(pem []byte) string { return strings.Split(string(pem), "\n")[1] }

// holdsBytes reports whether the database at path, or its log, has text in it.
func holdsBytes(t *testing.T, path, text string) bool {
	t.Helper()
	for _, suffix := range []string{"", "-wal"} {
		body, err := os.ReadFile(path + suffix)
		if err != nil {
			t.Fatalf("read %s: %v", path+suffix, err)
		}
		if bytes.Contains(body, []byte(text)) {
			return true
		}
	}
	return false
}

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
// written: a value that is no key leaves the stored one as it is and no revision.
func TestAMalformedClientKeyIsNotStored(t *testing.T) {
	t.Parallel()

	s := openStore(t)
	own, ok, err := s.db.SecretGet(SecretClientKey)
	if err != nil || !ok {
		t.Fatalf("the store's own key: %v, %v", ok, err)
	}
	if err := s.PutSecret(SecretClientKey, []byte("not a key")); err == nil {
		t.Error("PutSecret stored a client key that does not parse")
	}
	if got, ok, err := s.db.SecretGet(SecretClientKey); err != nil || !ok || !bytes.Equal(got, own) {
		t.Errorf("the key is another one (present %v, %v), want it kept", ok, err)
	}
	if rows, err := s.Log(0); err != nil || len(rows) != 0 {
		t.Errorf("Log = %d revisions, %v, want none", len(rows), err)
	}
}

// TestARefusedSecretIsNotInTheError pins the text a person may paste elsewhere: what
// was refused is named and not shown, on both ways in.
func TestARefusedSecretIsNotInTheError(t *testing.T) {
	t.Parallel()

	const value = "correct-horse-battery-staple"
	s := openStore(t)
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, clientKeyFile), value, 0o600)
	_, importErr := s.ImportFiles(dir, time.Now())
	for name, err := range map[string]error{
		"PutSecret": s.PutSecret(SecretClientKey, []byte(value)), "ImportFiles": importErr,
	} {
		if err == nil || strings.Contains(err.Error(), value) {
			t.Errorf("%s = %v, want a refusal without the value", name, err)
		}
	}
}

// TestThereIsAlwaysAClientKey removes the key: another one takes its place at once, and the
// history says that it was removed.
func TestThereIsAlwaysAClientKey(t *testing.T) {
	t.Parallel()

	s := openStore(t)
	own, _, err := s.db.SecretGet(SecretClientKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SecretDelete(SecretClientKey); err != nil {
		t.Fatalf("SecretDelete: %v", err)
	}
	got, _, err := s.db.SecretGet(SecretClientKey)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := keys.ParsePrivate(got); err != nil || bytes.Equal(got, own) {
		t.Errorf("the key is the same one: %t, or none: %v", bytes.Equal(got, own), err)
	}
	if lines := historyPaths(t, s); len(lines) != 1 || !strings.Contains(lines[0], `"remove"`) {
		t.Errorf("history = %v, want the one line", lines)
	}
}

// TestAPairedMachineTakesNoOtherKey pins the ways into the store: each is refused once this
// machine was paired, and the file of a key is left where it is.
func TestAPairedMachineTakesNoOtherKey(t *testing.T) {
	t.Parallel()

	s := openBoundStore(t)
	other, err := keys.ParsePrivate(newClientKey(t))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.db.Tx(func(tx *db.Tx) error {
		return tx.MachinePair(time.Now(), "01OTHER", "tower", keys.MarshalPublic(other.Public, ""))
	}); err != nil {
		t.Fatal(err)
	}
	own, _, err := s.db.SecretGet(SecretClientKey)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	file := filepath.Join(dir, clientKeyFile)
	writeFile(t, file, string(newClientKey(t)), 0o600)
	_, imports := s.ImportFiles(dir, time.Now())
	for name, err := range map[string]error{"set": s.PutSecret(SecretClientKey, newClientKey(t)), "rm": s.SecretDelete(SecretClientKey), "import": imports} {
		if !errors.Is(err, db.ErrPairedBefore) || !strings.Contains(err.Error(), "relevo machine renew") {
			t.Errorf("%s = %v, want ErrPairedBefore and what to do", name, err)
		}
	}
	if got, _, err := s.db.SecretGet(SecretClientKey); err != nil || !bytes.Equal(got, own) {
		t.Errorf("the key is another one: %v", err)
	}
	if _, err := os.Stat(file); err != nil {
		t.Errorf("the key file is gone: %v", err)
	}
	if lines := historyPaths(t, s); len(lines) != 0 {
		t.Errorf("history = %v, want none", lines)
	}
}
