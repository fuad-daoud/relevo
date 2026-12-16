package main

import (
	"bytes"
	"encoding/pem"
	"testing"
	"time"

	"github.com/fuad-daoud/relevo/internal/config"
	"github.com/fuad-daoud/relevo/internal/db"
	"github.com/fuad-daoud/relevo/internal/installation"
	"github.com/fuad-daoud/relevo/internal/keys"
	"github.com/fuad-daoud/relevo/internal/relevo"
	"github.com/fuad-daoud/relevo/internal/store"
)

// startupRuntime is the part of the daemon's runtime a start writes through,
// over the two database files of a fresh state root.
func startupRuntime(t *testing.T) (*relevo.Runtime, *db.DB) {
	t.Helper()
	root := t.TempDir()
	d, err := openDBDirect(root)
	if err != nil {
		t.Fatalf("openDBDirect: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return &relevo.Runtime{DB: d, Store: store.NewShared(root, "", d), Config: config.Open(d)}, d
}

// Making the files already writes this machine's row, so the row is stored under
// an old label first: only the start's own write can bring it up to date.
func TestDaemonStartupNamesThisInstallation(t *testing.T) {
	rt, d := startupRuntime(t)
	inst, err := installation.Load(rt.Store.Root())
	if err != nil {
		t.Fatalf("installation.Load: %v", err)
	}
	earlier := time.Now().Add(-time.Hour)
	if err := d.Tx(func(tx *db.Tx) error {
		return tx.InstallationTouch(inst.ID, "old-name", earlier)
	}); err != nil {
		t.Fatalf("InstallationTouch: %v", err)
	}

	daemonStartupWrites(rt)

	list, err := d.InstallationList()
	if err != nil {
		t.Fatalf("InstallationList: %v", err)
	}
	if len(list) != 1 || list[0].ID != inst.ID || list[0].Label != inst.Label {
		t.Fatalf("installation rows = %+v, want the one of %s labelled %q", list, inst.ID, inst.Label)
	}
	if !list[0].LastSeen.After(earlier) {
		t.Errorf("last seen = %s, want the time of this start", list[0].LastSeen)
	}
}

func TestDaemonStartupRelabelsAStaleClientKey(t *testing.T) {
	rt, d := startupRuntime(t)
	kp, err := keys.Generate()
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	current, err := keys.MarshalPrivate(kp)
	if err != nil {
		t.Fatalf("MarshalPrivate: %v", err)
	}
	block, _ := pem.Decode(current)
	stale := pem.EncodeToMemory(&pem.Block{Type: "RELAY ED25519 PRIVATE KEY", Bytes: block.Bytes}) // name-guard: legacy
	secrets := db.SecretStore{DB: d}
	if err := secrets.SecretPut(config.SecretClientKey, stale, time.Now()); err != nil {
		t.Fatalf("SecretPut: %v", err)
	}

	daemonStartupWrites(rt)

	got, ok, err := secrets.SecretGet(config.SecretClientKey)
	if err != nil || !ok {
		t.Fatalf("SecretGet = (%v, %v), want the key", ok, err)
	}
	if !bytes.Equal(got, current) {
		t.Errorf("the stored key kept its stale label:\n%s", got)
	}
}
