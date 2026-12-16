package config

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/sync"
)

// A machine that has run the split keeps its config and secrets in the local
// file. Every reader has to find them there, or a config that is on disk reads
// back empty.

// openSplit opens a split pair in a fresh directory.
func openSplit(t *testing.T) *db.DB {
	t.Helper()
	shared, err := db.OpenSplit(filepath.Join(t.TempDir(), "relevo.db"), db.Options{Origin: "01ORIGIN"})
	if err != nil {
		t.Fatalf("OpenSplit: %v", err)
	}
	t.Cleanup(func() { _ = shared.Close() })
	return shared
}

// seedEverySection stores every section the registry names, plus one shared
// secret, so a reader that finds nothing is looking in the wrong file.
//
// It writes through the store, so it pins the direction a caller writes.
func seedEverySection(t *testing.T, s *Store) {
	t.Helper()
	bodies := localSectionBodies(t)
	for _, sec := range Sections {
		if _, err := s.As("test", "seed "+string(sec)).Put(sec, []byte(bodies[sec])); err != nil {
			t.Fatalf("Put(%s): %v", sec, err)
		}
	}
	if err := s.As("test", "seed r2.bucket").PutSecret(sync.SecretR2Bucket, []byte("test-key")); err != nil {
		t.Fatalf("PutSecret(r2.bucket): %v", err)
	}
}

// seedLocalFile writes the same config straight into the machine-local file,
// without going through a config store. A reader that finds it there is
// therefore bound to the local file by the routing and not by the writer that
// put it there, which is what makes these tests pin the read direction.
func seedLocalFile(t *testing.T, local *db.DB) {
	t.Helper()
	now := time.Now().UTC()
	if err := local.Tx(func(tx *db.Tx) error {
		for sec, body := range localSectionBodies(t) {
			if err := tx.ConfigPut(string(sec), []byte(body), now); err != nil {
				return err
			}
		}
		return tx.SecretPut(sync.SecretR2Bucket, []byte("test-key"), now)
	}); err != nil {
		t.Fatalf("seed the local file: %v", err)
	}
}

// sectionBodies is one valid stored body for every section the registry names.
func localSectionBodies(t *testing.T) map[Section]string {
	t.Helper()
	bodies := map[Section]string{
		Candidates: `[{"harness":"claude","provider":"anthropic","model":"sonnet","roles":["builder"]}]`,
		Policy:     `{"order":{"builder":["claude/anthropic/sonnet"]}}`,
		Roles:      `{}`,
		Prices:     `{"as_of":"2026-01-01","source":"file","models":{}}`,
		Servers:    `{"zen":{"url":"https://zen:7777","fingerprint":"sha256:abcd"}}`,
		Hooks:      `{"state_changed":[["/tmp/hook"]]}`,
		Agents:     `{"my-exec":{"shape":"writer","native":{"claude":{"agent":"my-exec"}}}}`,
		Actors:     `{"builder-1":{"shape":"writer","agent":"my-exec"}}`,
		Accounts:   `[{"name":"work","harness":"claude","groups":["anthropic"],"config_dir":"/tmp/claude-work"}]`,
		Repos:      `{"aaaaaaaa":{"name":"shared"}}`,
		Sync:       syncStored,
	}
	// The workflows section stores a source and the parse of that source, so it
	// is seeded through the pair its own validator requires rather than a body
	// written by hand.
	const wfSource = "name: ship\nstart: build\nsteps:\n  build: { run: builder }\n"
	bodies[Workflows] = string(wfBody(t, "ship", wfSource, wfRaw(t, wfParse(t, wfSource))))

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
	ts, ok, err := s.Secret(sync.SecretR2Bucket)
	if err != nil {
		t.Fatalf("Secret(r2.bucket): %v", err)
	}
	if !ok || string(ts) != "test-key" {
		t.Errorf("the r2.bucket secret = %q (present %t), want the seeded value", ts, ok)
	}
}

// TestOpenReadsTheMachineLocalFileAfterTheSplit pins the routing on a split
// pair opened directly: a store built over the shared handle still reads every
// section and the shared secret, because the split moved them to the local file.
func TestOpenReadsTheMachineLocalFileAfterTheSplit(t *testing.T) {
	shared := openSplit(t)
	seedLocalFile(t, shared.Local())
	assertFullConfig(t, Open(shared))
}

// TestTheSplitMovedEveryConfigRowOutOfTheSharedFile pins the other half of the
// routing, so the test above cannot pass by reading the shared file
// anyway: after the store has written every section, the shared file carries
// none of them and the local file carries all of them.
func TestTheSplitMovedEveryConfigRowOutOfTheSharedFile(t *testing.T) {
	shared := openSplit(t)
	seedEverySection(t, Open(shared))

	for _, sec := range Sections {
		if body, ok, err := shared.ConfigGet(string(sec)); err != nil {
			t.Fatalf("ConfigGet(%s) on the shared handle: %v", sec, err)
		} else if ok {
			t.Errorf("section %s is still readable on the shared file: %q", sec, body)
		}
		body, ok, err := shared.Local().ConfigGet(string(sec))
		if err != nil {
			t.Fatalf("ConfigGet(%s) on the local handle: %v", sec, err)
		}
		if !ok || len(body) == 0 {
			t.Errorf("section %s is not in the local file", sec)
		}
	}
	if _, ok, err := shared.SecretGet(sync.SecretR2Bucket); err != nil {
		t.Fatalf("SecretGet on the shared handle: %v", err)
	} else if ok {
		t.Error("the r2.bucket secret is still readable on the shared file")
	}
}

// TestAHandleWithoutALocalFileKeepsAnswering pins the fallback: a store over a
// handle opened with no local file is that handle, so a database that predates
// the split still reads its own config rather than reporting every section
// absent.
func TestAHandleWithoutALocalFileKeepsAnswering(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "relevo.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })

	s := Open(d)
	if _, err := s.As("test", "seed").Put(Candidates, []byte(`[{"harness":"claude","provider":"anthropic","model":"sonnet","roles":["builder"]}]`)); err != nil {
		t.Fatalf("Put(candidates): %v", err)
	}
	if _, ok, err := s.Body(Candidates); err != nil || !ok {
		t.Errorf("Body(candidates) = %v, %t, want the stored body on a handle with no local file", err, ok)
	}
}

// TestTheSecretStoreReadsAndWritesLocallyAfterTheSplit pins the secret surface a
// caller with no transaction handle holds: every call reads or writes this
// machine's local file, even though the literal it was built with names the
// shared handle.
func TestTheSecretStoreReadsAndWritesLocallyAfterTheSplit(t *testing.T) {
	shared := openSplit(t)
	const secret, value = "serve.tls.cert", "local-only"

	dbStore := db.SecretStore{DB: shared}
	if err := dbStore.SecretPut(secret, []byte(value), time.Now().UTC()); err != nil {
		t.Fatalf("SecretPut: %v", err)
	}
	if _, ok, err := shared.SecretGet(secret); err != nil {
		t.Fatalf("SecretGet on the shared handle: %v", err)
	} else if ok {
		t.Error("a secret written through the store is readable on the shared file")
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
